package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestReaderWritesDetectedImageFormat(t *testing.T) {
	payload := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name, path      string
		browser, legacy bool
	}{
		{name: "misleading extension on HTTP fallback", path: "/page.jpg"},
		{name: "opaque browser URL", path: "/get-image", browser: true},
		{name: "migrate existing managed page", path: "/page.jpg", legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			raw, referer := srv.URL+tc.path, srv.URL+"/reader"
			recordDir := filepath.Join(out, ".comic-pages")
			var browser myreadingBrowser
			if tc.browser {
				browser = &fakeMyreadingBrowser{}
			}
			if tc.legacy {
				digest := sha256.Sum256(payload)
				record := myreadingPageRecord{
					Source: sha256.Sum256([]byte(referer + "\x00" + raw)),
					Name:   "0001.jpg", Digest: hex.EncodeToString(digest[:]), Validation: 1,
				}
				encoded, err := json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Mkdir(recordDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(recordDir, "0001.json"), encoded, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(out, "0001.jpg"), payload, 0600); err != nil {
					t.Fatal(err)
				}
			}
			n, _, err := downloadMyreadingImages(context.Background(), browser, []string{raw}, referer, out, nil, 1, func(int, int, int64, int64) {}, nil)
			if err != nil || n != 1 {
				t.Fatalf("downloaded %d pages: %v", n, err)
			}
			marked, ok := loadMyreadingPageRecord(filepath.Join(recordDir, "0001.json"), 0)
			if !ok || marked.Name != "0001.png" {
				t.Errorf("recorded name = %q; want 0001.png", marked.Name)
			}
			if _, err := os.Stat(filepath.Join(out, "0001.png")); err != nil {
				t.Errorf("missing PNG: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(out, "0001.jpg")); !os.IsNotExist(err) {
				t.Errorf("misnamed JPEG still present: %v", err)
			}
		})
	}
}
