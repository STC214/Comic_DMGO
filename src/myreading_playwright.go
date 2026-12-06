package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	playwright "github.com/mxschmitt/playwright-go"
)

type playwrightMyreadingBrowser struct {
	pw            *playwright.Playwright
	browser       playwright.Browser
	ctx           playwright.BrowserContext
	page          playwright.Page
	cdp           playwright.CDPSession
	process       *manualChromiumProcess
	close         sync.Once
	driverStop    sync.Once
	interrupted   atomic.Bool
	adblockPaused atomic.Bool
	adblockHits   atomic.Uint64
	adblockHost   adblockPageHost
}

func (b *playwrightMyreadingBrowser) installAdblock(_ context.Context, rules *adblockRules) error {
	return b.page.Route("**/*", func(route playwright.Route) {
		request := route.Request()
		if !b.adblockPaused.Load() && !request.IsNavigationRequest() &&
			rules.blocksForPage(request.URL(), request.ResourceType(), b.adblockHost.get(), adblockHost(b.page.URL())) {
			if route.Abort("blockedbyclient") == nil {
				b.adblockHits.Add(1)
				return
			}
		}
		_ = route.Continue()
	})
}

func (b *playwrightMyreadingBrowser) pauseAdblock(pause bool) { b.adblockPaused.Store(pause) }
func (b *playwrightMyreadingBrowser) adblockMatches() uint64  { return b.adblockHits.Load() }

func newPlaywrightMyreadingBrowser(bin, profile string, headless bool, proxy string) (myreadingBrowser, error) {
	runOptions := []*playwright.RunOptions(nil)
	if driver := resourcePath("runtime", "playwright", "driver"); playwrightDriverReady(driver) {
		runOptions = append(runOptions, &playwright.RunOptions{DriverDirectory: driver})
	}
	pw, err := playwright.Run(runOptions...)
	if err != nil {
		return nil, fmt.Errorf("driver missing (run scripts/setup-playwright.ps1): %w", err)
	}
	process, err := startManualChromium(bin, profile, headless, proxy)
	if err != nil {
		pw.Stop()
		return nil, err
	}
	browser, err := pw.Chromium.ConnectOverCDP(fmt.Sprintf("http://127.0.0.1:%d", process.port), playwright.BrowserTypeConnectOverCDPOptions{NoDefaults: playwright.Bool(true), IsLocal: playwright.Bool(true)})
	if err != nil {
		process.Close()
		pw.Stop()
		return nil, err
	}
	var ctx playwright.BrowserContext
	var page playwright.Page
	ready, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := waitMyreadingInitialPage(ready, 50*time.Millisecond, func() bool {
		for _, candidate := range browser.Contexts() {
			pages := candidate.Pages()
			if len(pages) != 0 {
				ctx, page = candidate, pages[len(pages)-1]
				return true
			}
		}
		return false
	}); err != nil {
		_ = browser.Close()
		process.Close()
		pw.Stop()
		return nil, fmt.Errorf("waiting for Chromium's initial page: %w", err)
	}
	cdp, err := ctx.NewCDPSession(page)
	if err != nil {
		_ = browser.Close()
		process.Close()
		_ = pw.Stop()
		return nil, fmt.Errorf("attach page CDP session: %w", err)
	}
	return &playwrightMyreadingBrowser{pw: pw, browser: browser, ctx: ctx, page: page, cdp: cdp, process: process}, nil
}

func waitMyreadingInitialPage(ctx context.Context, interval time.Duration, ready func() bool) error {
	poll := time.NewTicker(interval)
	defer poll.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ready() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
		}
	}
}

