package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/go-rod/stealth"
	"github.com/lxn/win"
)

var enumWindowsProc = syscall.NewLazyDLL("user32.dll").NewProc("EnumWindows")

type rodMyreadingBrowser struct {
	browser       *rod.Browser
	page          *rod.Page
	process       *manualChromiumProcess
	cancelEvents  context.CancelFunc
	close         sync.Once
	adblockPaused atomic.Bool
	adblockHits   atomic.Uint64
	adblockHost   adblockPageHost
	imageFetchMu  sync.Mutex
	imageFetch    *rodImageFetchTrace
}

type rodImageFetchTrace struct {
	target  string
	start   time.Time
	events  []string
	omitted int
}

func (b *rodMyreadingBrowser) recordImageFetch(e *proto.FetchRequestPaused, action string, err error) {
	b.imageFetchMu.Lock()
	defer b.imageFetchMu.Unlock()
	d := b.imageFetch
	if d == nil || d.target != e.Request.URL {
		return
	}
	if len(d.events) >= 16 {
		d.omitted++
		return
	}
	d.events = append(d.events, fmt.Sprintf("+%dms %s networkID=%q type=%q errorType=%T",
		time.Since(d.start).Milliseconds(), action, e.NetworkID, e.ResourceType, err))
}

func (b *rodMyreadingBrowser) installAdblock(ctx context.Context, rules *adblockRules) error {
	ctx, cancel := context.WithCancel(ctx)
	p := b.page.Context(ctx)
	events := b.browser.Context(ctx).Event()
	if err := (proto.FetchEnable{}).Call(p); err != nil {
		cancel()
		return err
	}
	go func() {
		defer cancel()
		for msg := range events {
			if msg.SessionID != p.SessionID {
				continue
			}
			var e proto.FetchRequestPaused
			if !msg.Load(&e) || e.Request == nil {
				continue
			}
			call := p.Timeout(3 * time.Second)
			if e.ResourceType == proto.NetworkResourceTypeDocument && e.FrameID == p.FrameID {
				b.adblockHost.set(e.Request.URL)
			}
			if !b.adblockPaused.Load() && rules.blocksForPage(e.Request.URL, string(e.ResourceType), b.adblockHost.get()) {
				b.recordImageFetch(&e, "block-attempt", nil)
				err := (proto.FetchFailRequest{RequestID: e.RequestID, ErrorReason: proto.NetworkErrorReasonBlockedByClient}).Call(call)
				b.recordImageFetch(&e, "block-result", err)
				if err == nil {
					call.CancelTimeout()
					b.adblockHits.Add(1)
					continue
				}
			}
			call.CancelTimeout()
			call = p.Timeout(3 * time.Second)
			err := (proto.FetchContinueRequest{RequestID: e.RequestID}).Call(call)
			call.CancelTimeout()
			b.recordImageFetch(&e, "continue-result", err)
			if err != nil && ctx.Err() == nil {
				b.pauseAdblock(true)
				call = p.Timeout(3 * time.Second)
				disableErr := (proto.FetchDisable{}).Call(call)
				call.CancelTimeout()
				log.Printf("adblock Rod request continuation failed: %v; disable: %v", err, disableErr)
				if disableErr == nil {
					return
				}
			}
		}
	}()
	return nil
}

func (b *rodMyreadingBrowser) pauseAdblock(pause bool) { b.adblockPaused.Store(pause) }
func (b *rodMyreadingBrowser) adblockMatches() uint64  { return b.adblockHits.Load() }

type manualChromiumProcess struct {
	cmd      *exec.Cmd
	exit     <-chan error
	port     int
	control  string
	profile  string
	close    sync.Once
	windowMu sync.Mutex
	window   win.HWND
}

