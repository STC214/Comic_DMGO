package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestReaderResourceUsesDocumentBaseAndKeepsImageReferrerPolicy(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires a Chromium executable and MYREADING_BROWSER_SMOKE=1")
	}
	png := testPNGBytes(t)
	var requests, withReferrer atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/work/reader":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<!doctype html><head><base href="/assets/"></head><body><main><div class="entry-content"><img data-src="picture.png" referrerpolicy="no-referrer"></div></main></body>`)
		case "/assets/picture.png":
			if r.Referer() != "" {
				withReferrer.Add(1)
			}
			requests.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, engine := range []string{"rod", "playwright"} {
		t.Run(engine, func(t *testing.T) {
			b, err := newMyreadingBrowser(engine, bin, t.TempDir(), true, "")
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			beforeRequests, beforeReferrers := requests.Load(), withReferrer.Load()
			snap, err := b.Snapshot(ctx, srv.URL+"/work/reader")
			if err != nil || !slices.Equal(snap.Images, []string{srv.URL + "/assets/picture.png"}) {
				t.Fatalf("wrong image URLs from snapshot: %v, err=%v", snap.Images, err)
			}
			got, _, err := b.Resource(ctx, snap.Images[0], nil)
			if err != nil || !bytes.Equal(got, png) {
				t.Fatalf("resource was not fetched: bytes=%d err=%v", len(got), err)
			}
			n, referrers := requests.Load()-beforeRequests, withReferrer.Load()-beforeReferrers
			if n == 0 || referrers != 0 {
				t.Fatalf("image element policy not retained: requests=%d requests with Referer=%d", n, referrers)
			}
			t.Logf("requests=%d requests with Referer=%d", n, referrers)
		})
	}
}

func TestAuditPaginationDoesNotFinishBeforeValidNextLink(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires a Chromium executable and MYREADING_BROWSER_SMOKE=1")
	}
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	if err := os.WriteFile("config.json", []byte(`{"maxPages":2,"requestDelayMs":0,"pageTimeoutSeconds":30}`), 0600); err != nil {
		t.Fatal(err)
	}
	png := testPNGBytes(t)
	var second, unrelated atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/installment/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<a rel="next" href="/other-installment/">Other installment</a>
<main><h1>Pagination fixture</h1><div class="entry-content"><img src="/first.png"></div></main>
<a class="next" href="/installment/#footer">Footer</a>
<a class="next" href="/installment/2/">Next reader page</a>`)
		case "/installment/2/":
			second.Add(1)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<main><div class="entry-content"><img src="/second.png"></div></main>
<a class="next" href="/other-installment/">Other installment</a>`)
		case "/first.png", "/second.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		case "/other-installment/":
			unrelated.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldFactory, oldBrowserPath := createMyreadingBrowser, currentChromiumPath()
	defer func() { createMyreadingBrowser = oldFactory; setChromiumPath(oldBrowserPath) }()
	setChromiumPath(bin)
	createMyreadingBrowser = func(engine, _ string, profile string, _ bool, proxy string) (myreadingBrowser, error) {
		return newMyreadingBrowser(engine, bin, profile, true, proxy)
	}
	for _, engine := range []string{"rod", "playwright"} {
		t.Run(engine, func(t *testing.T) {
			t.Setenv("MYREADING_ENGINE", engine)
			before := second.Load()
			manager := NewManager()
			task := manager.AddTask(srv.URL+"/installment/", "", t.TempDir(), true, false)
			manager.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "pagination-audit", daemonPrefix: "pagination-audit"})
			got, _ := manager.taskCopy(task.ID)
			pages, err := filepath.Glob(filepath.Join(got.OutputDir, "*.png"))
			if got.State != TaskDone || err != nil || len(pages) != 2 || second.Load()-before != 1 || unrelated.Load() != 0 {
				t.Fatalf("state=%s files=%d page2=%d outside=%d detail=%q (glob error %v)", got.State, len(pages), second.Load()-before, unrelated.Load(), got.Detail, err)
			}
			t.Logf("state=%s files=%d page2=%d outside=%d", got.State, len(pages), second.Load()-before, unrelated.Load())
		})
	}
}

func TestAuditReaderIgnoresMalformedCandidatesAndDisabledNext(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires a Chromium executable and MYREADING_BROWSER_SMOKE=1")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/assets/fallback.png", "/assets/second.png":
			w.WriteHeader(http.StatusNoContent)
		case "/reader":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><head><base href="/assets/"></head><body>
<main><h1>Fixture</h1><div class="entry-content">
<img data-src="http://[" src="fallback.png">
<img data-src="data:image/png;base64,placeholder" data-original="second.png">
<img data-src="http://[">
</div></main><a rel="next" aria-disabled="true">Next</a></body></html>`)
		case "/reader-blank":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<main><div class="entry-content"><img data-src="/assets/second.png"></div></main><a rel="next" href=" ">Next</a>`)
		case "/reader-srcset":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<main><div class="entry-content">
<img data-srcset="data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw== 2x" src="/assets/fallback.png">
<img data-lazy-srcset="/assets/wide,hero.png 2x">
<img data-srcset="/assets/mixed.png 1x, data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw== 2x">
<img data-srcset="/assets/list-small.png, /assets/list-large.png">
</div></main>`)
		case "/reader-duplicate-next":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<main><div class="entry-content"><img data-src="/assets/second.png"></div></main>
<a rel="next" aria-disabled="true" href="/placeholder">Next</a>
<a rel="next" href="#"></a>
<a class="next" href="/reader-duplicate-next/2/">Next</a>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, engine := range []string{"rod", "playwright"} {
		t.Run(engine, func(t *testing.T) {
			b, err := newMyreadingBrowser(engine, bin, t.TempDir(), true, "")
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, tc := range []struct {
				path string
				want []string
				next string
			}{
				{"/reader", []string{srv.URL + "/assets/fallback.png", srv.URL + "/assets/second.png"}, ""},
				{"/reader-blank", []string{srv.URL + "/assets/second.png"}, ""},
				{"/reader-srcset", []string{srv.URL + "/assets/fallback.png", srv.URL + "/assets/wide,hero.png", srv.URL + "/assets/mixed.png", srv.URL + "/assets/list-large.png"}, ""},
				{"/reader-duplicate-next", []string{srv.URL + "/assets/second.png"}, srv.URL + "/reader-duplicate-next/2/"},
			} {
				got, err := b.Snapshot(ctx, srv.URL+tc.path)
				var wantNext []string
				if tc.next != "" {
					wantNext = []string{tc.next}
				}
				if err != nil || !slices.Equal(got.Images, tc.want) || !slices.Equal(got.NextURLs, wantNext) {
					t.Errorf("%s: images=%v, next=%q, err=%v; want images=%v, next=%q", tc.path, got.Images, got.NextURLs, err, tc.want, wantNext)
				}
			}
		})
	}
}

func TestAuditImageURLRejectsMissingHost(t *testing.T) {
	for _, raw := range []string{"https:local.png", "http:///page.png", "https://:80/page.png"} {
		if got := normalizeImageURL(raw); got != "" {
			t.Errorf("hostless image kept: %q", got)
		}
	}
}

func TestAuditDuplicateConfigFieldsLeaveDefaults(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("MYREADING_ENGINE", "")
	if err := os.WriteFile("config.json", []byte(`{"maxPages":8,"MAXPAGES":1,"requestDelayMs":17}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := loadMyreadingConfig(); got.MaxPages != 100 || got.RequestDelay != 250 {
		t.Fatalf("ambiguous file was applied: maxPages=%d delay=%d", got.MaxPages, got.RequestDelay)
	}
}