func playwrightDriverReady(driver string) bool {
	for _, required := range []string{"node.exe", filepath.Join("package", "cli.js")} {
		if info, err := os.Stat(filepath.Join(driver, required)); err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// The Playwright Go evaluation and CDP methods do not accept a context.
// A browser exit alone may not release a request already queued in the
// driver. Stop this task's own driver as well to close the transport.
func (b *playwrightMyreadingBrowser) interruptOnContext(ctx context.Context) func() {
	if b.process == nil || b.process.cmd == nil || b.process.cmd.Process == nil || ctx.Done() == nil {
		return func() {}
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		if b.interrupted.CompareAndSwap(false, true) {
			_ = b.process.cmd.Process.Kill()
			b.stopDriver()
		}
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func (b *playwrightMyreadingBrowser) Snapshot(ctx context.Context, target string) (result myreadingSnapshot, err error) {
	select {
	case <-ctx.Done():
		return myreadingSnapshot{}, ctx.Err()
	default:
	}
	if b.page == nil {
		return myreadingSnapshot{}, errBrowserClosed
	}
	timeoutMS := float64(90000)
	if deadline, ok := ctx.Deadline(); ok {
		timeoutMS = math.Max(1, math.Ceil(float64(time.Until(deadline))/float64(time.Millisecond)))
	}
	stop := b.interruptOnContext(ctx)
	defer func() {
		stop()
		if cause := ctx.Err(); cause != nil {
			result, err = myreadingSnapshot{}, cause
		}
	}()
	b.adblockHost.set(target)
	if _, err := b.page.Goto(target, playwright.PageGotoOptions{WaitUntil: playwright.WaitUntilStateDomcontentloaded, Timeout: playwright.Float(timeoutMS)}); err != nil {
		return myreadingSnapshot{}, err
	}
	b.adblockHost.set(b.page.URL())
	first, err := b.currentSnapshot()
	if err != nil {
		return myreadingSnapshot{}, err
	}
	if first.Verification || isMyreadingVerificationSnapshot(first) {
		return first, nil
	}
	_, _ = b.page.Evaluate(myreadingLoadImagesJS)
	return b.currentSnapshot()
}
func (b *playwrightMyreadingBrowser) CurrentSnapshot(ctx context.Context) (result myreadingSnapshot, err error) {
	select {
	case <-ctx.Done():
		return myreadingSnapshot{}, ctx.Err()
	default:
	}
	if b.page == nil {
		return myreadingSnapshot{}, errBrowserClosed
	}
	stop := b.interruptOnContext(ctx)
	defer func() {
		stop()
		if cause := ctx.Err(); cause != nil {
			result, err = myreadingSnapshot{}, cause
		}
	}()
	return b.currentSnapshot()
}

func (b *playwrightMyreadingBrowser) currentSnapshot() (myreadingSnapshot, error) {
	v, err := b.page.Evaluate(myreadingDOMSnapshotJS)
	if err != nil {
		return myreadingSnapshot{}, err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return myreadingSnapshot{}, err
	}
	var snap myreadingSnapshot
	if err = json.Unmarshal(data, &snap); err != nil {
		return snap, err
	}
	return snap, nil
}

func (b *playwrightMyreadingBrowser) Resource(ctx context.Context, rawURL string, transferred func(int64)) (payload []byte, contentType string, err error) {
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	default:
	}
	if b.page == nil {
		return nil, "", errBrowserClosed
	}
	stop := b.interruptOnContext(ctx)
	defer func() {
		stop()
		if cause := ctx.Err(); cause != nil {
			payload, contentType, err = nil, "", cause
		}
	}()
	if b.cdp != nil {
		if _, err := b.cdp.Send("Network.enable", map[string]any{}); err != nil {
			return nil, "", err
		}
		if _, err := b.cdp.Send("Network.setCacheDisabled", map[string]any{"cacheDisabled": true}); err != nil {
			return nil, "", err
		}
	}
	var requestID string
	var resourceBytes atomic.Int64
	handler := func(event map[string]any) {
		method, _ := event["method"].(string)
		params, _ := event["params"].(map[string]any)
		switch method {
		case "Network.requestWillBeSent":
			request, _ := params["request"].(map[string]any)
			if requestURL, _ := request["url"].(string); requestURL == rawURL {
				requestID, _ = params["requestId"].(string)
			}
		case "Network.dataReceived":
			id, _ := params["requestId"].(string)
			if id != "" && id == requestID {
				if n, ok := params["dataLength"].(float64); ok && n > 0 {
					resourceBytes.Add(int64(n))
				}
			}
			if id == requestID && id != "" && transferred != nil {
				if n, ok := params["encodedDataLength"].(float64); ok && n > 0 {
					transferred(int64(n))
				}
			}
		}
	}
	if b.cdp != nil {
		b.cdp.On("event", handler)
		defer b.cdp.RemoveListener("event", handler)
	}
	var value any
	response, err := b.page.ExpectResponse(func(responseURL string) bool {
		return responseURL == rawURL
	}, func() error {
		var evaluateErr error
		value, evaluateErr = b.page.Evaluate(`async (url) => {
		const absolute = value => { try { return value ? new URL(value, document.baseURI).href : ''; } catch (_) { return ''; } };
		const attrs = el => ['data-src','data-lazy-src','data-original','src'].map(name => absolute(el.getAttribute(name)));
		let image = Array.from(document.images).find(el => absolute(el.currentSrc) === url || attrs(el).includes(url));
		let temporary = false;
		if (!image) {
			image = document.createElement('img');
			image.style.cssText='position:fixed;left:-32000px;top:-32000px;width:1px;height:1px;opacity:0;pointer-events:none';
			(document.body || document.documentElement).appendChild(image);
			temporary = true;
		}
		image.loading='eager'; image.scrollIntoView({block:'center', inline:'nearest'});
		image.removeAttribute('srcset'); image.removeAttribute('data-srcset'); image.removeAttribute('data-lazy-srcset');
		image.src='data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==';
		await new Promise(resolve => setTimeout(resolve, 30));
		const loaded = await new Promise(resolve => {
			const timer=setTimeout(()=>resolve(false),30000);
			image.onload=()=>{
				if (image.currentSrc !== url) return;
				clearTimeout(timer);
				resolve(image.naturalWidth > 0 && image.naturalHeight > 0);
			};
			image.onerror=()=>{clearTimeout(timer);resolve(false)};
			image.src=url;
		});
		if (temporary) image.remove();
		return loaded ? {ok:true} : {ok:false, error:'reader image load failed'};
	}`, rawURL)
		return evaluateErr
	}, playwright.PageExpectResponseOptions{Timeout: playwright.Float(45_000)})
	if err != nil {
		return nil, "", err
	}
	_, hasRange := response.Headers()["content-range"]
	if err := validateMyreadingImageResponse(response.Status(), hasRange); err != nil {
		return nil, "", err
	}
	encoded, _ := json.Marshal(value)
	var result struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(encoded, &result); err != nil {
		return nil, "", err
	}
	if !result.OK {
		return nil, "", fmt.Errorf("browser fetch: %s", result.Error)
	}
	length, _ := strconv.ParseInt(response.Headers()["content-length"], 10, 64)
	if resourceBytes.Load() <= 0 &&
		(length <= 0 || response.Headers()["content-encoding"] != "") {
		return nil, "", fmt.Errorf("browser did not report a usable image size")
	}
	if length > maxMyreadingImageBytes || resourceBytes.Load() > maxMyreadingImageBytes {
		return nil, "", fmt.Errorf("browser image exceeds size limit")
	}
	payload, err = response.Body()
	if len(payload) > maxMyreadingImageBytes {
		return nil, "", fmt.Errorf("browser image exceeds size limit")
	}
	return payload, response.Headers()["content-type"], err
}
func (b *playwrightMyreadingBrowser) SetVisible(visible bool) error {
	return b.process.SetVisible(visible)
}
func (b *playwrightMyreadingBrowser) Cookies(ctx context.Context) ([]browserCookie, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	cs, err := b.ctx.Cookies()
	if err != nil {
		return nil, err
	}
	out := make([]browserCookie, 0, len(cs))
	for _, c := range cs {
		out = append(out, browserCookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path, Secure: c.Secure})
	}
	return out, nil
}
func (b *playwrightMyreadingBrowser) Close() {
	if b == nil {
		return
	}
	b.close.Do(func() {
		// A disconnected browser can leave CDP requests waiting for a reply.
		// Limit graceful shutdown and stop the owned driver to release them.
		limit := time.AfterFunc(2*time.Second, b.stopDriver)
		if !b.interrupted.Load() && b.browser != nil {
			// Close on an attached Playwright browser disconnects the client.
			// Ask the Chromium process we launched to exit before disconnecting.
			if b.process != nil {
				if session, err := b.browser.NewBrowserCDPSession(); err == nil {
					_, _ = session.Send("Browser.close", nil)
				}
			}
			_ = b.browser.Close()
		}
		limit.Stop()
		b.stopDriver()
		if b.process != nil {
			b.process.Close()
		}
	})
}

func (b *playwrightMyreadingBrowser) stopDriver() {
	b.driverStop.Do(func() {
		if b.pw != nil {
			_ = b.pw.Stop()
		}
	})
}
