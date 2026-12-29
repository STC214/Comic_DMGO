package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"comic_downloader/imageconvert"
)

const myreadingDOMSnapshotJS = `() => {
  const webURL = (value) => {
    const raw = (value || '').trim();
    if (!raw || raw.startsWith('#')) return '';
    try {
      const url = new URL(raw, document.baseURI);
      return url.protocol === 'https:' || url.protocol === 'http:' ? url.href : '';
    } catch (_) {
      return '';
    }
  };
  const srcsetURL = (value) => {
    const input = value || '';
    const space = /[\t\n\f\r ]/;
    let pos = 0, selected = '';
    while (pos < input.length) {
      while (pos < input.length && (space.test(input[pos]) || input[pos] === ',')) pos++;
      const start = pos;
      // srcset commas inside a URL are not separators. Only trailing
      // commas or those after descriptors separate candidates.
      while (pos < input.length && !space.test(input[pos])) pos++;
      const token = input.slice(start, pos);
      if (!token) break;
      const raw = token.replace(/,+$/, '');
      if (raw === token) {
        let parens = false;
        while (pos < input.length) {
          const ch = input[pos++];
          if (ch === ',' && !parens) break;
          if (ch === '(') parens = true;
          if (ch === ')') parens = false;
        }
      }
      const url = webURL(raw);
      if (url) selected = url;
    }
    return selected;
  };
  const pick = (el) => {
    for (const candidate of [
      el.getAttribute('data-src'), el.getAttribute('data-lazy-src'), el.getAttribute('data-original'),
      srcsetURL(el.getAttribute('data-srcset')), srcsetURL(el.getAttribute('data-lazy-srcset')),
      el.currentSrc, srcsetURL(el.getAttribute('srcset')), el.getAttribute('src')
    ]) {
      const url = webURL(candidate);
      if (url) return url;
    }
    return '';
  };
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
  const images = root ? [...root.querySelectorAll('img')].map(pick).filter(Boolean) : [];
  const nextURLs = new Set();
  for (const link of document.querySelectorAll('a[rel="next"], a.next, .post-page-numbers.next, .pagination a.next')) {
    if (link.getAttribute('aria-disabled') === 'true') continue;
    const next = webURL(link.getAttribute('href'));
    if (next) nextURLs.add(next);
  }
  const text = (document.body && document.body.innerText || '').toLowerCase();
  const pageTitle = (document.title || '').trim();
  const explicitChallenge = !!document.querySelector(
    'iframe[src*="/cdn-cgi/challenge-platform/"], input[name="cf-turnstile-response"], .cf-turnstile, #challenge-running, #challenge-stage, form#challenge-form, script[src*="/cdn-cgi/challenge-platform/"]'
  ) || /^just a moment(?:\.{3})?$/i.test(pageTitle) ||
    /attention required.*cloudflare/i.test(pageTitle);
  // Ordinary reader copy and iframe names can use these words too.
  const weakChallenge = images.length === 0 && (
    !!document.querySelector('iframe[src*="challenge"]') ||
    text.includes('verification required') || text.includes('verify you are human') ||
    text.includes('checking your browser') || text.includes('performing security verification') ||
    text.includes('enable javascript and cookies to continue'));
  return {
    url: location.href,
    title: (document.querySelector('h1.entry-title, article h1, main h1, h1') || {}).textContent || document.title || '',
    images,
    nextURLs: Array.from(nextURLs),
    verification: explicitChallenge || weakChallenge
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
	NextURLs     []string `json:"nextURLs"`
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
	maxMyreadingConfigBytes  = 1 << 20
)

func readMyreadingConfigFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("configuration is not a regular file")
	}
	checkSize := errors.New("configuration exceeds 1 MiB")
	if info.Size() > maxMyreadingConfigBytes {
		return nil, checkSize
	}
	// Also cap a file that grows between Stat and Read.
	data, err := io.ReadAll(io.LimitReader(f, maxMyreadingConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMyreadingConfigBytes {
		return nil, checkSize
	}
	return data, nil
}

func loadMyreadingConfig() myreadingConfig {
	return loadMyreadingConfigForBrowser(selectedBrowserSettings())
}

func loadMyreadingConfigForBrowser(settings browserSettings) myreadingConfig {
	cfg := myreadingConfig{Engine: "rod", MaxPages: 100, Retries: 3, RequestDelay: 250, PageTimeout: 90}
	path := resourcePath("config.json")
	if data, err := readMyreadingConfigFile(path); err == nil {
		parsed := &myreadingConfig{}
		*parsed = cfg
		data, configErr := normalizeLocalJSONEncoding(data)
		if configErr == nil {
			_, configErr = persistedStateFields(data)
		}
		if configErr != nil || json.Unmarshal(data, &parsed) != nil || parsed == nil {
			// Avoid logging the configuration's values, which can include
			// credentials in the proxy address.
			log.Printf("invalid MyReading config %q; ignoring entire file and using defaults", path)
		} else {
			cfg = *parsed
		}
	} else if !os.IsNotExist(err) {
		log.Printf("could not read MyReading config %q: %v; using defaults", path, err)
	}
	if v := settings.Engine; v == "rod" || v == "playwright" {
		cfg.Engine = v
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
	// A settings update must not mix the old engine with a newly selected path.
	settings := selectedBrowserSettings()
	cfg := loadMyreadingConfigForBrowser(settings)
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
	browserPath := chromiumPathForSettings(settings)
	if strings.TrimSpace(browserPath) == "" {
		m.setState(id, TaskError, .03, "chromium executable not configured")
		return
	}
	profilePlan := newAdaptiveBrowserProfile(adapter.name, cfg.Engine, browserPath, cfg.Proxy, inspectChromiumProfileIdentity(browserPath))
	profile, profileErr := profilePlan.prepare(id, adapter.name, cfg.Engine)
	if profileErr != nil {
		m.setState(id, TaskError, .03, "profile: "+profileErr.Error())
		return
	}
	var verifiedAt time.Time
	profilePublished := false
	publishProfile := func(completed bool) {
		if profilePublished || (!completed && verifiedAt.IsZero()) {
			return
		}
		profilePublished = true
		if releaseErr := quiesceBrowserProfile(profile); releaseErr != nil {
			log.Printf("myreading profile release warning id=%d err=%v", id, releaseErr)
		} else if updateErr := profilePlan.publish(profile, verifiedAt, completed); updateErr != nil {
			log.Printf("myreading profile baseline warning id=%d verified=%t err=%v", id, !verifiedAt.IsZero(), updateErr)
		}
	}
	defer func() {
		control.Close()
		publishProfile(false)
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
		confirmedThisPage := false
		if snap.Verification {
			verifiedAt = time.Time{} // A later challenge invalidates an earlier claim.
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
			confirmedThisPage = true
		}
		// Verification can redirect temporarily. Check the final reader URL
		// after it has finished, before accepting any title or images.
		if !sameComicPage(task.URL, snap.URL) || !sameComicPage(current, snap.URL) {
			m.setState(id, TaskError, .15, fmt.Sprintf("reader page %d left the requested comic; download incomplete", pageNo))
			return
		}
		if confirmedThisPage {
			verifiedAt = time.Now()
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
		next := ""
		repeatedNext := false
		// The first "next" link can point to a different installment or a
		// page already visited. Keep looking for a genuine forward link.
		for _, raw := range snap.NextURLs {
			candidate := strings.TrimSpace(raw)
			if candidate == "" || strings.HasPrefix(candidate, "#") {
				continue
			}
			candidateKey := canonicalTaskURL(candidate)
			if strings.Contains(candidate, "#") && candidateKey == resolvedKey {
				continue
			}
			// After an HTTP-to-HTTPS upgrade, keep later pages on HTTPS
			// even though the originally submitted URL used HTTP.
			if !sameComicPage(task.URL, candidate) || !sameComicPage(snap.URL, candidate) {
				log.Printf("myreading ignored out-of-scope next page id=%d current=%s next=%s", id, current, candidate)
				continue
			}
			if seenPages[candidateKey] {
				repeatedNext = true
				continue
			}
			next = candidate
			break
		}
		if next == "" && repeatedNext {
			m.setState(id, TaskError, .15, "reader pagination repeated a page; download incomplete")
			return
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
					if text := speed.Tick(now); text != "" {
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
		if text := speed.Update(time.Now(), transferred); text != "" {
			m.setTaskSpeed(id, text)
		}
	})
	close(speedStop)
	<-speedStopped
	averageSpeed := speed.Average(time.Now())
	if err != nil {
		m.setStateWithFinalSpeed(id, TaskError, downloadProgress(downloaded), err.Error(), averageSpeed)
		return
	}
	control.ReleaseBrowser()
	publishProfile(true)
	result := map[string]any{"ok": true, "worker": "go-" + cfg.Engine, "title": title, "display_title": title,
		"output_dir": out, "expected_pages": len(images), "downloaded_pages": downloaded, "bytes": totalBytes}
	adapter.handleResult(m, id, task, result, out, averageSpeed)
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
	// A callback can deliver its cumulative count after a newer callback,
	// even before either count was used for a rate sample.
	if totalBytes < s.bytes {
		return ""
	}
	s.bytes = totalBytes
	return s.sampleLocked(now)
}

func (s *downloadSpeedTracker) Tick(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sampleLocked(now)
}

func (s *downloadSpeedTracker) sampleLocked(now time.Time) string {
	elapsed := now.Sub(s.lastAt).Seconds()
	delta := s.bytes - s.lastBytes
	if elapsed < 0.25 {
		return ""
	}
	s.lastAt, s.lastBytes = now, s.bytes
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
	if err != nil || !myreadingReaderEndpointMatches(base, next) {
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

func myreadingReaderEndpointMatches(base, next *url.URL) bool {
	if (next.Scheme != "http" && next.Scheme != "https") || !strings.EqualFold(base.Hostname(), next.Hostname()) {
		return false
	}
	if base.Scheme != next.Scheme {
		// Permit ordinary upgrades, not a downgrade or a move to another
		// service sharing the hostname.
		return base.Scheme == "http" && next.Scheme == "https" &&
			(base.Port() == "" || base.Port() == "80") && (next.Port() == "" || next.Port() == "443")
	}
	port := func(u *url.URL) string {
		if explicit := u.Port(); explicit != "" {
			return explicit
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return port(base) == port(next)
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
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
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

func (r *myreadingPageRecord) UnmarshalJSON(raw []byte) error {
	// The default fixed-array decoder silently pads short arrays, drops
	// extra entries, and decodes null elements as zero. A source digest
	// must have exactly the bytes that were recorded.
	type wireRecord myreadingPageRecord
	var decoded myreadingPageRecord
	wire := struct {
		*wireRecord
		Source []*uint8
	}{wireRecord: (*wireRecord)(&decoded)}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if len(wire.Source) != len(decoded.Source) {
		return errors.New("invalid page record source length")
	}
	for i, b := range wire.Source {
		if b == nil {
			return errors.New("null byte in page record source")
		}
		decoded.Source[i] = *b
	}
	*r = decoded
	return nil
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

const maxMyreadingRetryWait = time.Minute

func myreadingRetryWait(value string, now time.Time, attempt int) (delay time.Duration, retry bool) {
	value = strings.TrimSpace(value)
	if value != "" && strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(maxMyreadingRetryWait/time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		delay := at.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return delay, delay <= maxMyreadingRetryWait
	}
	return time.Duration(attempt) * 300 * time.Millisecond, true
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

type myreadingHTTPImageTrace struct {
	start   time.Time
	mu      sync.Mutex
	events  []string
	omitted int
}

func (t *myreadingHTTPImageTrace) add(phase, detail string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.events) >= 24 {
		t.omitted++
		return
	}
	t.events = append(t.events, fmt.Sprintf("+%dms %s%s", time.Since(t.start).Milliseconds(), phase, detail))
}

func (t *myreadingHTTPImageTrace) context(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn:  func(string) { t.add("get-conn", "") },
		DNSStart: func(httptrace.DNSStartInfo) { t.add("dns-start", "") },
		DNSDone: func(i httptrace.DNSDoneInfo) {
			t.add("dns-done", fmt.Sprintf(" addresses=%d coalesced=%t errorType=%T", len(i.Addrs), i.Coalesced, i.Err))
		},
		ConnectStart: func(network, _ string) { t.add("connect-start", " network="+network) },
		ConnectDone: func(network, _ string, err error) {
			t.add("connect-done", fmt.Sprintf(" network=%s errorType=%T", network, err))
		},
		TLSHandshakeStart: func() { t.add("tls-start", "") },
		TLSHandshakeDone: func(s tls.ConnectionState, err error) {
			t.add("tls-done", fmt.Sprintf(" version=%x alpn=%q errorType=%T", s.Version, s.NegotiatedProtocol, err))
		},
		GotConn: func(i httptrace.GotConnInfo) {
			t.add("got-conn", fmt.Sprintf(" reused=%t idle=%t", i.Reused, i.WasIdle))
		},
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			t.add("write-request", fmt.Sprintf(" errorType=%T", i.Err))
		},
		GotFirstResponseByte: func() { t.add("first-response-byte", "") },
	})
}

func (t *myreadingHTTPImageTrace) diagnostic(index, total, attempt, retries int, stage string, hasBrowserFailure, explicitProxy bool, resp *http.Response, bodyBytes int64, err error) {
	var netErr net.Error
	timeout := errors.As(err, &netErr) && netErr.Timeout()
	var opErr *net.OpError
	op := ""
	if errors.As(err, &opErr) {
		op = opErr.Op
	}
	status, contentLength, contentRange, protocol := 0, int64(-1), false, ""
	if resp != nil {
		status, contentLength, protocol = resp.StatusCode, resp.ContentLength, resp.Proto
		contentRange = len(resp.Header.Values("Content-Range")) > 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	log.Printf("myreading HTTP image diagnostic image=%d/%d attempt=%d/%d stage=%s browserFallback=%t explicitProxy=%t elapsedMs=%d status=%d protocol=%q contentLength=%d contentRange=%t bodyBytes=%d timeout=%t canceled=%t unexpectedEOF=%t networkOp=%q errorType=%T omitted=%d timeline=%q",
		index, total, attempt, retries, stage, hasBrowserFailure, explicitProxy, time.Since(t.start).Milliseconds(), status,
		protocol, contentLength, contentRange, bodyBytes, timeout, errors.Is(err, context.Canceled), errors.Is(err, io.ErrUnexpectedEOF),
		op, err, t.omitted, t.events)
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
		// Chromium serializes host-only cookies without a leading dot.
		// In Go's jar any explicit Domain is shared with subdomains.
		cookieDomain := ""
		if strings.HasPrefix(c.Domain, ".") {
			cookieDomain = c.Domain
		}
		byHost[u.String()] = append(byHost[u.String()], &http.Cookie{Name: c.Name, Value: c.Value, Path: c.Path, Domain: cookieDomain, Secure: c.Secure})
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
			trace := myreadingHTTPImageTrace{start: time.Now()}
			diagnose := func(stage string, resp *http.Response, size int64, err error) {
				trace.diagnostic(i+1, len(images), attempt, retries, stage, browserFailure != nil, strings.TrimSpace(proxy) != "", resp, size, err)
			}
			req, err := http.NewRequestWithContext(trace.context(ctx), http.MethodGet, raw, nil)
			if err != nil {
				diagnose("build-request", nil, 0, err)
				return i, totalBytes, err
			}
			if referrer != "" {
				req.Header.Set("Referer", referrer)
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/145 Safari/537.36")
			resp, err := client.Do(req)
			if err != nil {
				diagnose("await-response", resp, 0, err)
				last = err
				if attempt == retries {
					break // There is no subsequent request to delay.
				}
				select {
				case <-ctx.Done():
					return i, totalBytes, ctx.Err()
				case <-time.After(time.Duration(attempt) * 300 * time.Millisecond):
				}
				continue
			}
			if responseErr := validateMyreadingImageResponse(resp.StatusCode, len(resp.Header.Values("Content-Range")) > 0); responseErr != nil {
				diagnose("response-check", resp, 0, responseErr)
				last = responseErr
				resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					break
				}
				if attempt < retries && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
					delay, retry := myreadingRetryWait(resp.Header.Get("Retry-After"), time.Now(), attempt)
					if !retry {
						last = fmt.Errorf("%w; server asks to retry later", responseErr)
						break
					}
					select {
					case <-ctx.Done():
						return i, totalBytes, ctx.Err()
					case <-time.After(delay):
					}
				}
				continue
			}
			if resp.ContentLength > maxMyreadingImageBytes {
				resp.Body.Close()
				last = fmt.Errorf("image %d exceeds download limit", i+1)
				diagnose("size-limit", resp, 0, last)
				break
			}
			f, ferr := os.CreateTemp(out, ".download-page-*")
			if ferr != nil {
				resp.Body.Close()
				diagnose("create-temp", resp, 0, ferr)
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
				diagnose("read-or-write-body", resp, n, cerr)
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
				diagnose("validate-image", resp, n, validationErr)
				continue
			}
			name := fmt.Sprintf("%04d%s", i+1, ext)
			if err = publishMyreadingPage(ctx, tmp, out, recordPath, name, record.Name, source); err != nil {
				os.Remove(tmp)
				diagnose("publish-image", resp, n, err)
				return i, totalBytes, err
			}
			_ = os.Remove(tmp) // Matching unmanaged images only publish a record.
			totalBytes += n
			if browserFailure != nil {
				diagnose("complete", resp, n, nil)
			}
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
	if oldName != "" {
		if _, err := os.Lstat(filepath.Join(out, oldName)); errors.Is(err, os.ErrNotExist) {
			// A record pointing to a missing file does not establish ownership
			// of any other file for this page. Compare before adopting it.
			oldName = ""
		} else if err != nil {
			return err
		}
	}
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
