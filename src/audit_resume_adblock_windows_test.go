package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResumeRepairsMissingMarkerTargetWithoutReplacingOtherFiles(t *testing.T) {
	png := auditPagePNG(t, color.RGBA{R: 255, A: 255})
	foreign := auditPagePNG(t, color.RGBA{B: 255, A: 255})
	var responses atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		responses.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	url := srv.URL + "/page"
	wantDigest := fmt.Sprintf("%x", sha256.Sum256(png))
	for _, tc := range []struct {
		name, file string
		data       []byte
	}{
		{"same image", "0001.png", png},
		{"conflicting alternate extension", "0001.jpg", foreign},
		{"no existing image", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			dir := filepath.Join(out, ".comic-pages")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "0001.json")
			record := myreadingPageRecord{Source: sha256.Sum256([]byte(srv.URL + "\x00" + url)), Name: "0001.webp", Digest: wantDigest, Validation: myreadingImageValidationVersion}
			raw, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, raw, 0600); err != nil {
				t.Fatal(err)
			}
			oldTime := time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)
			if tc.file != "" {
				path := filepath.Join(out, tc.file)
				if err := os.WriteFile(path, tc.data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, oldTime, oldTime); err != nil {
					t.Fatal(err)
				}
			}
			download := func() (int, error) {
				n, _, err := downloadMyreadingImages(context.Background(), nil, []string{url}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
				return n, err
			}
			before := responses.Load()
			n, err := download()
			if tc.name == "conflicting alternate extension" {
				if err == nil || n != 0 || !strings.Contains(err.Error(), "unmanaged image") {
					t.Errorf("conflict was not preserved: pages=%d err=%v", n, err)
				}
				got, readErr := os.ReadFile(marker)
				if readErr != nil || !bytes.Equal(got, raw) {
					t.Errorf("conflict changed the original marker: %v", readErr)
				}
				if _, statErr := os.Stat(filepath.Join(out, "0001.png")); !os.IsNotExist(statErr) {
					t.Errorf("conflict published a second numbered image: %v", statErr)
				}
			} else {
				if err != nil || n != 1 {
					t.Errorf("missing marker target prevented repair: pages=%d err=%v", n, err)
				}
				got, ok := loadMyreadingPageRecord(marker, 0)
				if !ok || got.Name != "0001.png" || got.Digest != wantDigest {
					t.Errorf("wrong repaired marker: %+v valid=%t", got, ok)
				}
				if n, err := download(); n != 1 || err != nil || responses.Load()-before != 1 {
					t.Errorf("corrected record did not resume: pages=%d requests=%d err=%v", n, responses.Load()-before, err)
				}
			}
			if tc.file != "" {
				path := filepath.Join(out, tc.file)
				got, err := os.ReadFile(path)
				info, statErr := os.Stat(path)
				if err != nil || statErr != nil || !bytes.Equal(got, tc.data) || !info.ModTime().Equal(oldTime) {
					t.Errorf("existing image was rewritten: read=%v stat=%v", err, statErr)
				}
			}
		})
	}
}

func TestAdblockUpdateAcceptsLongIgnoredLineWithinFileLimit(t *testing.T) {
	rules := "!" + strings.Repeat("x", 70<<10) + "\n||fixture-ads.example^\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, rules)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "rules.txt")
	store := &adblockStore{path: path}
	if err := store.refresh(context.Background(), srv.Client(), srv.URL); err != nil {
		t.Fatalf("valid rules below the file limit were rejected: %v", err)
	}
	active := store.current()
	if active == nil || !active.rules.blocks("https://fixture-ads.example/banner", "image") {
		t.Fatal("short rule after long comment was lost")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != rules {
		t.Fatalf("valid source not persisted: %v", err)
	}
}
