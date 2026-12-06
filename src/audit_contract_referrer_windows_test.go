package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestReaderHTTPFallbackPreservesBrowserCookieScope(t *testing.T) {
	const origin = "reader.example"
	fixtures := []struct {
		url, want string
	}{
		{"https://reader.example/pages/01.png", "host_only=fixture; secure=fixture; shared=fixture"},
		{"https://img.reader.example/pages/02.png", "shared=fixture"},
		{"http://reader.example/pages/03.png", "host_only=fixture; shared=fixture"},
		{"https://reader.example/other/04.png", ""},
	}
	want := make(map[string]string, len(fixtures))
	var images []string
	for _, fixture := range fixtures {
		images = append(images, fixture.url)
		want[fixture.url] = fixture.want
	}
	png := testPNGBytes(t)
	oldTransport := http.DefaultTransport
	http.DefaultTransport = auditImageRoundTripper(func(req *http.Request) (*http.Response, error) {
		fields := strings.Split(req.Header.Get("Cookie"), "; ")
		sort.Strings(fields)
		if got, expected := strings.Join(fields, "; "), want[req.URL.String()]; got != expected {
			t.Errorf("cookie scope at %s: got %q, want %q", req.URL, got, expected)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(png)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = oldTransport })

	cookies := []browserCookie{
		{Name: "host_only", Value: "fixture", Domain: origin, Path: "/pages"},
		{Name: "shared", Value: "fixture", Domain: "." + origin, Path: "/pages"},
		{Name: "secure", Value: "fixture", Domain: origin, Path: "/pages", Secure: true},
	}
	n, _, err := downloadMyreadingImages(context.Background(), &flowFixBrowser{}, images, "https://"+origin+"/work/", t.TempDir(), cookies, 1, func(int, int, int64, int64) {}, nil)
	if err != nil || n != len(images) {
		t.Fatalf("fixture downloads=%d: %v", n, err)
	}
}

func TestReaderHTTPFallbackUsesOwningPage(t *testing.T) {
	const work = "https://myreadingmanga.info/referrer-fixture/"
	const secondPage = work + "page/2/"
	png := testPNGBytes(t)
	received := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- r.URL.Path + " " + r.Referer()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer server.Close()
	visits := 0
	root := flowFixSetup(t, `{"maxPages":3,"requestDelayMs":0,"retries":1}`, func() myreadingBrowser {
		return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
			visits++
			if visits == 1 {
				return myreadingSnapshot{URL: work, NextURLs: []string{work + "2/"}, Images: []string{server.URL + "/first.png"}}, nil
			}
			return myreadingSnapshot{URL: secondPage + "#reader", Images: []string{server.URL + "/second.png"}}, nil
		}}
	})
	m := NewManager()
	task := m.AddTask(work, "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "referrer-fixture", daemonPrefix: "referrer-fixture"})
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskDone || len(received) != 2 {
		t.Fatalf("task=%s (%s), requests=%d", got.State, got.Detail, len(received))
	}
	if a, b := <-received, <-received; a != "/first.png "+work || b != "/second.png "+secondPage {
		t.Fatalf("wrong request sources: %q and %q", a, b)
	}
	record, ok := loadMyreadingPageRecord(filepath.Join(got.OutputDir, ".comic-pages", "0002.json"), 1)
	if !ok || record.Source != sha256.Sum256([]byte(work+"\x00"+server.URL+"/second.png")) {
		t.Fatalf("resume identity changed: %+v", record)
	}
}
