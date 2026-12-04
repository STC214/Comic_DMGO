package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"comic_downloader/imageconvert"
)

const myreadingDOMSnapshotJS = `() => {
	const srcsetURL = (value) => {
	  const item = (value || '').split(',').map(x => x.trim()).filter(Boolean).pop() || '';
	  return item.split(/\s+/)[0] || '';
	};
  const pick = (el) => el.getAttribute('data-src') || el.getAttribute('data-lazy-src') ||
	  el.getAttribute('data-original') || srcsetURL(el.getAttribute('data-srcset')) ||
	  srcsetURL(el.getAttribute('data-lazy-srcset')) || el.currentSrc || srcsetURL(el.getAttribute('srcset')) || el.src || '';
  const contentSelectors = [
    '.entry-content',
    'html body.wp-singular.post-template-default.single.single-post.postid-1042843.single-format-standard.wp-theme-genesis.wp-child-theme-mrm.mrm\\_guest.full-width-content.genesis-breadcrumbs-hidden.genesis-footer-widgets-visible.wpdiscuz\\_7\\.6\\.68 div.site-container div.site-inner div.content-sidebar-wrap main.content article.post-1042843.post.type-post.status-publish.format-standard.has-post-thumbnail.category-pokemon-dj.lang-jp.genre-yaoi.artist-mizugi.entry div.entry-content'
  ];
  let root = null;
  for (const selector of contentSelectors) {
    root = document.querySelector(selector);
    if (root) break;
  }
  root = root || document.evaluate('/html/body/div[1]/div/div/main/article/div[1]', document, null, XPathResult.FIRST_ORDERED_NODE_TYPE, null).singleNodeValue;
  const images = root ? [...root.querySelectorAll('img')].map(pick).filter(Boolean).map(x => new URL(x, location.href).href) : [];
  const nextEl = document.querySelector('a[rel="next"], a.next, .post-page-numbers.next, .pagination a.next');
  const text = (document.body && document.body.innerText || '').toLowerCase();
  const pageTitle = (document.title || '').trim();
  const challenge = !!document.querySelector(
    'iframe[src*="challenge"], input[name="cf-turnstile-response"], .cf-turnstile, #challenge-running, #challenge-stage, form#challenge-form, script[src*="/cdn-cgi/challenge-platform/"]'
  ) || /^just a moment(?:\.{3})?$/i.test(pageTitle) ||
    /attention required.*cloudflare/i.test(pageTitle) ||
    text.includes('verification required') || text.includes('verify you are human') ||
    text.includes('checking your browser') || text.includes('performing security verification') ||
    text.includes('enable javascript and cookies to continue');
  return {
    url: location.href,
    title: (document.querySelector('h1.entry-title, article h1, main h1, h1') || {}).textContent || document.title || '',
    images,
    next: nextEl ? new URL(nextEl.href, location.href).href : '',
    verification: challenge
  };
}`

const myreadingLoadImagesJS = `async () => {
	let stable = 0, previousHeight = 0, previousCount = 0;
	for (let step = 0; step < 80 && stable < 3; step++) {
	  const height = Math.max(document.body.scrollHeight, document.documentElement.scrollHeight);
	  const contentSelectors = [
	    '.entry-content',
	    'html body.wp-singular.post-template-default.single.single-post.postid-1042843.single-format-standard.wp-theme-genesis.wp-child-theme-mrm.mrm\\_guest.full-width-content.genesis-breadcrumbs-hidden.genesis-footer-widgets-visible.wpdiscuz\\_7\\.6\\.68 div.site-container div.site-inner div.content-sidebar-wrap main.content article.post-1042843.post.type-post.status-publish.format-standard.has-post-thumbnail.category-pokemon-dj.lang-jp.genre-yaoi.artist-mizugi.entry div.entry-content'
	  ];
	  let root = null;
	  for (const selector of contentSelectors) {
	    root = document.querySelector(selector);
	    if (root) break;
	  }
	  root = root || document.evaluate('/html/body/div[1]/div/div/main/article/div[1]', document, null, XPathResult.FIRST_ORDERED_NODE_TYPE, null).singleNodeValue;
	  const count = root ? root.querySelectorAll('img').length : 0;
	  window.scrollBy(0, Math.max(320, Math.floor(window.innerHeight * 0.75)));
	  await new Promise(resolve => setTimeout(resolve, 180));
	  const atBottom = window.scrollY + window.innerHeight >= height - 8;
	  if (atBottom && height === previousHeight && count === previousCount) stable++; else stable = 0;
	  previousHeight = height; previousCount = count;
	}
	return {height: document.body.scrollHeight, count: document.images.length};
}`

type myreadingSnapshot struct {
	URL          string   `json:"url"`
	Title        string   `json:"title"`
	Images       []string `json:"images"`
	Next         string   `json:"next"`
	Verification bool     `json:"verification"`
}

type browserCookie struct {
	Name, Value, Domain, Path string
	Secure                    bool
}

type myreadingBrowser interface {
	Snapshot(ctx context.Context, target string) (myreadingSnapshot, error)
	CurrentSnapshot(ctx context.Context) (myreadingSnapshot, error)
	Resource(ctx context.Context, rawURL string, transferred func(int64)) ([]byte, string, error)
	SetVisible(visible bool) error
	Cookies(ctx context.Context) ([]browserCookie, error)
	Close()
}

type myreadingAdblockBrowser interface {
	installAdblock(context.Context, *adblockRules) error
	pauseAdblock(bool)
	adblockMatches() uint64
}

