package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAdblockDomainRules(t *testing.T) {
	rules, err := parseAdblockRules([]byte("!Update time: example\n||Ads.Example.test^\n||ads.example.test^\n@@||keep.ads.example.test^\n||ads.other.test^$script\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rules.block) != 1 || rules.ignored != 1 || rules.date != "example" {
		t.Fatalf("rules=%+v", rules)
	}
	for _, tc := range []struct {
		url, kind string
		block     bool
	}{
		{"https://ads.example.test/a", "image", true},
		{"https://sub.ADS.example.test.:123/a", "Script", true},
		{"https://ads.example.test/a", "Document", false},
		{"https://keep.ads.example.test/a", "image", false},
		{"https://notads.example.test/ads.example.test", "image", false},
		{"https://ads.example.test.evil.test/a", "image", false},
		{"https://ads.other.test/a", "script", false},
		{"ftp://ads.example.test/a", "image", false},
	} {
		if got := rules.blocks(tc.url, tc.kind); got != tc.block {
			t.Errorf("%s %s = %t; want %t", tc.kind, tc.url, got, tc.block)
		}
	}
}

func TestAdblockUpdateKeepsLastGoodCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "adblock", "rules.txt")
	store := &adblockStore{path: path}
	if store.current() != nil {
		t.Fatal("missing cache reported ready")
	}
	bad := filepath.Join(t.TempDir(), "rules.txt")
	if err := os.WriteFile(bad, []byte("! empty rule list"), 0600); err != nil {
		t.Fatal(err)
	}
	if (&adblockStore{path: bad}).current() != nil {
		t.Fatal("invalid cache reported ready")
	}
	valid := "||ads.example.test^\n"
	var state atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch state.Load() {
		case 1:
			fmt.Fprint(w, "! no rules")
		case 2:
			http.Error(w, "fixture failure", http.StatusBadGateway)
		case 3:
			fmt.Fprint(w, strings.Repeat("x", adblockMaxBytes+1))
		case 4:
			fmt.Fprint(w, "||new.example.test^\n")
		default:
			fmt.Fprint(w, valid)
		}
	}))
	defer server.Close()
	if err := store.refresh(context.Background(), server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	first := store.current()
	for _, code := range []int32{1, 2, 3} {
		state.Store(code)
		if err := store.refresh(context.Background(), server.Client(), server.URL); err == nil {
			t.Fatalf("bad update %d succeeded", code)
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != valid || store.current() != first {
			t.Fatalf("bad update %d changed cache", code)
		}
	}
	state.Store(4)
	if err := store.refresh(context.Background(), server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	reopened := (&adblockStore{path: path}).current()
	if reopened == nil || !reopened.rules.blocks("https://new.example.test", "image") ||
		!first.rules.blocks("https://ads.example.test", "image") {
		t.Fatal("replacement or immutable snapshot failed")
	}
}

func TestAdblockRejectsMalformedUTF8WithoutReplacingCache(t *testing.T) {
	const oldRules = "||old-rules.test^\n"
	const newRules = "\xef\xbb\xbf! 注释\n||new-rules.test^\n"
	path := filepath.Join(t.TempDir(), "rules.txt")
	if err := os.WriteFile(path, []byte(oldRules), 0600); err != nil {
		t.Fatal(err)
	}
	store := &adblockStore{path: path}
	baseline := store.current()
	if baseline == nil {
		t.Fatal("valid fixture cache was not loaded")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/invalid" {
			// A valid rule still parses if the corrupted trailing data is ignored.
			_, _ = w.Write([]byte("||bad-replacement.test^\n! bad bytes: \xff\xfe\n"))
			return
		}
		_, _ = w.Write([]byte(newRules))
	}))
	defer server.Close()
	err := store.refresh(context.Background(), server.Client(), server.URL+"/invalid")
	if err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("malformed update accepted or misdiagnosed: %v", err)
	}
	onDisk, readErr := os.ReadFile(path)
	if readErr != nil || string(onDisk) != oldRules || store.current() != baseline {
		t.Errorf("malformed update replaced last good cache: disk=%q err=%v", onDisk, readErr)
	}
	if err := store.refresh(context.Background(), server.Client(), server.URL+"/valid"); err != nil {
		t.Fatalf("valid UTF-8 with BOM and non-ASCII comment rejected: %v", err)
	}
	reopened := (&adblockStore{path: path}).current()
	if reopened == nil || !reopened.rules.blocks("https://new-rules.test/script", "script") {
		t.Fatal("new valid rules did not survive reopening the cache")
	}
}

type adblockEOFBody struct {
	io.Reader
	cancel context.CancelFunc
}

func (b adblockEOFBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.cancel()
	}
	return n, err
}

func (adblockEOFBody) Close() error { return nil }

type adblockTestTransport func(*http.Request) (*http.Response, error)

