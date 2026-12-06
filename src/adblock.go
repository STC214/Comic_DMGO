package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const adblockURL = "https://raw.githubusercontent.com/TG-Twilight/AWAvenue-Ads-Rule/main/AWAvenue-Ads-Rule.txt"
const adblockMaxBytes = 2 << 20

type adblockRules struct {
	block, allow map[string]struct{}
	ignored      int
	date         string
}

func parseAdblockRules(data []byte) (*adblockRules, error) {
	// Do not replace the last good cache with a readable prefix of a file
	// whose remaining bytes were corrupted or decoded with the wrong encoding.
	if !utf8.Valid(data) {
		return nil, errors.New("rule file must use valid UTF-8")
	}
	r := &adblockRules{block: make(map[string]struct{}), allow: make(map[string]struct{})}
	scan := bufio.NewScanner(bytes.NewReader(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})))
	scan.Buffer(make([]byte, 4096), adblockMaxBytes+1)
	for scan.Scan() {
		line := strings.TrimSpace(scan.Text())
		if date, ok := strings.CutPrefix(line, "!Update time:"); ok {
			r.date = strings.TrimSpace(date)
		}
		if line == "" || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "[") {
			continue
		}
		rule, exception := strings.CutPrefix(line, "@@")
		rule, start := strings.CutPrefix(rule, "||")
		host, end := strings.CutSuffix(rule, "^")
		host = strings.ToLower(host)
		if !start || !end || !validAdblockHost(host) {
			r.ignored++
			continue
		}
		if exception {
			r.allow[host] = struct{}{}
		} else {
			r.block[host] = struct{}{}
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if len(r.block) == 0 {
		return nil, errors.New("no supported blocking rules")
	}
	return r, nil
}

func validAdblockHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func (r *adblockRules) blocks(rawURL, resource string) bool {
	return r.blocksForPage(rawURL, resource, "")
}

// Keep same-host resources working even if the reader's hostname is
// accidentally added to an upstream block list.
func (r *adblockRules) blocksForPage(rawURL, resource string, pageHosts ...string) bool {
	if r == nil || strings.EqualFold(resource, "document") {
		return false
	}
	host := adblockHost(rawURL)
	if host == "" {
		return false
	}
	for _, pageHost := range pageHosts {
		if host == pageHost {
			return false
		}
	}
	blocked := false
	for host != "" {
		if _, ok := r.allow[host]; ok {
			return false
		}
		if _, ok := r.block[host]; ok {
			blocked = true
		}
		_, next, ok := strings.Cut(host, ".")
		if !ok {
			break
		}
		host = next
	}
	return blocked
}

func adblockHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

type adblockPageHost struct{ host atomic.Pointer[string] }

func (p *adblockPageHost) set(rawURL string) {
	host := adblockHost(rawURL)
	p.host.Store(&host)
}

func (p *adblockPageHost) get() string {
	if host := p.host.Load(); host != nil {
		return *host
	}
	return ""
}

type adblockCacheEntry struct {
	rules   *adblockRules
	updated time.Time
}

type adblockStore struct {
	path   string
	init   sync.Once
	update sync.Mutex
	entry  atomic.Pointer[adblockCacheEntry]
}

var defaultAdblockStore = sync.OnceValue(func() *adblockStore {
	return &adblockStore{path: filepath.Join(runtimeRootDir(), "adblock", "AWAvenue-Ads-Rule.txt")}
})

var adblockClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || req.URL.Scheme != "https" || req.URL.Host != "raw.githubusercontent.com" {
			return errors.New("redirect outside the rule source")
		}
		return nil
	},
}

func (s *adblockStore) current() *adblockCacheEntry {
	s.init.Do(func() {
		f, err := os.Open(s.path)
		if err != nil {
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		rules, _, err := readAdblockRules(f)
		if err == nil {
			s.entry.Store(&adblockCacheEntry{rules, info.ModTime()})
		}
	})
	return s.entry.Load()
}

func readAdblockRules(src io.Reader) (*adblockRules, []byte, error) {
	data, err := io.ReadAll(io.LimitReader(src, adblockMaxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > adblockMaxBytes {
		return nil, nil, errors.New("rule file too large")
	}
	rules, err := parseAdblockRules(data)
	return rules, data, err
}

func (s *adblockStore) refresh(ctx context.Context, client *http.Client, source string) error {
	if !s.update.TryLock() {
		return errors.New("rule update already running")
	}
	defer s.update.Unlock()
	s.current()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rule source HTTP %d", resp.StatusCode)
	}
	// A syntactically valid prefix is not a complete ruleset. Preserve the
	// last good cache if an intermediary sends a ranged body with status 200.
	if len(resp.Header.Values("Content-Range")) != 0 {
		return errors.New("rule source returned a partial response")
	}
	rules, raw, err := readAdblockRules(resp.Body)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".adblock-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	now := time.Now()
	// Publish both snapshots once the rename commits. Before that point a
	// canceled refresh must leave the previous rules in use.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.entry.Store(&adblockCacheEntry{rules, now})
	return nil
}

func loadAdblockStatus() AdblockStatus {
	store := defaultAdblockStore()
	status := AdblockStatus{Source: "AWAvenue-Ads-Rule", URL: adblockURL, CacheFile: store.path}
	if entry := store.current(); entry != nil {
		status.CacheExists, status.Ready = true, true
		status.PatternCount = len(entry.rules.block)
		status.IgnoredCount = entry.rules.ignored
		status.Date = entry.rules.date
		status.UpdatedAt = entry.updated.Format(time.RFC3339)
		status.CacheMTime = status.UpdatedAt
	}
	return status
}

func updateAdblockRulesNow() error {
	return defaultAdblockStore().refresh(context.Background(), adblockClient, adblockURL)
}

func currentAdblockRules() *adblockRules {
	if os.Getenv("COMIC_ADBLOCK_DISABLED") == "1" {
		return nil
	}
	if entry := defaultAdblockStore().current(); entry != nil {
		return entry.rules
	}
	return nil
}