func attachMyreadingAdblock(ctx context.Context, browser myreadingBrowser, rules *adblockRules, paused bool) func() {
	filter, ok := browser.(myreadingAdblockBrowser)
	if rules == nil || !ok {
		return func() {}
	}
	filter.pauseAdblock(paused)
	if err := filter.installAdblock(ctx, rules); err != nil {
		filter.pauseAdblock(true)
		log.Printf("myreading adblock not installed: %v", err)
		return func() {}
	}
	log.Printf("myreading adblock installed: rules=%d", len(rules.block))
	return func() { log.Printf("myreading adblock blocked requests: %d", filter.adblockMatches()) }
}

func pauseMyreadingAdblock(browser myreadingBrowser, paused bool) {
	if filter, ok := browser.(myreadingAdblockBrowser); ok {
		filter.pauseAdblock(paused)
	}
}

type goMyreadingControl struct {
	once    sync.Once
	cancel  context.CancelFunc
	mu      sync.Mutex
	browser myreadingBrowser
	closed  bool
}

func (c *goMyreadingControl) Close() {
	c.once.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.mu.Lock()
		c.closed = true
		browser := c.browser
		c.browser = nil
		c.mu.Unlock()
		if browser != nil {
			browser.Close()
		}
	})
}

func (c *goMyreadingControl) ReleaseBrowser() {
	c.mu.Lock()
	browser := c.browser
	c.browser = nil
	c.mu.Unlock()
	if browser != nil {
		browser.Close()
	}
}

func (c *goMyreadingControl) SetBrowser(browser myreadingBrowser) bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		browser.Close()
		return false
	}
	c.browser = browser
	c.mu.Unlock()
	return true
}

type myreadingConfig struct {
	Engine       string `json:"engine"`
	Proxy        string `json:"proxy"`
	MaxPages     int    `json:"maxPages"`
	Retries      int    `json:"retries"`
	RequestDelay int    `json:"requestDelayMs"`
	PageTimeout  int    `json:"pageTimeoutSeconds"`
}

const (
	maxMyreadingPages        = 5000
	maxMyreadingPageTimeout  = 1800
	maxMyreadingRetries      = 20
	maxMyreadingRequestDelay = 60000
)

func loadMyreadingConfig() myreadingConfig {
	cfg := myreadingConfig{Engine: "rod", MaxPages: 100, Retries: 3, RequestDelay: 250, PageTimeout: 90}
	path := resourcePath("config.json")
	if data, err := os.ReadFile(path); err == nil {
		parsed := &myreadingConfig{}
		*parsed = cfg
		if err := json.Unmarshal(data, &parsed); err != nil || parsed == nil {
			// Avoid logging the configuration's values, which can include
			// credentials in the proxy address.
			log.Printf("invalid MyReading config %q; ignoring entire file and using defaults", path)
		} else {
			cfg = *parsed
		}
	} else if !os.IsNotExist(err) {
		log.Printf("could not read MyReading config %q: %v; using defaults", path, err)
	}
	if v := strings.TrimSpace(os.Getenv("MYREADING_ENGINE")); v != "" {
		cfg.Engine = v
	}
	cfg.Engine = strings.ToLower(strings.TrimSpace(cfg.Engine))
	if cfg.Engine != "playwright" {
		cfg.Engine = "rod"
	}
	if cfg.MaxPages < 1 {
		cfg.MaxPages = 100
	}
	if cfg.Retries < 1 {
		cfg.Retries = 3
	}
	if cfg.PageTimeout < 10 {
		cfg.PageTimeout = 90
	}
	cfg.MaxPages = min(cfg.MaxPages, maxMyreadingPages)
	cfg.PageTimeout = min(cfg.PageTimeout, maxMyreadingPageTimeout)
	cfg.Retries = min(cfg.Retries, maxMyreadingRetries)
	cfg.RequestDelay = min(cfg.RequestDelay, maxMyreadingRequestDelay)
	if cfg.RequestDelay < 0 {
		cfg.RequestDelay = 0
	}
	return cfg
}