func (f adblockTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAdblockCancellationAtEOFKeepsLastGoodCache(t *testing.T) {
	const oldRules = "||old-rules.test^\n"
	const newRules = "||new-rules.test^\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "rules.txt")
	if err := os.WriteFile(path, []byte(oldRules), 0600); err != nil {
		t.Fatal(err)
	}
	store := &adblockStore{path: path}
	first := store.current()
	if first == nil {
		t.Fatal("fixture cache not loaded")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: adblockTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: adblockEOFBody{strings.NewReader(newRules), cancel}}, nil
	})}
	updateErr := store.refresh(ctx, client, "https://rules.example.test/list.txt")
	got, readErr := os.ReadFile(path)
	if !errors.Is(updateErr, context.Canceled) || readErr != nil || string(got) != oldRules || store.current() != first {
		t.Fatalf("canceled update: result=%v, disk=%q, read=%v, active cache unchanged=%v",
			updateErr, got, readErr, store.current() == first)
	}
	t.Logf("canceled update: result=%v, disk=%q, active cache unchanged=true", updateErr, got)
}

func TestAdblockOfficialSource(t *testing.T) {
	if os.Getenv("COMIC_ADBLOCK_SOURCE_TEST") != "1" {
		t.Skip("set COMIC_ADBLOCK_SOURCE_TEST=1")
	}
	s := &adblockStore{path: filepath.Join(t.TempDir(), "rules.txt")}
	if err := s.refresh(context.Background(), adblockClient, adblockURL); err != nil {
		t.Fatal(err)
	}
	r := s.current().rules
	t.Logf("official source accepted: blocks=%d exceptions=%d ignored=%d updated=%s", len(r.block), len(r.allow), r.ignored, r.date)
}

func TestAdblockOnlyOneUpdateAtATime(t *testing.T) {
	store := &adblockStore{path: filepath.Join(t.TempDir(), "rules.txt")}
	started, release := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		<-release
		fmt.Fprint(w, "||ads.example.test^\n")
	}))
	defer server.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- store.refresh(ctx, server.Client(), server.URL) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := store.refresh(ctx, server.Client(), server.URL); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("concurrent update did not report busy: %v", err)
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 || store.current() == nil {
		t.Fatal("first update was interrupted or a duplicate HTTP request was sent")
	}
}

func TestAdblockBrowserRequests(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if os.Getenv("COMIC_ADBLOCK_BROWSER_TEST") != "1" || bin == "" {
		t.Skip("set COMIC_ADBLOCK_BROWSER_TEST=1 and MYREADING_BROWSER_BIN")
	}
	png := testPNGBytes(t)
	for _, engine := range []string{"rod", "playwright"} {
		t.Run(engine, func(t *testing.T) {
			var ads, good atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/reader", func(w http.ResponseWriter, r *http.Request) {
				adHost := "http://" + strings.Replace(r.Host, "content.localhost", "ads.localhost", 1)
				fmt.Fprintf(w, `<html><body><main><article><div class="entry-content"><img src="/good.png"></div></article></main><script src="%s/ad.js"></script><img src="%s/ad.png"></body></html>`, adHost, adHost)
			})
			mux.HandleFunc("/ad.js", func(w http.ResponseWriter, r *http.Request) { ads.Add(1); fmt.Fprint(w, "void(0);") })
			mux.HandleFunc("/ad.png", func(w http.ResponseWriter, r *http.Request) {
				ads.Add(1)
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(png)
			})
			mux.HandleFunc("/good.png", func(w http.ResponseWriter, r *http.Request) {
				good.Add(1)
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(png)
			})
			mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://"+strings.Replace(r.Host, "127.0.0.1", "content.localhost", 1)+"/reader", http.StatusFound)
			})
			server := httptest.NewServer(mux)
			defer server.Close()
			contentURL := strings.Replace(server.URL, "127.0.0.1", "content.localhost", 1)
			b, err := newMyreadingBrowser(engine, bin, t.TempDir(), true, "")
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			if rodBrowser, ok := b.(*rodMyreadingBrowser); ok {
				eventCtx := rodBrowser.browser.GetContext()
				if _, hasStartupDeadline := eventCtx.Deadline(); hasStartupDeadline {
					t.Fatal("Rod request event stream inherits a startup deadline")
				}
				t.Cleanup(func() {
					if eventCtx.Err() == nil {
						t.Error("Rod request event stream leaked after Close")
					}
				})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			// Simulate a false positive in the provider's list for the reader host.
			rules, err := parseAdblockRules([]byte("||ads.localhost^\n||content.localhost^"))
			if err != nil {
				t.Fatal(err)
			}
			filter := b.(myreadingAdblockBrowser)
			if err := filter.installAdblock(ctx, rules); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Snapshot(ctx, server.URL+"/redirect"); err != nil {
				t.Fatal(err)
			}
			if ads.Load() != 0 || good.Load() == 0 {
				t.Fatalf("with rules: ad=%d normal=%d", ads.Load(), good.Load())
			}
			data, _, err := b.Resource(ctx, contentURL+"/good.png", nil)
			if err != nil || !bytes.Equal(data, png) {
				t.Fatalf("normal image bytes not preserved: %v", err)
			}
			filter.pauseAdblock(true)
			if _, err := b.Snapshot(ctx, contentURL+"/reader?pass-through"); err != nil {
				t.Fatal(err)
			}
			if ads.Load() != 2 {
				t.Fatalf("bypass: ad requests at server=%d; want 2", ads.Load())
			}
			if filter.adblockMatches() != 2 {
				t.Fatalf("reported %d blocked requests; want 2", filter.adblockMatches())
			}
			t.Logf("ad script and image blocked; listed first-party host survived redirect, with matching image bytes; bypass delivered both ads")
		})
	}
}