func newRodMyreadingBrowser(bin, profile string, headless bool, proxy string) (myreadingBrowser, error) {
	process, err := startManualChromium(bin, profile, headless, proxy)
	if err != nil {
		return nil, err
	}
	// Rod otherwise injects its 1280x800 laptop device emulation even into an
	// already-open headed window. Clear it so layout, UA and viewport are the
	// native Chromium values.
	// Rod's event dispatcher inherits the context used by Connect. A deadline
	// on that context would also stop delivering intercepted requests while a
	// long-running download is still active. Limit attachment only.
	eventCtx, cancelEvents := context.WithCancel(context.Background())
	startup := time.AfterFunc(90*time.Second, cancelEvents)
	b := rod.New().NoDefaultDevice().ControlURL(process.control).Context(eventCtx)
	if err = b.Connect(); err != nil {
		startup.Stop()
		cancelEvents()
		process.Close()
		return nil, err
	}
	var p *rod.Page
	if headless {
		p, err = stealth.Page(b)
	} else {
		// Attach to the tab created by the normal Chrome launch. Creating another
		// CDP target changes the native window/viewport and no longer resembles a
		// browser opened manually by the user.
		var pages rod.Pages
		pages, err = b.Pages()
		if err == nil {
			if len(pages) == 0 {
				err = fmt.Errorf("manual Chromium opened without a page")
			} else {
				// Chrome appends the command-line URL tab after any profile-restored
				// tabs. Use that native tab instead of an older background target.
				p = pages[len(pages)-1]
			}
		}
	}
	attachedInTime := startup.Stop()
	if err != nil || !attachedInTime {
		closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = b.Context(closeCtx).Close()
		cancel()
		cancelEvents()
		process.Close()
		if err == nil {
			err = context.DeadlineExceeded
		}
		return nil, err
	}
	return &rodMyreadingBrowser{browser: b, page: p, process: process, cancelEvents: cancelEvents}, nil
}

func startManualChromium(bin, profile string, headless bool, proxy string) (*manualChromiumProcess, error) {
	port, err := freeLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("allocate browser port: %w", err)
	}
	args := []string{
		"--remote-debugging-port=" + strconv.Itoa(port),
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-session-crashed-bubble",
	}
	if folder := chromiumActiveProfileFolder(profile); folder != "" {
		args = append(args, "--profile-directory="+folder)
	}
	if headless {
		args = append(args, "--headless=new")
	} else {
		// Create the headed browser outside the desktop before its first frame.
		// Once CDP is ready we hide the native HWND as a second barrier. If a
		// challenge is found SetVisible(true) restores and maximizes this same real
		// browser, so the verification viewport remains identical to manual Chrome.
		width := int(win.GetSystemMetrics(win.SM_CXSCREEN))
		height := int(win.GetSystemMetrics(win.SM_CYSCREEN))
		if width < 1280 {
			width = 1920
		}
		if height < 720 {
			height = 1080
		}
		args = append(args,
			"--window-position=-32000,-32000",
			fmt.Sprintf("--window-size=%d,%d", width, height),
			"--disable-background-timer-throttling",
			"--disable-backgrounding-occluded-windows",
			"--disable-renderer-backgrounding",
		)
	}
	if strings.TrimSpace(proxy) != "" {
		args = append(args, "--proxy-server="+strings.TrimSpace(proxy))
	}
	args = append(args, "about:blank")
	cmd := exec.Command(strings.TrimSpace(bin), args...)
	cmd.SysProcAttr = hiddenSysProcAttr()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	log.Printf("myreading Rod direct Chromium start bin=%s headless=%v profile=%s port=%d", bin, headless, profile, port)
	if err = cmd.Start(); err != nil {
		return nil, fmt.Errorf("start real Chromium: %w", err)
	}
	exit := make(chan error, 1)
	go func() { exit <- cmd.Wait() }()
	control, err := waitForRodControlURL(port, exit, 20*time.Second)
	if err != nil {
		_ = cmd.Process.Kill()
		return nil, err
	}
	process := &manualChromiumProcess{cmd: cmd, exit: exit, port: port, control: control, profile: profile}
	if !headless {
		deadline := time.Now().Add(3 * time.Second)
		for {
			if hideErr := process.SetVisible(false); hideErr == nil {
				log.Printf("myreading Chromium native window hidden before browser attach pid=%d", cmd.Process.Pid)
				break
			}
			if time.Now().After(deadline) {
				process.Close()
				return nil, fmt.Errorf("hide Chromium before attach: window for pid %d not found", cmd.Process.Pid)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return process, nil
}

func (p *manualChromiumProcess) Close() {
	if p == nil {
		return
	}
	p.close.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			select {
			case <-p.exit:
			case <-time.After(2 * time.Second):
				_ = p.cmd.Process.Kill()
			}
		}
		if err := quiesceBrowserProfile(p.profile); err != nil {
			log.Printf("myreading Chromium process-tree release warning profile=%s err=%v", p.profile, err)
		} else {
			log.Printf("myreading Chromium process tree released profile=%s", p.profile)
		}
	})
}

