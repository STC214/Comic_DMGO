package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTaskHTTPFallbackUsesConfiguredProxy(t *testing.T) {
	png := testPNGBytes(t)
	var directHits, proxyHits atomic.Int32
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directHits.Add(1)
		_, _ = w.Write(png)
	}))
	defer direct.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if !r.URL.IsAbs() || r.URL.String() != direct.URL+"/fixture.png" {
			t.Errorf("proxy received unexpected target %s", r.URL)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer proxy.Close()
	const work = "https://myreadingmanga.info/proxy-contract/"
	cfg := fmt.Sprintf(`{"maxPages":1,"requestDelayMs":0,"retries":1,"proxy":%q}`, proxy.URL)
	root := flowFixSetup(t, cfg, func() myreadingBrowser {
		return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
			return myreadingSnapshot{URL: work, Images: []string{direct.URL + "/fixture.png"}}, nil
		}}
	})
	m := NewManager()
	task := m.AddTask(work, "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "proxy-fix", daemonPrefix: "proxy-fix"})
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskDone || directHits.Load() != 0 || proxyHits.Load() != 1 {
		t.Fatalf("state=%s detail=%s direct=%d proxy=%d", got.State, got.Detail, directHits.Load(), proxyHits.Load())
	}
}

func TestUnsupportedFallbackProxyDoesNotSendDirectRequest(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer srv.Close()
	n, _, err := downloadMyreadingImagesFromPages(context.Background(), nil, []string{srv.URL}, srv.URL, nil, "socks4://127.0.0.1:1100", t.TempDir(), nil, 1, func(int, int, int64, int64) {}, nil)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "unsupported HTTP fallback proxy") || calls.Load() != 0 {
		t.Fatalf("pages=%d err=%v direct requests=%d", n, err, calls.Load())
	}
}
