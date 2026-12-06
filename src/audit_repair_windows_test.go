//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditRepairStateSchema(t *testing.T) {
	raw := []byte(`{"version":5,"legacyTasks":[{"id":42,"title":"local fixture"}]}`)
	if state, err := parsePersistedAppState(raw); state != nil || err == nil {
		t.Fatalf("missing tasks field accepted: state=%+v err=%v", state, err)
	}
	for _, valid := range []string{`{"version":5,"tasks":null}`, `{"tasks":[]}`} {
		if state, err := parsePersistedAppState([]byte(valid)); state == nil || err != nil {
			t.Fatalf("empty library rejected: %s: %v", valid, err)
		}
	}
}

func TestAuditRepairRejectsAmbiguousTaskLists(t *testing.T) {
	for _, raw := range []string{
		`{"version":5,"tasks":[{"id":1}],"tasks":[]}`,
		`{"version":5,"tasks":[{"id":1}],"Tasks":[]}`,
		`{"version":999,"version":5,"tasks":[]}`,
		`{"version":5,"tasks":[{"id":1,"title":"original","Title":"replacement"}]}`,
	} {
		if state, err := parsePersistedAppState([]byte(raw)); state != nil || err == nil {
			t.Errorf("ambiguous state accepted: %s, parsed=%+v, error=%v", raw, state, err)
		}
	}
}

func TestAuditRepairResumeFileIntegrity(t *testing.T) {
	want := auditPagePNG(t, color.RGBA{R: 255, A: 255})
	replacement := auditPagePNG(t, color.RGBA{B: 255, A: 255})
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(want)
	}))
	defer srv.Close()
	url := srv.URL + "/page.png"
	for _, kind := range []string{"content-replaced", "oversized", "legacy-marker"} {
		t.Run(kind, func(t *testing.T) {
			requests = 0
			out := t.TempDir()
			dir := filepath.Join(out, ".comic-pages")
			path := filepath.Join(out, "0001.png")
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			record := myreadingPageRecord{Source: sha256.Sum256([]byte(srv.URL + "\x00" + url)), Name: "0001.png"}
			if kind != "legacy-marker" {
				record.Digest = fmt.Sprintf("%x", sha256.Sum256(want))
			}
			raw, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "0001.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, replacement, 0600); err != nil {
				t.Fatal(err)
			}
			if kind == "oversized" {
				if err := os.Truncate(path, maxMyreadingImageBytes+1); err != nil {
					t.Fatal(err)
				}
			}
			for attempt := 1; attempt <= 2; attempt++ {
				count, _, err := downloadMyreadingImages(context.Background(), nil, []string{url}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
				got, readErr := os.ReadFile(path)
				if count != 1 || requests != 1 || err != nil || readErr != nil || !bytes.Equal(got, want) {
					t.Fatalf("attempt %d: count=%d requests=%d err=%v readErr=%v", attempt, count, requests, err, readErr)
				}
			}
			if record, ok := loadMyreadingPageRecord(filepath.Join(dir, "0001.json"), 0); !ok || record.Digest != fmt.Sprintf("%x", sha256.Sum256(want)) {
				t.Fatalf("unexpected persisted digest: %+v (read=%v)", record, ok)
			}
		})
	}
}

type followupBrowser struct {
	fakeMyreadingBrowser
	next           string
	challengeAgain bool
	seen           int
	visible        bool
}

func (b *followupBrowser) SetVisible(show bool) error { b.visible = show; return nil }
func (b *followupBrowser) Snapshot(_ context.Context, target string) (myreadingSnapshot, error) {
	b.seen++
	if b.challengeAgain {
		return myreadingSnapshot{Verification: true}, nil
	}
	return myreadingSnapshot{URL: target, Title: "Fixture", Images: []string{b.imageURL}, NextURLs: []string{b.next}}, nil
}
func (b *followupBrowser) CurrentSnapshot(context.Context) (myreadingSnapshot, error) {
	if !b.challengeAgain {
		return myreadingSnapshot{}, errors.New("unexpected challenge poll")
	}
	return myreadingSnapshot{Title: "Fixture", Images: []string{b.imageURL}}, nil
}

func TestAuditRepairWorkerTerminalState(t *testing.T) {
	for _, challengeAgain := range []bool{false, true} {
		t.Run(map[bool]string{false: "page-cap", true: "challenge-again"}[challengeAgain], func(t *testing.T) {
			tmp := t.TempDir()
			t.Chdir(tmp)
			t.Setenv("LOCALAPPDATA", t.TempDir())
			t.Setenv("MYREADING_ENGINE", "rod")
			if err := os.WriteFile("config.json", []byte(`{"maxPages":1,"requestDelayMs":0}`), 0600); err != nil {
				t.Fatal(err)
			}
			png := testPNGBytes(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(png)
			}))
			defer srv.Close()
			b := &followupBrowser{fakeMyreadingBrowser: fakeMyreadingBrowser{imageURL: srv.URL + "/page.png"}, next: "https://myreadingmanga.info/followup/2/", challengeAgain: challengeAgain}
			oldFactory, oldPath := createMyreadingBrowser, currentChromiumPath()
			t.Cleanup(func() { createMyreadingBrowser = oldFactory; setChromiumPath(oldPath) })
			bin := filepath.Join(tmp, "chromium.exe")
			if err := os.WriteFile(bin, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			setChromiumPath(bin)
			createMyreadingBrowser = func(string, string, string, bool, string) (myreadingBrowser, error) { return b, nil }
			m := NewManager()
			task := m.AddTask("https://myreadingmanga.info/followup/", "", tmp, false, false)
			m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "followup-fixture", daemonPrefix: "followup-fixture"})
			got, _ := m.taskCopy(task.ID)
			if challengeAgain {
				if got.State != TaskError || !b.closed || b.visible || !strings.Contains(got.Detail, "retry") {
					t.Fatalf("not reproduced: state=%s closed=%v visible=%v detail=%q", got.State, b.closed, b.visible, got.Detail)
				}
				t.Logf("state=%s closed=%v visible=%v detail=%q", got.State, b.closed, b.visible, got.Detail)
				return
			}
			if got.State != TaskError || b.seen != 1 || !strings.Contains(got.Detail, "page limit") || got.OutputDir != "" {
				t.Fatalf("not reproduced: state=%s snapshots=%d next=%q detail=%q", got.State, b.seen, b.next, got.Detail)
			}
			t.Logf("state=%s visited=%d unvisited=%s detail=%q", got.State, b.seen, b.next, got.Detail)
		})
	}
}
