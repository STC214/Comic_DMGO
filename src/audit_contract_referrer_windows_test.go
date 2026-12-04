package main

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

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
				return myreadingSnapshot{URL: work, Next: work + "2/", Images: []string{server.URL + "/first.png"}}, nil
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
