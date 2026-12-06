package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestChromiumInstallerStageCleanupIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failures   int
		wantCalls  int
		wantFailed bool
	}{
		{"immediate", 0, 1, false},
		{"temporary sharing failure", 2, 3, false},
		{"persistent failure", 10, 6, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".chromium-install-fixture")
			failure := errors.New("fixture: file still open")
			calls, waits := 0, 0
			err := removeChromiumInstallStaging(path, func(got string) error {
				if got != path {
					t.Fatalf("cleanup path=%q, want %q", got, path)
				}
				calls++
				if calls <= tc.failures {
					return failure
				}
				return nil
			}, func(delay time.Duration) {
				if delay != 200*time.Millisecond {
					t.Fatalf("retry delay=%s", delay)
				}
				waits++
			})
			if calls != tc.wantCalls || waits != calls-1 || (err != nil) != tc.wantFailed ||
				(tc.wantFailed && !errors.Is(err, failure)) {
				t.Fatalf("cleanup calls=%d waits=%d err=%v", calls, waits, err)
			}
		})
	}
}

type chromiumOfflineTransport struct{ requests int }

func (t *chromiumOfflineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.requests++
	return nil, errors.New("fixture is offline")
}

func TestChromiumInstallerRestoresPreviousNestedLayoutOffline(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "chromium")
	relative := filepath.Join("chrome-win64", "chrome.exe")
	expected := filepath.Join(target, relative)
	transaction := filepath.Join(root, chromiumInstallPrefix+"992")
	backup := filepath.Join(transaction, "previous")
	for _, dir := range []string{filepath.Dir(expected), transaction} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	original := []byte("old nested Chromium fixture; never executed")
	if err := os.WriteFile(expected, original, 0600); err != nil {
		t.Fatal(err)
	}
	if selected := resolveChromiumExecutableInDir(target); selected != expected {
		t.Fatalf("fixture is not a recognized installation: %q", selected)
	}
	if err := recordChromiumInstallBackup(target, transaction); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption immediately after the first directory move.
	if err := os.Rename(target, backup); err != nil {
		t.Fatal(err)
	}
	transport := &chromiumOfflineTransport{}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = oldTransport }()
	got, err := downloadChromiumToRuntime(root)
	if err != nil || got != expected || transport.requests != 0 {
		t.Fatalf("nested backup was not recovered offline: path=%q requests=%d error=%v", got, transport.requests, err)
	}
	if data, err := os.ReadFile(got); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("restored nested executable differs from the previous install: %v", err)
	}
}

func TestChromiumInstallerUsesItsOwnBackupIdentifier(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "chromium")
	transaction := filepath.Join(root, chromiumInstallPrefix+"991")
	previous := filepath.Join(transaction, "previous")
	next := filepath.Join(transaction, "next")
	for _, dir := range []string{target, next} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		filepath.Join(target, "chrome.exe"): "previous fixture; never executed",
		filepath.Join(next, "chrome.exe"):   "new fixture; never executed",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordChromiumInstallBackup(target, transaction); err != nil {
		t.Fatal(err)
	}
	if path, err := recoverChromiumInstall(target); err != nil || path != "" {
		t.Fatalf("recovery should leave existing target alone: %q %v", path, err)
	}
	stop := errors.New("simulated interruption after first directory move")
	keep, err := swapChromiumDir(target, next, previous, func(from, to string) error {
		if from != target {
			return stop
		}
		return os.Rename(from, to)
	})
	if !keep || !errors.Is(err, stop) {
		t.Fatalf("interrupted swap keep=%t err=%v", keep, err)
	}
	restored, err := recoverChromiumInstall(target)
	if err != nil || restored != filepath.Join(target, "chrome.exe") {
		t.Fatalf("identifier from installer was not usable: %q %v", restored, err)
	}
	got, err := os.ReadFile(restored)
	if err != nil || string(got) != "previous fixture; never executed" {
		t.Fatalf("old Chromium fixture not restored: %q %v", got, err)
	}
	staged, err := os.ReadFile(filepath.Join(next, "chrome.exe"))
	if err != nil || string(staged) != "new fixture; never executed" {
		t.Fatalf("uncommitted candidate was changed: %q %v", staged, err)
	}
}