func (p *manualChromiumProcess) SetVisible(visible bool) error {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return errBrowserClosed
	}
	pid := uint32(p.cmd.Process.Pid)
	windows := p.topLevelWindows()
	if len(windows) == 0 {
		return fmt.Errorf("Chromium window for pid %d not found", pid)
	}
	p.windowMu.Lock()
	primary := p.window
	foundPrimary := false
	for _, handle := range windows {
		if handle == primary {
			foundPrimary = true
			break
		}
	}
	if primary == 0 || !foundPrimary {
		primary = windows[0]
		p.window = primary
	}
	p.windowMu.Unlock()
	// Initial hiding covers every restored window. When verification is needed,
	// keep any unexpected extras hidden and reveal only the recorded primary HWND.
	for _, handle := range windows {
		if visible && handle == primary {
			win.ShowWindow(handle, win.SW_SHOW)
			win.ShowWindow(handle, win.SW_MAXIMIZE)
			win.SetForegroundWindow(handle)
		} else {
			win.ShowWindow(handle, win.SW_HIDE)
		}
	}
	return nil
}

func (p *manualChromiumProcess) topLevelWindows() []win.HWND {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	pid := uint32(p.cmd.Process.Pid)
	var windows []win.HWND
	var browserWindows []win.HWND
	callback := syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
		handle := win.HWND(hwnd)
		var windowPID uint32
		win.GetWindowThreadProcessId(handle, &windowPID)
		if windowPID != pid || win.GetParent(handle) != 0 {
			return 1
		}
		windows = append(windows, handle)
		className := make([]uint16, 128)
		if count, _ := win.GetClassName(handle, &className[0], len(className)); count > 0 && syscall.UTF16ToString(className[:count]) == "Chrome_WidgetWin_1" {
			browserWindows = append(browserWindows, handle)
		}
		return 1
	})
	enumWindowsProc.Call(callback, 0)
	if len(browserWindows) > 0 {
		return browserWindows
	}
	return windows
}

func (p *manualChromiumProcess) WindowVisible() bool {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return false
	}
	for _, handle := range p.topLevelWindows() {
		if win.IsWindowVisible(handle) {
			return true
		}
	}
	return false
}

func (p *manualChromiumProcess) VisibleWindowCount() int {
	count := 0
	for _, handle := range p.topLevelWindows() {
		if win.IsWindowVisible(handle) {
			count++
		}
	}
	return count
}

func freeLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func waitForRodControlURL(port int, exit <-chan error, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case err := <-exit:
			return "", fmt.Errorf("real Chromium exited before CDP was ready: %v", err)
		default:
		}
		if control, err := launcher.ResolveURL(strconv.Itoa(port)); err == nil {
			return control, nil
		} else {
			lastErr = err
		}
		time.Sleep(200 * time.Millisecond)
	}
	return "", fmt.Errorf("real Chromium CDP timeout: %w", lastErr)
}

func (b *rodMyreadingBrowser) Snapshot(ctx context.Context, target string) (myreadingSnapshot, error) {
	if b.page == nil {
		return myreadingSnapshot{}, errBrowserClosed
	}
	p := b.page.Context(ctx)
	if _, ok := ctx.Deadline(); !ok {
		p = p.Timeout(180 * time.Second)
		defer p.CancelTimeout()
	}
	b.adblockHost.set(target)
	if err := p.Navigate(target); err != nil {
		return myreadingSnapshot{}, fmt.Errorf("Rod navigate: %w", err)
	}
	_ = p.WaitLoad()
	first, err := b.currentSnapshot(p)
	if err != nil {
		return myreadingSnapshot{}, fmt.Errorf("Rod initial DOM snapshot: %w", err)
	}
	if first.Verification || isMyreadingVerificationSnapshot(first) {
		return first, nil
	}
	_, _ = p.Eval(myreadingLoadImagesJS)
	return b.currentSnapshot(p)
}