func (m *Manager) runGoMyreadingTask(id int, task Task, adapter siteAdapter) {
	if !m.setState(id, TaskRunning, .03, "starting Go browser engine") {
		return
	}
	startURL, urlErr := parseTaskWebURL(task.URL)
	if urlErr != nil {
		m.setState(id, TaskError, 0, urlErr.Error())
		return
	}
	cfg := loadMyreadingConfig()
	pageTimeout := time.Duration(cfg.PageTimeout) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), pageTimeout*time.Duration(cfg.MaxPages))
	snapshot := func(browser myreadingBrowser, target string) (myreadingSnapshot, error) {
		pageCtx, stop := context.WithTimeout(ctx, pageTimeout)
		defer stop()
		result, err := browser.Snapshot(pageCtx, target)
		if ctxErr := pageCtx.Err(); ctxErr != nil {
			return myreadingSnapshot{}, ctxErr
		}
		return result, err
	}
	control := &goMyreadingControl{cancel: cancel}
	defer control.Close()
	if !m.registerActiveWorker(id, control) {
		return
	}
	defer m.unregisterActiveWorker(id, control)
	defer func() {
		// Startup and visibility changes can return after the deadline without
		// going through a browser request's error branch.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.setState(id, TaskError, 0, "download timed out; retry the task")
		}
	}()
	browserPath := currentChromiumPath()
	if strings.TrimSpace(browserPath) == "" {
		m.setState(id, TaskError, .03, "chromium executable not configured")
		return
	}
	// Match the established desktop flow: seed every task profile from the real
	// Chromium user data (or the verified fallback) instead of starting empty.
	profile, profileErr := ensureTaskBrowserProfile(id, adapter.name, cfg.Engine, browserPath, "", false)
	if profileErr != nil {
		m.setState(id, TaskError, .03, "profile: "+profileErr.Error())
		return
	}
	defer func() {
		control.Close()
		if cleanupErr := cleanupTaskBrowserProfiles(id, adapter.name); cleanupErr != nil {
			log.Printf("myreading deferred task resource cleanup warning id=%d err=%v", id, cleanupErr)
		}
	}()
	if ctx.Err() != nil {
		return
	}
	// The source desktop implementation succeeds by opening an ordinary visible
	// Chromium window first. Keep the UI's historical headless field for task
	// compatibility, but run myreading in the real headed browser from launch.
	browserHeadless := false
	log.Printf("myreading real-browser mode id=%d requestedHeadless=%v effectiveHeadless=%v browser=%s", id, task.Headless, browserHeadless, browserPath)
	browser, err := createMyreadingBrowser(cfg.Engine, browserPath, profile, browserHeadless, cfg.Proxy)
	if err != nil {
		m.setState(id, TaskError, .04, cfg.Engine+" start: "+err.Error())
		return
	}
	if !control.SetBrowser(browser) || ctx.Err() != nil {
		return
	}
	// Keep the real headed Chrome process (and therefore its verified rendering
	// behavior), but hide its native window until a challenge actually needs the
	// user's input. Hiding does not change the page viewport or browser mode.
	if hideErr := browser.SetVisible(false); hideErr != nil {
		log.Printf("myreading initial browser hide warning id=%d err=%v", id, hideErr)
	}
	rules := currentAdblockRules()
	defer attachMyreadingAdblock(ctx, browser, rules, false)()

	m.setState(id, TaskRunning, .08, "collecting reader pages with "+cfg.Engine)
	seenPages := map[string]bool{}
	imageSources := map[string]string{}
	var images []string
	// Keep task.URL unchanged for existing output names and resume records.
	current, title := startURL.String(), strings.TrimSpace(task.Title)
	if isMyreadingChallengeTitle(title) {
		title = ""
	}
	verificationCompleted := false
	for pageNo := 1; current != "" && pageNo <= cfg.MaxPages; pageNo++ {
		if m.isStopped(id) {
			return
		}
		key := canonicalTaskURL(current)
		if seenPages[key] {
			m.setState(id, TaskError, .15, "reader pagination repeated a page; download incomplete")
			return
		}
		seenPages[key] = true
		snap, snapErr := snapshot(browser, current)
		if snapErr != nil {
			m.setState(id, TaskError, .1, "page collection: "+snapErr.Error())
			return
		}
		snap.Verification = snap.Verification || isMyreadingVerificationSnapshot(snap)
		if snap.Verification {
			pauseMyreadingAdblock(browser, true)
			if browserHeadless {
				control.ReleaseBrowser()
				if err := quiesceBrowserProfile(profile); err != nil {
					m.setState(id, TaskError, .1, "profile release: "+err.Error())
					return
				}
				browser, err = createMyreadingBrowser(cfg.Engine, browserPath, profile, false, cfg.Proxy)
				if err != nil {
					m.setState(id, TaskError, .1, "visible browser: "+err.Error())
					return
				}
				if !control.SetBrowser(browser) || ctx.Err() != nil {
					return
				}
				defer attachMyreadingAdblock(ctx, browser, rules, true)()
				if snap, snapErr = snapshot(browser, current); snapErr != nil {
					if m.isStopped(id) {
						return
					}
					m.setState(id, TaskError, .1, "visible browser: "+snapErr.Error())
					return
				}
				snap.Verification = snap.Verification || isMyreadingVerificationSnapshot(snap)
			}
			if showErr := browser.SetVisible(true); showErr != nil {
				m.setState(id, TaskError, .1, "could not show the verification browser; retry the task: "+showErr.Error())
				return
			}
			if !m.setState(id, TaskWaitingVerification, .1, "complete verification in the visible browser") {
				return
			}
			deadline := time.Now().Add(10 * time.Minute)
			for snap.Verification && time.Now().Before(deadline) {
				if m.isStopped(id) {
					return
				}
				select {
				case <-ctx.Done():
					m.setStateIfCurrent(id, TaskWaitingVerification, TaskError, .1, "download timed out during verification; retry the task")
					return
				case <-time.After(2 * time.Second):
				}
				snap, snapErr = browser.CurrentSnapshot(ctx)
				if snapErr != nil {
					if m.isStopped(id) {
						return
					}
					m.setStateIfCurrent(id, TaskWaitingVerification, TaskError, .1, "verification browser: "+snapErr.Error())
					return
				}
				snap.Verification = snap.Verification || isMyreadingVerificationSnapshot(snap)
			}
			if snap.Verification {
				m.setStateIfCurrent(id, TaskWaitingVerification, TaskError, .1, "verification timed out")
				return
			}
			m.setStateIfCurrent(id, TaskWaitingVerification, TaskRunning, .12, "verification complete; collecting reader")
			if hideErr := browser.SetVisible(false); hideErr != nil {
				log.Printf("myreading verified browser hide warning id=%d err=%v", id, hideErr)
			}
			verificationCompleted = true
			snap, snapErr = snapshot(browser, current)
			if snapErr != nil {
				m.setState(id, TaskError, .12, "reader after verification: "+snapErr.Error())
				return
			}
			snap.Verification = snap.Verification || isMyreadingVerificationSnapshot(snap)
			if snap.Verification {
				m.setState(id, TaskError, .12, "verification reappeared after confirmation; retry the task")
				return
			}
		}
		// Verification can redirect temporarily. Check the final reader URL
		// after it has finished, before accepting any title or images.
		if !sameComicPage(task.URL, snap.URL) {
			m.setState(id, TaskError, .15, fmt.Sprintf("reader page %d left the requested comic; download incomplete", pageNo))
			return
		}
		resolvedKey := canonicalTaskURL(snap.URL)
		if resolvedKey != key && seenPages[resolvedKey] {
			m.setState(id, TaskError, .15, "reader pagination repeated a page; download incomplete")
			return
		}
		seenPages[resolvedKey] = true
		pauseMyreadingAdblock(browser, false)
		if title == "" {
			title = strings.TrimSpace(snap.Title)
			if title != "" {
				m.setTitle(id, title)
			}
		}
		hasReaderImage := false
		for _, raw := range snap.Images {
			u := normalizeImageURL(raw)
			if u == "" {
				continue
			}
			hasReaderImage = true
			if _, seen := imageSources[u]; !seen {
				imageSources[u] = myreadingImageReferrer(snap.URL)
				images = append(images, u)
			}
		}
		if !hasReaderImage {
			m.setState(id, TaskError, .15, fmt.Sprintf("reader page %d has no images; download incomplete", pageNo))
			return
		}
		m.setState(id, TaskRunning, minFloat(.45, .10+float64(pageNo)*.03), fmt.Sprintf("collected page %d, images %d", pageNo, len(images)))
		next := strings.TrimSpace(snap.Next)
		if strings.HasPrefix(next, "#") || (strings.Contains(next, "#") && canonicalTaskURL(next) == resolvedKey) {
			next = ""
		}
		if next != "" && !sameComicPage(task.URL, next) {
			log.Printf("myreading ignored out-of-scope next page id=%d current=%s next=%s", id, current, next)
			next = ""
		}
		current = next
		if current != "" && pageNo < cfg.MaxPages && cfg.RequestDelay > 0 {
			select {
			case <-ctx.Done():
				m.setState(id, TaskError, .15, "reader collection interrupted: "+ctx.Err().Error())
				return
			case <-time.After(time.Duration(cfg.RequestDelay) * time.Millisecond):
			}
		}
	}
	if current != "" {
		m.setState(id, TaskError, .15, fmt.Sprintf("reader page limit reached (%d); increase maxPages and retry", cfg.MaxPages))
		return
	}
	if len(images) == 0 {
		m.setState(id, TaskError, .15, "no reader images found")
		return
	}
	root := strings.TrimSpace(task.DownloadRoot)
	if root == "" {
		root = adapter.outputDir()
	}
	if title == "" {
		title = fallbackMyreadingTitle(root, task, images)
		m.setTitle(id, title)
	}
	// Existing title-only directories are left intact. They do not prove
	// ownership of their numbered files and are not resume candidates.
	out := myreadingTaskOutputDir(root, title, task, images)
	if err = os.MkdirAll(out, 0o755); err != nil {
		m.setState(id, TaskError, .45, "output: "+err.Error())
		return
	}
	m.setOutputDir(id, out)
	// Explicit image downloads already selected by the reader bypass ad rules.
	pauseMyreadingAdblock(browser, true)
	cookies, _ := browser.Cookies(ctx)
	speed := newDownloadSpeedTracker(time.Now())
	var liveTransferred atomic.Int64
	speedStop := make(chan struct{})
	speedStopped := make(chan struct{})
	go func() {
		defer close(speedStopped)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-speedStop:
				return
			case now := <-ticker.C:
				if !m.isStopped(id) {
					if text := speed.Update(now, liveTransferred.Load()); text != "" {
						m.setTaskSpeed(id, text)
					}
				}
			}
		}
	}()
	m.setTaskSpeed(id, "实时 计算中")
	downloadProgress := func(committed int) float64 {
		return .45 + .53*float64(committed)/float64(len(images))
	}
	m.setState(id, TaskRunning, downloadProgress(0), fmt.Sprintf("downloading images 0/%d", len(images)))
	downloaded, totalBytes, err := downloadMyreadingImagesFromPages(ctx, browser, images, task.URL, imageSources, cfg.Proxy, out, cookies, cfg.Retries, func(done, total int, bytes, transferred int64) {
		if m.isStopped(id) {
			cancel()
			return
		}
		if text := speed.Update(time.Now(), transferred); text != "" {
			m.setTaskSpeed(id, text)
		}
		m.setState(id, TaskRunning, downloadProgress(done), fmt.Sprintf("downloading images %d/%d", done, total))
	}, func(transferred int64) {
		liveTransferred.Store(transferred)
		if text := speed.Update(time.Now(), transferred); text != "" {
			m.setTaskSpeed(id, text)
		}
	})
	close(speedStop)
	<-speedStopped
	if err != nil {
		if text := speed.Average(time.Now()); text != "" {
			m.setTaskSpeed(id, text)
		}
		m.setState(id, TaskError, downloadProgress(downloaded), err.Error())
		return
	}
	if text := speed.Average(time.Now()); text != "" {
		m.setTaskSpeed(id, text)
	}
	control.ReleaseBrowser()
	if releaseErr := quiesceBrowserProfile(profile); releaseErr != nil {
		log.Printf("myreading profile release warning id=%d err=%v", id, releaseErr)
	} else if _, updateErr := updateVerifiedBrowserProfile(adapter.name, profile); updateErr != nil {
		log.Printf("myreading profile baseline warning id=%d verified=%v err=%v", id, verificationCompleted, updateErr)
	}
	result := map[string]any{"ok": true, "worker": "go-" + cfg.Engine, "title": title, "display_title": title,
		"output_dir": out, "expected_pages": len(images), "downloaded_pages": downloaded, "bytes": totalBytes}
	adapter.handleResult(m, id, task, result, out)
	log.Printf("myreading Go engine complete id=%d engine=%s images=%d bytes=%d output=%s", id, cfg.Engine, downloaded, totalBytes, out)
}

