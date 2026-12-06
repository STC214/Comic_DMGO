package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestChromiumInstallerSkipsOversizedResponseBeforeReadingBody(t *testing.T) {
	var data bytes.Buffer
	zw := zip.NewWriter(&data)
	entry, err := zw.Create("chrome-win64/chrome.exe")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(entry, "local package fixture; never executed"); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	sent := make(chan struct{}, 1)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1073741825")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case sent <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-gate:
		}
	}))
	defer first.Close()
	defer release()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data.Bytes())
	}))
	defer second.Close()
	out := filepath.Join(t.TempDir(), "fixture.zip")
	done := make(chan error, 1)
	go func() {
		done <- chromiumSnapshotDownloadAtRevision(out, []string{first.URL, second.URL}, "1234567")
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("size fixture did not send its headers")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Error("installer still waited for the body of an already oversized response")
		release()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("fallback did not complete after the test released the body")
		}
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, data.Bytes()) {
		t.Fatalf("fallback archive was not preserved: bytes=%d err=%v", len(got), err)
	}
}

func TestChromiumSnapshotStreamAndExpandedSizesAreBounded(t *testing.T) {
	for _, tc := range []struct {
		size int
		want error
	}{{7, nil}, {8, nil}, {9, errChromiumSnapshotTooLarge}} {
		var staged bytes.Buffer
		err := copyChromiumSnapshot(&staged, strings.NewReader(strings.Repeat("x", tc.size)), 8)
		if !errors.Is(err, tc.want) || staged.Len() != min(tc.size, 8) {
			t.Errorf("stream of %d: staged=%d err=%v; want err=%v", tc.size, staged.Len(), err, tc.want)
		}
	}

	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for _, name := range []string{"chrome-win64/chrome.exe", "chrome-win64/notes.txt", "chrome-win64/license"} {
		entry, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, "1234"); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(data.Bytes()), int64(data.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkChromiumExpandedSize(z.File, 12); err != nil {
		t.Fatalf("exact expanded budget failed: %v", err)
	}
	if err := checkChromiumExpandedSize(z.File, 11); err == nil {
		t.Fatal("archive exceeding the combined size budget was accepted")
	}
}
