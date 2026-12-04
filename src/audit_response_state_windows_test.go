package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdblockRejectsPartial200WithoutReplacingCache(t *testing.T) {
	const old = "||old-rules.test^\n"
	const incoming = "||incomplete-rules.test^\n"
	cache := filepath.Join(t.TempDir(), "rules.txt")
	if err := os.WriteFile(cache, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	store := &adblockStore{path: cache}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/partial" {
			w.Header().Set("Content-Range", "bytes 0-23/500")
		}
		_, _ = w.Write([]byte(incoming))
	}))
	defer srv.Close()
	err := store.refresh(context.Background(), srv.Client(), srv.URL+"/partial")
	disk, readErr := os.ReadFile(cache)
	mem := store.current()
	if err == nil || readErr != nil || string(disk) != old || mem == nil || !mem.rules.blocks("https://old-rules.test/script", "script") {
		t.Fatalf("partial refresh did not preserve prior rules: err=%v disk=%q read=%v", err, disk, readErr)
	}
	if err := store.refresh(context.Background(), srv.Client(), srv.URL+"/complete"); err != nil {
		t.Fatal(err)
	}
	if current := store.current(); current == nil || !current.rules.blocks("https://incomplete-rules.test/script", "script") {
		t.Fatal("complete refresh did not install the new list")
	}
}

func TestTaskURLDoesNotReinterpretOtherSchemesAsWebCredentials(t *testing.T) {
	for _, raw := range []string{
		"mailto:fixture@myreadingmanga.info",
		"custom:fixture@myreadingmanga.info/reader/",
		"fixture@myreadingmanga.info/reader/",
		"//fixture@myreadingmanga.info/reader/",
	} {
		if u, err := parseTaskWebURL(raw); err == nil || taskHost(raw) != "" {
			t.Errorf("ambiguous address %q accepted as %v", raw, u)
		}
	}
	if u, err := parseTaskWebURL("myreadingmanga.info:443/reader/?ref=https://fixture.invalid"); err != nil || u.Host != "myreadingmanga.info:443" {
		t.Fatalf("valid bare address with port/query rejected: %v %v", u, err)
	}
}

func TestDownloadFailureKeepsCommittedPageProgress(t *testing.T) {
	const work = "https://myreadingmanga.info/progress-fixture/"
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/three.png" {
			http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	root := flowFixSetup(t, `{"maxPages":1,"requestDelayMs":0,"retries":1}`, func() myreadingBrowser {
		return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
			return myreadingSnapshot{URL: work, Images: []string{srv.URL + "/one.png", srv.URL + "/two.png", srv.URL + "/three.png"}}, nil
		}}
	})
	m := NewManager()
	task := m.AddTask(work, "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "progress-fixture", daemonPrefix: "progress-fixture"})
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskError || !strings.Contains(got.Detail, "image 3/3") {
		t.Fatalf("unexpected failure state: %+v", got)
	}
	for i, name := range []string{"0001.png", "0002.png"} {
		record, ok := loadMyreadingPageRecord(filepath.Join(got.OutputDir, ".comic-pages", name[:4]+".json"), i)
		if _, err := os.Stat(filepath.Join(got.OutputDir, name)); err != nil || !ok || record.Name != name {
			t.Fatalf("first %d completed pages not committed: %v", i+1, err)
		}
	}
	for _, relative := range []string{"0003.png", filepath.Join(".comic-pages", "0003.json")} {
		if _, err := os.Stat(filepath.Join(got.OutputDir, relative)); !os.IsNotExist(err) {
			t.Fatalf("failed page was published: %s (%v)", relative, err)
		}
	}
	if got.Percent < .80 || got.Percent > .81 {
		t.Errorf("saved 2 of 3 pages but task progress is %.3f; expected about .803", got.Percent)
	}
}