type downloadSpeedTracker struct {
	mu        sync.Mutex
	startedAt time.Time
	lastAt    time.Time
	lastBytes int64
	bytes     int64
}

func newDownloadSpeedTracker(now time.Time) *downloadSpeedTracker {
	return &downloadSpeedTracker{startedAt: now, lastAt: now}
}

func (s *downloadSpeedTracker) Update(now time.Time, totalBytes int64) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if totalBytes < s.lastBytes {
		return ""
	}
	s.bytes = totalBytes
	elapsed := now.Sub(s.lastAt).Seconds()
	delta := totalBytes - s.lastBytes
	if elapsed < 0.25 {
		return ""
	}
	s.lastAt, s.lastBytes = now, totalBytes
	if delta == 0 {
		return "实时 0 B/s"
	}
	return formatRealtimeByteRate(float64(delta) / elapsed)
}

func (s *downloadSpeedTracker) Average(now time.Time) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bytes <= 0 {
		return ""
	}
	elapsed := now.Sub(s.startedAt).Seconds()
	if elapsed <= 0 {
		return ""
	}
	return formatAverageByteRate(float64(s.bytes) / elapsed)
}

func isMyreadingChallengeTitle(title string) bool {
	title = strings.ToLower(strings.TrimSpace(title))
	return title == "just a moment" || title == "just a moment..." ||
		(strings.Contains(title, "attention required") && strings.Contains(title, "cloudflare"))
}