func (b *rodMyreadingBrowser) CurrentSnapshot(ctx context.Context) (myreadingSnapshot, error) {
	if b.page == nil {
		return myreadingSnapshot{}, errBrowserClosed
	}
	return b.currentSnapshot(b.page.Context(ctx).Timeout(90 * time.Second))
}

// Written by the event listener and logged only after that listener exits.
// Do not retain URLs, response bodies, or header values in this diagnostic.
type rodImageNetworkDiagnostic struct {
	matchedRequests, matchedResponses, unpairedURLResponses int
	status, unpairedStatus                                  int
	hasContentRange, fromDiskCache, fromServiceWorker       bool
	loadingFailed                                           bool
	start                                                   time.Time
	ids                                                     map[proto.NetworkRequestID]bool
	trace                                                   []string
	omitted                                                 int
	extras                                                  [16]rodImageExtraStatus
	extraIndex                                              int
}

type rodImageExtraStatus struct {
	id     proto.NetworkRequestID
	status int
	at     time.Duration
}

func (d *rodImageNetworkDiagnostic) record(kind string, id proto.NetworkRequestID, format string, args ...any) {
	d.recordAt(time.Since(d.start), kind, id, format, args...)
}

func (d *rodImageNetworkDiagnostic) recordAt(at time.Duration, kind string, id proto.NetworkRequestID, format string, args ...any) {
	entry := fmt.Sprintf("+%dms %s id=%q %s", at.Milliseconds(), kind, id, fmt.Sprintf(format, args...))
	const capacity = 32
	if len(d.trace) == capacity {
		// Keep the beginning and the latest terminal evidence when requests repeat.
		copy(d.trace[8:], d.trace[9:])
		d.trace[capacity-1] = entry
		d.omitted++
		return
	}
	d.trace = append(d.trace, entry)
}

func (d *rodImageNetworkDiagnostic) track(id proto.NetworkRequestID) bool {
	if id == "" {
		return false
	}
	if d.ids[id] {
		return true
	}
	if len(d.ids) >= 32 {
		d.omitted++
		return false
	}
	if d.ids == nil {
		d.ids = make(map[proto.NetworkRequestID]bool)
	}
	d.ids[id] = true
	first := max(0, d.extraIndex-len(d.extras))
	for i := first; i < d.extraIndex; i++ {
		extra := d.extras[i%len(d.extras)]
		if extra.id == id {
			d.recordAt(extra.at, "wire-response-early", id, "status=%d", extra.status)
		}
	}
	return true
}

func (d *rodImageNetworkDiagnostic) observeExtra(e *proto.NetworkResponseReceivedExtraInfo) {
	if d.ids[e.RequestID] {
		d.record("wire-response", e.RequestID, "status=%d addressSpace=%q", e.StatusCode, e.ResourceIPAddressSpace)
		return
	}
	d.extras[d.extraIndex%len(d.extras)] = rodImageExtraStatus{e.RequestID, e.StatusCode, time.Since(d.start)}
	d.extraIndex++
}

func (d *rodImageNetworkDiagnostic) observeRequest(target string, e *proto.NetworkRequestWillBeSent) {
	if e.Request == nil || (e.Request.URL != target && !d.ids[e.RequestID]) || !d.track(e.RequestID) {
		return
	}
	var initiator proto.NetworkInitiatorType
	if e.Initiator != nil {
		initiator = e.Initiator.Type
	}
	redirectStatus := 0
	if e.RedirectResponse != nil {
		redirectStatus = e.RedirectResponse.Status
	}
	d.record("request", e.RequestID, "target=%t method=%q type=%q initiator=%q frame=%q loader=%q redirectStatus=%d cdpTime=%.6f",
		e.Request.URL == target, e.Request.Method, e.Type, initiator, e.FrameID, e.LoaderID, redirectStatus, e.Timestamp)
}

