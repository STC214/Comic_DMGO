package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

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