func isMyreadingVerificationSnapshot(snap myreadingSnapshot) bool {
	return len(snap.Images) == 0 && isMyreadingChallengeTitle(snap.Title)
}

var myreadingPageSuffix = regexp.MustCompile(`(?i)/(?:page/)?\d+$`)

func sameComicPage(initial, candidate string) bool {
	base, err := parseTaskWebURL(initial)
	if err != nil {
		return false
	}
	next, err := url.Parse(strings.TrimSpace(candidate))
	if err != nil || (next.Scheme != "http" && next.Scheme != "https") || !strings.EqualFold(base.Hostname(), next.Hostname()) {
		return false
	}
	basePath := strings.TrimSuffix(filepath.ToSlash(base.EscapedPath()), "/")
	nextPath := strings.TrimSuffix(filepath.ToSlash(next.EscapedPath()), "/")
	if basePath == nextPath {
		return true
	}
	root := myreadingPageSuffix.ReplaceAllString(basePath, "")
	if root == "" {
		root = basePath
	}
	return root != "" && (nextPath == root || myreadingPageSuffix.ReplaceAllString(nextPath, "") == root)
}

func newMyreadingBrowser(engine, bin, profile string, headless bool, proxy string) (myreadingBrowser, error) {
	if engine == "playwright" {
		return newPlaywrightMyreadingBrowser(bin, profile, headless, proxy)
	}
	return newRodMyreadingBrowser(bin, profile, headless, proxy)
}

var createMyreadingBrowser = newMyreadingBrowser

func normalizeImageURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	// The fragment is not part of the HTTP request for a raster image.
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

var unsafePathChars = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)

func sanitizePathComponent(s string) string {
	s = strings.Trim(strings.TrimSpace(unsafePathChars.ReplaceAllString(s, "_")), ". ")
	if len([]rune(s)) > 120 {
		s = string([]rune(s)[:120])
	}
	// Truncation can expose a trailing space or dot even when the original
	// value was already trimmed. Windows removes those characters when it
	// creates the directory, so retaining them here makes subsequent file
	// opens address a different path.
	s = strings.TrimRight(s, ". ")
	if s == "" {
		return "untitled"
	}
	return s
}

func myreadingTaskOutputDir(root, title string, task Task, images []string) string {
	key := sha256.Sum256([]byte(strings.TrimSpace(task.URL)))
	pages := sha256.New()
	for _, imageURL := range images {
		_, _ = io.WriteString(pages, stableMyreadingImageURL(imageURL))
		_, _ = pages.Write([]byte{0})
	}
	prefix := fmt.Sprintf("comic-%d-%x-%x-", task.ID, key[:8], pages.Sum(nil)[:8])
	name := sanitizePathComponent(title)
	// The ASCII prefix already consumes len(prefix) UTF-16 code units.
	units := len(prefix)
	for offset, r := range name {
		units++
		if r > 0xffff {
			units++
		}
		if units > 255 {
			name = strings.TrimRight(name[:offset], ". ")
			break
		}
	}
	return filepath.Join(root, prefix+name)
}

func fallbackMyreadingTitle(root string, task Task, images []string) string {
	prior := filepath.Base(task.OutputDir)
	if _, stamp, ok := strings.Cut(prior, "-myreading-"); ok {
		if _, err := time.Parse("20060102-150405", stamp); err == nil {
			title := "myreading-" + stamp
			expected := myreadingTaskOutputDir(root, title, task, images)
			// Only recognize a legacy path recomputed from this task, root
			// and image list. Never use an arbitrary stored output directory.
			if filepath.Clean(task.OutputDir) == filepath.Clean(expected) {
				if info, err := os.Lstat(expected); err == nil && info.IsDir() {
					return title
				}
			}
		}
	}
	return fmt.Sprintf("myreading-%d", task.ID)
}

// Only remove explicitly recognized access parameters from the directory key.
// Page records still bind the complete URL: changed parameters require
// downloading and validating the resource before reusing or replacing bytes.
func stableMyreadingImageURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return raw
	}
	parts := strings.Split(u.RawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		name, _, _ := strings.Cut(part, "=")
		switch name {
		case "token", "signature", "expires":
		default:
			kept = append(kept, part)
		}
	}
	u.RawQuery = strings.Join(kept, "&")
	return u.String()
}