func rodImageNetError(raw string) string {
	if raw == "" {
		return ""
	}
	if !strings.HasPrefix(raw, "net::ERR_") || len(raw) > 100 {
		return "unrecognized"
	}
	for _, r := range strings.TrimPrefix(raw, "net::ERR_") {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return "unrecognized"
		}
	}
	return raw
}

func (d *rodImageNetworkDiagnostic) observeFailure(e *proto.NetworkLoadingFailed) {
	if !d.ids[e.RequestID] {
		return
	}
	var cors proto.NetworkCorsError
	if e.CorsErrorStatus != nil {
		cors = e.CorsErrorStatus.CorsError
	}
	d.record("loading-failed", e.RequestID, "errorText=%q canceled=%t blockedReason=%q corsError=%q type=%q cdpTime=%.6f",
		rodImageNetError(e.ErrorText), e.Canceled, e.BlockedReason, cors, e.Type, e.Timestamp)
}

func (d *rodImageNetworkDiagnostic) traceResponse(target string, e *proto.NetworkResponseReceived) {
	r := e.Response
	if r == nil || (r.URL != target && !d.ids[e.RequestID]) || !d.track(e.RequestID) {
		return
	}
	d.record("response", e.RequestID, "target=%t status=%d contentRange=%t type=%q mime=%q protocol=%q reused=%t diskCache=%t worker=%t workerSource=%q prefetch=%t encodedBytes=%.0f extraInfo=%t cdpTime=%.6f",
		r.URL == target, r.Status, rodImageHasContentRange(r.Headers), e.Type, r.MIMEType, r.Protocol, r.ConnectionReused, r.FromDiskCache, r.FromServiceWorker,
		r.ServiceWorkerResponseSource, r.FromPrefetchCache, r.EncodedDataLength, e.HasExtraInfo, e.Timestamp)
}

func rodImageHasContentRange(headers proto.NetworkHeaders) bool {
	for key := range headers {
		if strings.EqualFold(key, "Content-Range") {
			return true
		}
	}
	return false
}

func (d *rodImageNetworkDiagnostic) observeResponse(requestID proto.NetworkRequestID, target string, e *proto.NetworkResponseReceived) (accepted bool, matched bool) {
	if e.Response == nil {
		return false, false
	}
	if requestID == "" || e.RequestID != requestID {
		if e.Response.URL == target {
			d.unpairedURLResponses++
			d.unpairedStatus = e.Response.Status
		}
		return false, false
	}
	d.matchedResponses++
	d.status = e.Response.Status
	d.fromDiskCache = e.Response.FromDiskCache
	d.fromServiceWorker = e.Response.FromServiceWorker
	d.hasContentRange = rodImageHasContentRange(e.Response.Headers)
	return validateMyreadingImageResponse(d.status, d.hasContentRange) == nil, true
}

func (d rodImageNetworkDiagnostic) String() string {
	return fmt.Sprintf("matchedRequests=%d matchedResponses=%d status=%d contentRange=%t diskCache=%t serviceWorker=%t unpairedURLResponses=%d unpairedStatus=%d loadingFailed=%t",
		d.matchedRequests, d.matchedResponses, d.status, d.hasContentRange, d.fromDiskCache, d.fromServiceWorker, d.unpairedURLResponses, d.unpairedStatus, d.loadingFailed)
}

// CDP can start multiple requests for the same image (notably when the DOM
// image is briefly reset). Never combine a response, data or terminal event
// from different requests; CDP reuses the ID across redirect hops.
type rodImageTransfer struct {
	id                     proto.NetworkRequestID
	full, finished, failed bool
	bytes                  int64
}

func (s *rodImageTransfer) request(target string, e *proto.NetworkRequestWillBeSent) bool {
	if e.Request == nil || e.RequestID == "" {
		return false
	}
	if e.Request.URL == target || (s.id == e.RequestID && e.RedirectResponse != nil) {
		*s = rodImageTransfer{id: e.RequestID}
		return true
	}
	return false
}

