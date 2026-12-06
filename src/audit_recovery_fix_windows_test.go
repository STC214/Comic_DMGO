//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveryFixRestoresProfileAfterSwapInterruption(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	const worker = "isolated-verified-profile-audit"
	dest := verifiedBrowserProfileDir(worker)
	parent := filepath.Dir(dest)
	if !strings.HasPrefix(strings.ToLower(filepath.Clean(parent)), strings.ToLower(filepath.Clean(root))+string(filepath.Separator)) {
		t.Fatalf("fixture escaped isolated workspace: %s", parent)
	}
	backup := filepath.Join(parent, ".profile-swap-1234", "previous")
	if err := os.MkdirAll(backup, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, ".profile-ready"), []byte(`{"source":"previous profile"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "Local State"), []byte("previous verified fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	browser := filepath.Join(root, "chromium.exe")
	actual, err := ensureTaskBrowserProfile(1042, worker, "content", browser, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{dest, actual} {
		if raw, err := os.ReadFile(filepath.Join(dir, "Local State")); err != nil || string(raw) != "previous verified fixture" {
			t.Fatalf("verified data not restored at %s: %q %v", dir, raw, err)
		}
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("old backup not moved: %v", err)
	}
	t.Log("known older backup restored before seeding the next task")
}

func TestInvalidProfileMarkerPreservesExistingProfile(t *testing.T) {
	for _, tc := range []struct {
		name, phase, marker string
	}{
		{"duplicate backup fields", "backup", `{"source":"first","SOURCE":"second"}`},
		{"truncated verified marker", "verified", `{"source":`},
		{"oversized verified marker", "verified", `{"source":"` + strings.Repeat("x", 256<<10) + `"}`},
		{"empty task marker", "task", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(root)
			t.Setenv("LOCALAPPDATA", t.TempDir())
			const worker, taskID = "profile-marker-audit", 51
			verified := verifiedBrowserProfileDir(worker)
			task := taskBrowserProfileDir(worker, taskID, "content")
			profile := verified
			switch tc.phase {
			case "backup":
				profile = filepath.Join(filepath.Dir(verified), browserProfileSwapPrefix(verified)+"410", "previous")
			case "task":
				profile = task
			}
			if err := os.MkdirAll(profile, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(name, data string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(profile, name), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(".profile-ready", tc.marker)
			write("Local State", "isolated profile data")
			browser := filepath.Join(root, "chromium.exe")
			got, err := ensureTaskBrowserProfile(taskID, worker, "content", browser, "", false)
			if err == nil || got != "" {
				t.Errorf("invalid %s marker accepted: path=%q err=%v", tc.phase, got, err)
			}
			for name, want := range map[string]string{".profile-ready": tc.marker, "Local State": "isolated profile data"} {
				raw, err := os.ReadFile(filepath.Join(profile, name))
				if err != nil || string(raw) != want {
					t.Errorf("original %s not preserved: %v", name, err)
				}
			}
			if profile != task {
				if _, err := os.Stat(task); !os.IsNotExist(err) {
					t.Errorf("invalid profile was used to seed a task: %v", err)
				}
			}
			if tc.phase == "backup" {
				if _, err := os.Stat(verified); !os.IsNotExist(err) {
					t.Errorf("invalid backup was promoted: %v", err)
				}
			}
		})
	}
}

func TestRecoveryFixReplacesManagedUppercaseExtension(t *testing.T) {
	out := t.TempDir()
	recDir := filepath.Join(out, ".comic-pages")
	if err := os.Mkdir(recDir, 0700); err != nil {
		t.Fatal(err)
	}
	imagePath := filepath.Join(out, "0001.PNG")
	original := []byte("damaged local image")
	if err := os.WriteFile(imagePath, original, 0600); err != nil {
		t.Fatal(err)
	}
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	url := srv.URL + "/page.png"
	r := myreadingPageRecord{Name: "0001.PNG", Source: sha256.Sum256([]byte(srv.URL + "\x00" + url)), Digest: fmtSHA(png)}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recDir, "0001.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadMyreadingPageRecord(filepath.Join(recDir, "0001.json"), 0); !ok {
		t.Fatal("uppercase record not accepted")
	}
	for i := 0; i < 2; i++ {
		n, _, err := downloadMyreadingImages(context.Background(), nil, []string{url}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
		if n != 1 || err != nil {
			t.Fatalf("attempt %d: %d %v", i+1, n, err)
		}
	}
	if got, err := os.ReadFile(imagePath); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("managed image not repaired: %q %v", got, err)
	}
	fixed, ok := loadMyreadingPageRecord(filepath.Join(recDir, "0001.json"), 0)
	if !ok || fixed.Name != "0001.PNG" || fixed.Digest != fmtSHA(png) {
		t.Fatalf("updated record invalid: %+v", fixed)
	}
}

func fmtSHA(data []byte) string { digest := sha256.Sum256(data); return hex.EncodeToString(digest[:]) }

func TestRecoveryFixCommittedJournalRepairsDamagedMarker(t *testing.T) {
	for _, kind := range []string{"truncated", "missing", "valid-conflict"} {
		t.Run(kind, func(t *testing.T) { testRecoveryFixMarker(t, kind) })
	}
}
func testRecoveryFixMarker(t *testing.T, kind string) {
	out := t.TempDir()
	records := filepath.Join(out, ".comic-pages")
	journal := filepath.Join(records, ".page-commit-fixture")
	if err := os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "0001.png")
	marker := filepath.Join(records, "0001.json")
	staged := filepath.Join(out, "incoming.png")
	png := testPNGBytes(t)
	for name, raw := range map[string][]byte{final: []byte("previous image"), marker: []byte("previous marker"), staged: png} {
		if err := os.WriteFile(name, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	url := srv.URL + "/page.png"
	source := sha256.Sum256([]byte(srv.URL + "\x00" + url))
	if err := saveMyreadingPageIntent(journal, staged, out, marker, "0001.png", "0001.png", source); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{final, filepath.Join(journal, "previous-image")}, {marker, filepath.Join(journal, "previous.json")}, {staged, final}, {filepath.Join(journal, "new.json"), marker}} {
		if err := os.Rename(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	switch kind {
	case "truncated":
		if err := os.WriteFile(marker, []byte("{truncated"), 0600); err != nil {
			t.Fatal(err)
		}
	case "missing":
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	case "valid-conflict":
		other := myreadingPageRecord{Name: "0001.png", Source: sha256.Sum256([]byte("another source")), Digest: fmtSHA(png)}
		raw, err := json.Marshal(other)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, raw, 0600); err != nil {
			t.Fatal(err)
		}
		defer func() {
			got, err := os.ReadFile(marker)
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("valid conflict overwritten: %v", err)
			}
		}()
	}
	if n, _, err := downloadMyreadingImages(context.Background(), nil, []string{url}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil); kind == "valid-conflict" {
		if n != 0 || err == nil || !strings.Contains(err.Error(), "current record conflicts") {
			t.Fatalf("valid conflict not protected: %d %v", n, err)
		}
		return
	} else if n != 1 || err != nil {
		t.Fatalf("repair unexpected: %d %v", n, err)
	}
	if got, err := os.ReadFile(final); err != nil || !bytes.Equal(got, png) {
		t.Fatalf("published file changed: %v", err)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("journal not cleaned: %v", err)
	}
	rec, ok := loadMyreadingPageRecord(marker, 0)
	if !ok || rec.Source != source || rec.Digest != fmtSHA(png) {
		t.Fatalf("record not repaired: %+v", rec)
	}

}