const maxMyreadingImageBytes = 80 << 20
const maxComicImagePixels = 24_000_000

type myreadingPageRecord struct {
	Source     [32]byte
	Name       string
	Digest     string `json:",omitempty"`
	Validation int    `json:",omitempty"`
}

const maxMyreadingPageRecordBytes = 1024
const myreadingImageValidationVersion = 3

func readMyreadingPageRecord(raw []byte, index int) (myreadingPageRecord, bool) {
	var record myreadingPageRecord
	if len(raw) > maxMyreadingPageRecordBytes || json.Unmarshal(raw, &record) != nil || record.Source == ([32]byte{}) ||
		(record.Digest != "" && !validPageDigest(record.Digest)) {
		return myreadingPageRecord{}, false
	}
	if _, err := persistedStateFields(raw); err != nil {
		return myreadingPageRecord{}, false
	}
	ext := filepath.Ext(record.Name)
	if imageconvert.CanonicalImageExtension(ext) == "" || record.Name != fmt.Sprintf("%04d%s", index+1, ext) {
		return myreadingPageRecord{}, false
	}
	return record, true
}

func loadMyreadingPageRecord(path string, index int) (myreadingPageRecord, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMyreadingPageRecordBytes {
		return myreadingPageRecord{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return myreadingPageRecord{}, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxMyreadingPageRecordBytes+1))
	if err != nil {
		return myreadingPageRecord{}, false
	}
	return readMyreadingPageRecord(raw, index)
}

func downloadMyreadingImages(ctx context.Context, browser myreadingBrowser, images []string, referer, out string, cookies []browserCookie, retries int, progress func(int, int, int64, int64), transferProgress func(int64)) (int, int64, error) {
	return downloadMyreadingImagesFromPages(ctx, browser, images, referer, nil, "", out, cookies, retries, progress, transferProgress)
}

func myreadingImageReferrer(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.User = nil
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

// None of the download adapters request byte ranges. A decodable image does
// not prove that its response covered the whole resource.
func validateMyreadingImageResponse(status int, hasContentRange bool) error {
	if status == http.StatusPartialContent || hasContentRange {
		return fmt.Errorf("partial image response (HTTP %d)", status)
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected image HTTP %d", status)
	}
	return nil
}

func myreadingFallbackProxy(raw string) (*http.Transport, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil // Preserve the default transport (including environment proxy settings).
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("could not configure the HTTP fallback proxy transport")
	}
	if strings.EqualFold(raw, "direct://") {
		transport := base.Clone()
		transport.Proxy = nil
		return transport, nil
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || strings.ContainsAny(raw, " \t\r\n;,") || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid HTTP fallback proxy; use a single proxy URL or host:port")
	}
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errors.New("unsupported HTTP fallback proxy scheme")
	}
	transport := base.Clone()
	transport.Proxy = http.ProxyURL(u)
	return transport, nil
}

