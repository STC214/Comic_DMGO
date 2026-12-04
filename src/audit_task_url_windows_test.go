package main

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestTaskURLNavigationNormalizesBareAddressAndKeepsResumeKey(t *testing.T) {
	const bare = "myreadingmanga.info/url-input-fixture/?ref=https://fixture.invalid"
	const absolute = "https://" + bare
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	root := flowFixSetup(t, `{"maxPages":1,"requestDelayMs":0,"retries":1}`, func() myreadingBrowser {
		return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
			return myreadingSnapshot{URL: absolute, Images: []string{srv.URL + "/page.png"}}, nil
		}}
	})
	previous := createMyreadingBrowser
	createMyreadingBrowser = func(engine, bin, profile string, headless bool, proxy string) (myreadingBrowser, error) {
		b, err := previous(engine, bin, profile, headless, proxy)
		return &captureTaskNavigation{myreadingBrowser: b, verify: func(target string) {
			t.Helper()
			if target != absolute {
				t.Errorf("browser was given %q; want %q", target, absolute)
			}
		}}, err
	}
	m := NewManager()
	task := m.AddTask(bare, "", root, false, false)
	if match := m.FindTaskByURL(absolute); task.Worker != "myreadingmanga" || match == nil || match.ID != task.ID {
		t.Fatal("routing and duplicate detection disagree")
	}
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "url-fix", daemonPrefix: "url-fix"})
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskDone || got.URL != bare {
		t.Fatalf("wrong task result: %+v", got)
	}
	record, ok := loadMyreadingPageRecord(filepath.Join(got.OutputDir, ".comic-pages", "0001.json"), 0)
	if !ok || record.Source != sha256.Sum256([]byte(bare+"\x00"+srv.URL+"/page.png")) {
		t.Fatalf("legacy resume identity changed: %+v", record)
	}
}

type captureTaskNavigation struct {
	myreadingBrowser
	verify func(string)
}

func (b *captureTaskNavigation) Snapshot(ctx context.Context, target string) (myreadingSnapshot, error) {
	b.verify(target)
	return b.myreadingBrowser.Snapshot(ctx, target)
}

func TestTaskWebURLValidatedConsistently(t *testing.T) {
	const suffix = "myreadingmanga.info/work/"
	for _, raw := range []string{suffix, "//" + suffix, "https://" + suffix} {
		u, err := parseTaskWebURL(raw)
		if err != nil || u.String() != "https://"+suffix || !sameComicPage(raw, "https://"+suffix+"2/") {
			t.Fatalf("address %q: %v %v", raw, u, err)
		}
	}
	for _, raw := range []string{"/work", "file://" + suffix, "https:///work"} {
		if _, err := parseTaskWebURL(raw); err == nil || taskHost(raw) != "" {
			t.Fatalf("accepted unsupported input %q", raw)
		}
	}
}