func (s rodImageTransfer) active(id proto.NetworkRequestID) bool {
	return s.id != "" && s.id == id && !s.finished && !s.failed
}

func (s rodImageTransfer) complete() bool {
	return s.full && s.finished && !s.failed && s.bytes > 0
}

func (b *rodMyreadingBrowser) Resource(ctx context.Context, rawURL string, transferred func(int64)) (body []byte, contentType string, resultErr error) {
	if b.page == nil {
		return nil, "", errBrowserClosed
	}
	p := b.page.Context(ctx).Timeout(180 * time.Second)
	defer p.CancelTimeout()
	start := time.Now()
	adblockStart := b.adblockHits.Load()
	fetchTrace := &rodImageFetchTrace{target: rawURL, start: start}
	b.imageFetchMu.Lock()
	b.imageFetch = fetchTrace
	b.imageFetchMu.Unlock()
	// Enable on the live page context. Letting a canceled EachEvent context
	// restore the domain can leave Rod's cached state out of sync with Chromium.
	totalBuffer, resourceBuffer := maxMyreadingImageBytes+(16<<20), maxMyreadingImageBytes
	networkEnableErr := (proto.NetworkEnable{
		MaxTotalBufferSize:    &totalBuffer,
		MaxResourceBufferSize: &resourceBuffer,
	}).Call(p)
	cacheDisableErr := proto.NetworkSetCacheDisabled{CacheDisabled: true}.Call(p)
	diagnostic := rodImageNetworkDiagnostic{start: start}
	var loadedInPage bool
	var pageResult string
	stage, waitResult := "eval", "not-started"
	var state rodImageTransfer // Event goroutine owns writes.
	var latest atomic.Pointer[rodImageTransfer]
	changed := make(chan struct{}, 1)
	publishState := func() {
		snapshot := state
		latest.Store(&snapshot)
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	readState := func() rodImageTransfer {
		if s := latest.Load(); s != nil {
			return *s
		}
		return rodImageTransfer{}
	}
	eventsDone := make(chan struct{})
	eventPage, stopEvents := p.WithCancel()
	waitEvents := eventPage.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			diagnostic.observeRequest(rawURL, e)
			if e.Request != nil && e.Request.URL == rawURL {
				diagnostic.matchedRequests++
			}
			if state.request(rawURL, e) {
				publishState()
			}
		},
		func(e *proto.NetworkResponseReceived) {
			diagnostic.traceResponse(rawURL, e)
			if accepted, matched := diagnostic.observeResponse(state.id, rawURL, e); matched && state.active(e.RequestID) {
				state.full = accepted
				publishState()
			}
		},
		diagnostic.observeExtra,
		func(e *proto.NetworkRequestServedFromCache) {
			if diagnostic.ids[e.RequestID] {
				diagnostic.record("served-from-cache", e.RequestID, "")
			}
		},
		func(e *proto.NetworkDataReceived) {
			if state.active(e.RequestID) {
				state.bytes += int64(e.DataLength)
				if e.EncodedDataLength > 0 && transferred != nil {
					transferred(int64(e.EncodedDataLength))
				}
			}
		},
		func(e *proto.NetworkLoadingFinished) {
			if diagnostic.ids[e.RequestID] {
				diagnostic.record("loading-finished", e.RequestID, "encodedBytes=%.0f cdpTime=%.6f", e.EncodedDataLength, e.Timestamp)
			}
			if state.active(e.RequestID) {
				state.finished = true
				publishState()
			}
		},
		func(e *proto.NetworkLoadingFailed) {
			diagnostic.observeFailure(e)
			if state.active(e.RequestID) {
				diagnostic.loadingFailed = true
				state.failed = true
				publishState()
			}
		},
	)
	go func() {
		waitEvents()
		close(eventsDone)
	}()
	defer func() {
		stopEvents()
		<-eventsDone
		b.imageFetchMu.Lock()
		if b.imageFetch == fetchTrace {
			b.imageFetch = nil
		}
		b.imageFetchMu.Unlock()
		if resultErr != nil {
			port := 0
			if b.process != nil {
				port = b.process.port
			}
			log.Printf("myreading Rod image diagnostic port=%d pageLoaded=%t cacheDisableOK=%t loadingFinished=%t decodedBytes=%d %s",
				port, loadedInPage, cacheDisableErr == nil, state.finished, state.bytes, diagnostic)
			log.Printf("myreading Rod image detail port=%d stage=%s wait=%s elapsedMs=%d selectedRequest=%q networkEnableErrorType=%T cacheErrorType=%T resultErrorType=%T contextCanceled=%t adblockPageHitsDelta=%d dom={%s} omitted=%d timeline=%q",
				port, stage, waitResult, time.Since(start).Milliseconds(), state.id, networkEnableErr, cacheDisableErr, resultErr,
				ctx.Err() != nil, b.adblockHits.Load()-adblockStart, pageResult, diagnostic.omitted, diagnostic.trace)
			log.Printf("myreading Rod image interception port=%d fetchOmitted=%d fetchTimeline=%q", port, fetchTrace.omitted, fetchTrace.events)
		}
	}()
	loaded, err := p.Eval(`async (url) => {
		const started = performance.now();
		const absolute = value => { try { return value ? new URL(value, document.baseURI).href : ''; } catch (_) { return ''; } };
		const attrs = el => ['data-src','data-lazy-src','data-original','src'].map(name => absolute(el.getAttribute(name)));
		let image = Array.from(document.images).find(el => absolute(el.currentSrc) === url || attrs(el).includes(url));
		let temporary = false;
		if (!image) {
			image = document.createElement('img');
			image.style.cssText = 'position:fixed;left:-32000px;top:-32000px;width:1px;height:1px;opacity:0;pointer-events:none';
			(document.body || document.documentElement).appendChild(image);
			temporary = true;
		}
		image.loading = 'eager'; image.decoding = 'sync';
		image.scrollIntoView({block:'center', inline:'nearest'});
		// requestAnimationFrame is deliberately suspended for a hidden native
		// window. A timer keeps this path operational without exposing the window.
		await new Promise(resolve => setTimeout(resolve, 50));
		image.removeAttribute('srcset'); image.removeAttribute('data-srcset'); image.removeAttribute('data-lazy-srcset');
		image.src = 'data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==';
		await new Promise(resolve => setTimeout(resolve, 30));
		const result = await new Promise(resolve => {
			const timer = setTimeout(() => resolve({ok:false, event:'timeout', error:'reader image load timeout'}), 30000);
			image.onload = () => {
				if (image.currentSrc !== url) return;
				const ok = image.naturalWidth > 0 && image.naturalHeight > 0;
				clearTimeout(timer);
				resolve({ok, event:'load', error:ok?'':'empty reader image'});
			};
			image.onerror = () => { clearTimeout(timer); resolve({ok:false, event:'error', error:'reader image load failed'}); };
			image.src = url;
		});
		const resource = performance.getEntriesByName(url, 'resource').pop();
		Object.assign(result, {
			temporary, width:image.naturalWidth, height:image.naturalHeight, complete:image.complete,
			currentMatches:image.currentSrc === url, elapsedMs:Math.round(performance.now() - started),
			resourceSeen:!!resource, resourceStartedDuringEval:!!resource && resource.startTime >= started,
			resourceDurationMs:resource ? Math.round(resource.duration) : 0,
			resourceStatus:resource ? (resource.responseStatus || 0) : 0,
			resourceTransferBytes:resource ? resource.transferSize : 0,
			resourceDecodedBytes:resource ? resource.decodedBodySize : 0
		});
		if (temporary) image.remove();
		return result;
	}`, rawURL)
	if err != nil {
		return nil, "", err
	}
	loadedInPage = loaded != nil && loaded.Value.Get("ok").Bool()
	if loaded != nil {
		v := loaded.Value
		pageResult = fmt.Sprintf("event=%q temporary=%t width=%d height=%d complete=%t currentMatches=%t elapsedMs=%d resourceSeen=%t resourceStartedDuringEval=%t resourceDurationMs=%d resourceStatus=%d resourceTransferBytes=%d resourceDecodedBytes=%d",
			v.Get("event").Str(), v.Get("temporary").Bool(), v.Get("width").Int(), v.Get("height").Int(),
			v.Get("complete").Bool(), v.Get("currentMatches").Bool(), v.Get("elapsedMs").Int(), v.Get("resourceSeen").Bool(),
			v.Get("resourceStartedDuringEval").Bool(), v.Get("resourceDurationMs").Int(), v.Get("resourceStatus").Int(),
			v.Get("resourceTransferBytes").Int(), v.Get("resourceDecodedBytes").Int())
	}
	stage = "dom-load"
	if !loadedInPage {
		message := "reader image load failed"
		if loaded != nil {
			message = loaded.Value.Get("error").Str()
		}
		return nil, "", fmt.Errorf("%s", message)
	}
	stage = "event-wait"
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	var selected rodImageTransfer
wait:
	for {
		selected = readState()
		if selected.complete() {
			waitResult = "complete"
			break
		}
		select {
		case <-changed:
		case <-eventsDone:
			waitResult = "listener-ended"
			selected = readState()
			break wait
		case <-p.GetContext().Done():
			waitResult = "context-done"
			return nil, "", p.GetContext().Err()
		case <-timer.C:
			waitResult = "timeout"
			selected = readState()
			break wait
		}
	}
	stage = "response-check"
	if !selected.full {
		return nil, "", fmt.Errorf("browser did not report a full image response")
	}
	stage = "completion-check"
	if !selected.complete() {
		return nil, "", fmt.Errorf("browser did not report a complete image size")
	}
	if selected.bytes > maxMyreadingImageBytes {
		return nil, "", fmt.Errorf("browser image exceeds size limit")
	}
	stage = "get-resource"
	resource, err := (proto.NetworkGetResponseBody{RequestID: selected.id}).Call(p)
	if err != nil {
		return nil, "", err
	}
	stage = "payload-size"
	var payload []byte
	if resource.Base64Encoded {
		if base64.StdEncoding.DecodedLen(len(resource.Body)) > maxMyreadingImageBytes+2 {
			return nil, "", fmt.Errorf("browser image exceeds size limit")
		}
		payload, err = base64.StdEncoding.DecodeString(resource.Body)
		if err != nil {
			return nil, "", err
		}
	} else if len(resource.Body) <= maxMyreadingImageBytes {
		payload = []byte(resource.Body)
	}
	if int64(len(payload)) != selected.bytes {
		return nil, "", fmt.Errorf("browser image body size differs from completed request")
	}
	return payload, "", nil
}