func downloadMyreadingImagesFromPages(ctx context.Context, browser myreadingBrowser, images []string, taskURL string, imageSources map[string]string, proxy, out string, cookies []browserCookie, retries int, progress func(int, int, int64, int64), transferProgress func(int64)) (int, int64, error) {
	recordDir := filepath.Join(out, ".comic-pages")
	if err := os.MkdirAll(recordDir, 0755); err != nil {
		return 0, 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if err := recoverMyreadingPageCommits(out, recordDir); err != nil {
		return 0, 0, err
	}
	jar, _ := cookiejar.New(nil)
	byHost := map[string][]*http.Cookie{}
	for _, c := range cookies {
		domain := strings.TrimPrefix(c.Domain, ".")
		if domain == "" {
			continue
		}
		scheme := "http"
		if c.Secure {
			scheme = "https"
		}
		u, err := url.Parse(scheme + "://" + domain)
		if err != nil || u.Hostname() == "" {
			continue
		}
		byHost[u.String()] = append(byHost[u.String()], &http.Cookie{Name: c.Name, Value: c.Value, Path: c.Path, Domain: c.Domain, Secure: c.Secure})
	}
	for raw, cs := range byHost {
		u, _ := url.Parse(raw)
		jar.SetCookies(u, cs)
	}
	client := &http.Client{Jar: jar, Timeout: 90 * time.Second}
	transport, proxyErr := myreadingFallbackProxy(proxy)
	if transport != nil {
		client.Transport = transport
		defer transport.CloseIdleConnections()
	}
	var totalBytes int64
	var transferredBytes atomic.Int64
	reportTransfer := func(delta int64) {
		if delta <= 0 {
			return
		}
		current := transferredBytes.Add(delta)
		if transferProgress != nil {
			transferProgress(current)
		}
	}
	for i, raw := range images {
		if err := ctx.Err(); err != nil {
			return i, totalBytes, err
		}
		var last, browserFailure error
		// Keep existing resume records compatible: the task URL, not the
		// effective Referer, defines the page's existing provenance key.
		source := sha256.Sum256([]byte(taskURL + "\x00" + raw))
		recordPath := filepath.Join(recordDir, fmt.Sprintf("%04d.json", i+1))
		record, managed := loadMyreadingPageRecord(recordPath, i)
		// Older records may certify valid bytes from a partial response. A
		// local re-decode cannot recover the original response headers;
		// fetch once again and keep the old files until replacement commits.
		if managed && record.Source == source && record.Digest != "" && record.Validation == myreadingImageValidationVersion {
			existing := filepath.Join(out, record.Name)
			digest, digestErr := pageFileDigest(existing, maxMyreadingImageBytes)
			info, statErr := os.Lstat(existing)
			reusable := digestErr == nil && digest == record.Digest && statErr == nil && info.Mode().IsRegular()
			if reusable {
				if err := ctx.Err(); err != nil {
					return i, totalBytes, err
				}
				totalBytes += info.Size()
				progress(i+1, len(images), totalBytes, transferredBytes.Load())
				log.Printf("myreading browser resource reused image=%d/%d bytes=%d", i+1, len(images), info.Size())
				continue
			}
		}
		if browser != nil {
			var browserTransferred atomic.Int64
			payload, contentType, resourceErr := browser.Resource(ctx, raw, func(delta int64) {
				browserTransferred.Add(delta)
				reportTransfer(delta)
			})
			if err := ctx.Err(); err != nil {
				return i, totalBytes, err
			}
			if resourceErr == nil {
				n, saveErr := saveMyreadingImageBytes(ctx, payload, contentType, out, recordPath, i+1, record.Name, source)
				if err := ctx.Err(); err != nil {
					return i, totalBytes, err
				}
				if saveErr == nil {
					totalBytes += n
					if observed := browserTransferred.Load(); observed < n {
						reportTransfer(n - observed)
					}
					progress(i+1, len(images), totalBytes, transferredBytes.Load())
					continue
				}
				resourceErr = saveErr
			}
			last = resourceErr
			browserFailure = resourceErr
			log.Printf("myreading browser resource fallback image=%d/%d url=%s err=%v", i+1, len(images), raw, resourceErr)
		}
		// A browser-only proxy configuration must not silently turn an
		// HTTP fallback into a direct request.
		if proxyErr != nil {
			return i, totalBytes, proxyErr
		}
		referrer := imageSources[raw]
		if referrer == "" {
			referrer = myreadingImageReferrer(taskURL)
		}
		for attempt := 1; attempt <= retries; attempt++ {
			if err := ctx.Err(); err != nil {
				return i, totalBytes, err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
			if err != nil {
				return i, totalBytes, err
			}
			if referrer != "" {
				req.Header.Set("Referer", referrer)
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/145 Safari/537.36")
			resp, err := client.Do(req)
			if err != nil {
				last = err
				select {
				case <-ctx.Done():
					return i, totalBytes, ctx.Err()
				case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
				}
				continue
			}
			if responseErr := validateMyreadingImageResponse(resp.StatusCode, len(resp.Header.Values("Content-Range")) > 0); responseErr != nil {
				last = responseErr
				resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					break
				}
				continue
			}
			if resp.ContentLength > maxMyreadingImageBytes {
				resp.Body.Close()
				last = fmt.Errorf("image %d exceeds download limit", i+1)
				break
			}
			f, ferr := os.CreateTemp(out, ".download-page-*")
			if ferr != nil {
				resp.Body.Close()
				return i, totalBytes, ferr
			}
			tmp := f.Name()
			n, cerr := io.Copy(&transferCountingWriter{writer: f, report: reportTransfer}, io.LimitReader(resp.Body, maxMyreadingImageBytes+1))
			closeErr := f.Close()
			resp.Body.Close()
			if cerr == nil {
				cerr = closeErr
			}
			if n > maxMyreadingImageBytes {
				cerr = fmt.Errorf("image %d exceeds download limit", i+1)
			}
			if cerr != nil {
				os.Remove(tmp)
				last = cerr
				continue
			}
			if err = ctx.Err(); err != nil {
				_ = os.Remove(tmp)
				return i, totalBytes, err
			}
			ext, validationErr := detectedDownloadedImageExtension(tmp, resp.Header.Get("Content-Type"))
			if validationErr != nil {
				_ = os.Remove(tmp)
				last = fmt.Errorf("image %d validation: %w", i+1, validationErr)
				continue
			}
			name := fmt.Sprintf("%04d%s", i+1, ext)
			if err = publishMyreadingPage(ctx, tmp, out, recordPath, name, record.Name, source); err != nil {
				os.Remove(tmp)
				return i, totalBytes, err
			}
			_ = os.Remove(tmp) // Matching unmanaged images only publish a record.
			totalBytes += n
			last = nil
			break
		}
		if err := ctx.Err(); err != nil {
			return i, totalBytes, err
		}
		if last != nil {
			if browserFailure != nil {
				last = fmt.Errorf("browser resource: %v; HTTP fallback: %w", browserFailure, last)
			}
			return i, totalBytes, fmt.Errorf("download image %d/%d: %w", i+1, len(images), last)
		}
		progress(i+1, len(images), totalBytes, transferredBytes.Load())
	}
	if err := ctx.Err(); err != nil {
		return len(images), totalBytes, err
	}
	return len(images), totalBytes, nil
}

type transferCountingWriter struct {
	writer io.Writer
	report func(int64)
}

func (w *transferCountingWriter) Write(p []byte) (int, error) {
	n, err := w.writer.Write(p)
	if n > 0 && w.report != nil {
		w.report(int64(n))
	}
	return n, err
}

func saveMyreadingImageBytes(ctx context.Context, payload []byte, contentType, out, recordPath string, page int, oldName string, source [32]byte) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(payload) == 0 {
		return 0, fmt.Errorf("empty browser resource")
	}
	if len(payload) > maxMyreadingImageBytes {
		return 0, fmt.Errorf("image response too large: %d bytes", len(payload))
	}
	f, err := os.CreateTemp(out, ".download-page-*")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_, err = f.Write(payload)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	ext, err := detectedDownloadedImageExtension(tmp, contentType)
	if err != nil {
		return 0, err
	}
	name := fmt.Sprintf("%04d%s", page, ext)
	if err := publishMyreadingPage(ctx, tmp, out, recordPath, name, oldName, source); err != nil {
		return 0, err
	}
	return int64(len(payload)), nil
}

// Publish only a complete staged image. oldName comes from a validated page
// record, never from enumerating or guessing at user files.
func publishMyreadingPage(ctx context.Context, staged, out, recordPath, name, oldName string, source [32]byte) error {
	return replaceMyreadingPage(ctx, staged, out, recordPath, name, oldName, source, os.Rename)
}

func replaceMyreadingPage(ctx context.Context, staged, out, recordPath, name, oldName string, source [32]byte, rename func(string, string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	final := filepath.Join(out, name)
	if oldName == "" {
		candidate, err := findUnrecordedMyreadingPage(out, name)
		if err != nil {
			return err
		}
		if candidate != "" {
			return adoptMatchingMyreadingPage(ctx, staged, filepath.Join(out, candidate), recordPath, candidate, source, rename)
		}
	} else if oldName != name {
		if current, err := os.Lstat(final); err == nil {
			oldPath := filepath.Join(out, oldName)
			prior, priorErr := os.Lstat(oldPath)
			if priorErr != nil || !strings.EqualFold(oldName, name) || !os.SameFile(current, prior) {
				return fmt.Errorf("refusing to replace an unmanaged image: %s", name)
			}
			// Windows may resolve the two spellings to the same file. Keep the
			// registered spelling so interruption recovery compares one name.
			name, final = oldName, oldPath
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}

	// Prepare the new record before moving either existing file.
	tmp, err := os.MkdirTemp(filepath.Dir(recordPath), ".page-commit-*")
	if err != nil {
		return err
	}
	newRecord := filepath.Join(tmp, "new.json")
	priorRecord := filepath.Join(tmp, "previous.json")
	priorImage := filepath.Join(tmp, "previous-image")
	keep := false
	defer func() {
		if !keep {
			if err := cleanMyreadingPageCommit(tmp); err != nil {
				log.Printf("could not clean page staging %s: %v", tmp, err)
			}
		}
	}()
	if err := saveMyreadingPageIntent(tmp, staged, out, recordPath, name, oldName, source); err != nil {
		return err
	}

	moveAside := func(path, backup string) (bool, error) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("previous page or record is not a regular file: %s", path)
		}
		err = rename(path, backup)
		return err == nil, err
	}
	var movedRecord, movedImage, movedNew bool
	oldPath := filepath.Join(out, oldName)
	rollback := func(cause error) error {
		var rollbackErr error
		if movedNew {
			rollbackErr = rename(final, staged)
		}
		if rollbackErr == nil && movedImage {
			rollbackErr = rename(priorImage, oldPath)
		}
		// Never republish old provenance if restoring the old image failed.
		if rollbackErr == nil && movedRecord {
			rollbackErr = rename(priorRecord, recordPath)
		}
		if rollbackErr != nil {
			keep = true
			return errors.Join(cause, fmt.Errorf("page restore failed; backup retained at %s: %w", tmp, rollbackErr))
		}
		return cause
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	movedRecord, err = moveAside(recordPath, priorRecord)
	if err != nil {
		return err
	}
	if oldName != "" {
		movedImage, err = moveAside(oldPath, priorImage)
		if err != nil {
			return rollback(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return rollback(err)
	}

	// After this point finish or roll back the pair; don't publish a lone record.
	if err = rename(staged, final); err != nil {
		return rollback(err)
	}
	movedNew = true
	if err = rename(newRecord, recordPath); err != nil {
		return rollback(err)
	}
	return nil
}

func validateDownloadedImage(path, contentType string) error {
	_, err := detectedDownloadedImageExtension(path, contentType)
	return err
}

func detectedDownloadedImageExtension(path, contentType string) (string, error) {
	if mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(contentType)); err == nil {
		if strings.HasPrefix(mediaType, "text/") || strings.Contains(mediaType, "html") || strings.Contains(mediaType, "json") {
			return "", fmt.Errorf("unexpected content type %s", mediaType)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.Size() > maxMyreadingImageBytes {
		return "", errors.New("image exceeds size limit")
	}
	var header [21]byte
	if _, err := f.ReadAt(header[:], 0); err == nil && isAnimatedWebPHeader(header[:]) {
		data, err := io.ReadAll(io.LimitReader(f, maxMyreadingImageBytes+1))
		if err != nil {
			return "", err
		}
		if len(data) > maxMyreadingImageBytes {
			return "", errors.New("image exceeds size limit")
		}
		return ".webp", validateMyreadingWebPAnimation(data)
	}
	config, format, err := image.DecodeConfig(f)
	if err != nil {
		return "", fmt.Errorf("decode image: %w", err)
	}
	if strings.TrimSpace(format) == "" || config.Width < 1 || config.Height < 1 {
		return "", fmt.Errorf("invalid image dimensions %dx%d", config.Width, config.Height)
	}
	if config.Width > maxComicImagePixels/config.Height {
		return "", errors.New("image exceeds pixel limit")
	}
	ext := imageconvert.CanonicalImageExtension("." + format)
	if ext == "" {
		return "", fmt.Errorf("unsupported decoded image format %q", format)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if format == "gif" {
		return ext, validateMyreadingGIF(f)
	}
	if format == "png" {
		if err := validateMyreadingPNGAnimation(f, info.Size(), config.Width, config.Height); err != nil {
			return "", err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
	}
	_, _, err = image.Decode(f)
	return ext, err
}

func minFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

var errBrowserClosed = errors.New("browser closed")