func TestChromiumInstallerRecoversInterruptedSwapBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault string
	}{
		{"intact backup", ""},
		{"changed backup", "changed"},
		{"multiple backups", "multiple"},
		{"unmarked legacy directory", "unmarked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			oldTransport := http.DefaultTransport
			transport := &chromiumOfflineTransport{}
			http.DefaultTransport = transport
			defer func() { http.DefaultTransport = oldTransport }()
			original := []byte("previous Chromium fixture; never executed")
			setup := func(name string, data []byte, marked bool) string {
				t.Helper()
				stage := filepath.Join(root, name)
				backup := filepath.Join(stage, "previous")
				if err := os.MkdirAll(backup, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(backup, "chrome.exe"), data, 0600); err != nil {
					t.Fatal(err)
				}
				if marked {
					if err := os.WriteFile(filepath.Join(stage, "previous.sha256"), []byte(fmtSHA(original)), 0600); err != nil {
						t.Fatal(err)
					}
				}
				return backup
			}
			data := original
			if tc.fault == "changed" {
				data = []byte("backup was changed")
			}
			backup := setup(".chromium-install-410", data, tc.fault != "unmarked")
			if tc.fault == "multiple" {
				setup(".chromium-install-411", original, true)
			}
			target := filepath.Join(root, "chromium", "chrome.exe")
			got, err := downloadChromiumToRuntime(root)
			if tc.fault == "" {
				if err != nil || got != target || transport.requests != 0 {
					t.Fatalf("intact backup not recovered offline: path=%q err=%v requests=%d", got, err, transport.requests)
				}
				raw, err := os.ReadFile(target)
				if err != nil || !bytes.Equal(raw, original) {
					t.Fatalf("wrong restored executable: %q %v", raw, err)
				}
				return
			}
			if err == nil || got != "" {
				t.Errorf("unexpected successful installation: %q %v", got, err)
			}
			switch tc.fault {
			case "unmarked":
				if transport.requests == 0 {
					t.Error("unmarked directory prevented normal installer fallback")
				}
			default:
				if transport.requests != 0 || err == nil || !strings.Contains(err.Error(), "backup") {
					t.Errorf("backup conflict not reported before network: err=%v requests=%d", err, transport.requests)
				}
			}
			raw, err := os.ReadFile(filepath.Join(backup, "chrome.exe"))
			if err != nil || !bytes.Equal(raw, data) {
				t.Errorf("unconfirmed backup no longer intact: %q %v", raw, err)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Errorf("unconfirmed backup was activated: %v", err)
			}
		})
	}
}

func TestChromiumRevisionTriesMirrorAfterInvalidSuccessResponse(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, "<html>temporarily unavailable</html>")
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, "1234567")
	}))
	defer second.Close()
	if got, err := chromiumSnapshotRevision([]string{first.URL, second.URL}); err != nil || got != "1234567" {
		t.Fatalf("revision=%q err=%v; want valid result from second mirror", got, err)
	}
}