func (b *rodMyreadingBrowser) SetVisible(visible bool) error {
	return b.process.SetVisible(visible)
}

func (b *rodMyreadingBrowser) currentSnapshot(p *rod.Page) (myreadingSnapshot, error) {
	obj, err := p.Eval(myreadingDOMSnapshotJS)
	if err != nil {
		return myreadingSnapshot{}, err
	}
	var snap myreadingSnapshot
	if err = obj.Value.Unmarshal(&snap); err != nil {
		return snap, fmt.Errorf("decode DOM snapshot: %w", err)
	}
	return snap, nil
}

func (b *rodMyreadingBrowser) Cookies(ctx context.Context) ([]browserCookie, error) {
	cs, err := b.browser.Context(ctx).GetCookies()
	if err != nil {
		return nil, err
	}
	out := make([]browserCookie, 0, len(cs))
	for _, c := range cs {
		out = append(out, browserCookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path, Secure: c.Secure})
	}
	return out, nil
}
func (b *rodMyreadingBrowser) Close() {
	if b == nil {
		return
	}
	b.close.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if b.cancelEvents != nil {
			defer b.cancelEvents()
		}
		if b.page != nil {
			_ = b.page.Context(ctx).Close()
		}
		if b.browser != nil {
			_ = b.browser.Context(ctx).Close()
		}
		if b.process != nil {
			b.process.Close()
		}
	})
}