func TestChromiumDownloadTriesMirrorAfterIncompleteOrInvalidArchive(t *testing.T) {
	makeZIP := func(name string) []byte {
		t.Helper()
		var buf bytes.Buffer
		writer := zip.NewWriter(&buf)
		entry, err := writer.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = entry.Write([]byte("file fixture; never executed")); err != nil {
			t.Fatal(err)
		}
		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	good := makeZIP("chrome-win64/chrome.exe")
	corrupt := bytes.Clone(good)
	offset := bytes.Index(corrupt, []byte("file fixture; never executed"))
	if offset < 0 {
		t.Fatal("could not construct corrupt archive fixture")
	}
	corrupt[offset] ^= 1
	for _, tc := range []struct {
		name   string
		status int
		ranged bool
		bytes  []byte
	}{
		{"206 despite valid directory", 206, true, good},
		{"200 with content range", 200, true, good},
		{"HTML with status 200", 200, false, []byte("<html>bad mirror</html>")},
		{"ZIP contains no executable candidate", 200, false, makeZIP("chrome-win64/notes.txt")},
		{"ZIP entry checksum does not match", 200, false, corrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.ranged {
					w.Header().Set("Content-Range", "bytes 0-10/2000")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.bytes)
			}))
			defer first.Close()
			requests := make(chan struct{}, 1)
			second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests <- struct{}{}
				_, _ = w.Write(good)
			}))
			defer second.Close()
			path := filepath.Join(t.TempDir(), "snapshot.zip")
			if err := chromiumSnapshotDownload(path, []string{first.URL, second.URL}, "1234567"); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, good) || len(requests) != 1 {
				t.Errorf("invalid first mirror was not skipped: archive=%d bytes, second requests=%d, err=%v", len(got), len(requests), err)
			}
		})
	}
}

func TestChromiumPackageRootSkipsDirectoryNamedLikeExecutable(t *testing.T) {
	root := t.TempDir()
	decoy := filepath.Join(root, "chrome-win", "chrome.exe")
	valid := filepath.Join(root, "chrome-win64")
	for _, path := range []string{decoy, valid} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(valid, "chrome.exe"), []byte("file fixture; never executed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := chromiumPackageRoot(root); err != nil || got != valid {
		t.Fatalf("selected %q, err=%v; want %q", got, err, valid)
	}
}

func TestChromiumDownloadUsesFallbackMirrorsOwnRevision(t *testing.T) {
	var data bytes.Buffer
	z := zip.NewWriter(&data)
	file, err := z.Create("chrome-win64/chrome.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("local archive fixture; never executed")); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	mirror := func(revision string, reachable bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/Win_x64/LAST_CHANGE":
				_, _ = fmt.Fprintln(w, revision)
			case reachable && r.URL.Path == "/Win_x64/"+revision+"/chrome-win.zip":
				_, _ = w.Write(data.Bytes())
			default:
				http.NotFound(w, r)
			}
		}))
	}
	first, second := mirror("1234568", false), mirror("1234567", true)
	defer first.Close()
	defer second.Close()
	mirrors := []string{first.URL, second.URL}
	revision, err := chromiumSnapshotRevision(mirrors)
	if err != nil || revision != "1234568" {
		t.Fatalf("primary revision = %q, err=%v", revision, err)
	}
	out := filepath.Join(t.TempDir(), "snapshot.zip")
	if err := chromiumSnapshotDownload(out, mirrors, revision); err != nil {
		t.Fatalf("valid archive was available at the second mirror's revision: %v", err)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, data.Bytes()) {
		t.Fatalf("fallback mirror did not publish a verified archive: bytes=%d err=%v", len(got), err)
	}
}

func TestPersistedStateRejectsDuplicateKeysUnderUnicodeCaseFold(t *testing.T) {
	for _, raw := range []string{
		`{"version":5,"tasks":[{"id":1,"state":"done"}],"taſks":[]}`,
		`{"version":5,"tasks":[{"id":1,"state":"done","ſtate":"error"}]}`,
	} {
		state, err := parsePersistedAppState([]byte(raw))
		if state != nil || err == nil {
			t.Errorf("duplicate field accepted: %+v err=%v", state, err)
		}
	}
	state, err := parsePersistedAppState([]byte(`{"version":5,"taſks":[{"id":1,"ſtate":"done"}]}`))
	if err != nil || state == nil || len(state.Tasks) != 1 || state.Tasks[0].State != TaskDone {
		t.Fatalf("nonduplicate decoder-equivalent key rejected: %+v err=%v", state, err)
	}
}
