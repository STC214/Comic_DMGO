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
)

func TestImageTransportDoesNotCommitPartialResponses(t *testing.T) {
	partial := testPNGBytes(t)
	full := auditPagePNG(t, color.RGBA{B: 255, A: 255})
	for _, tc := range []struct {
		name   string
		status int
		legacy bool
	}{
		{"unsolicited 206", 206, false},
		{"200 with content range", 200, false},
		{"previously accepted partial page", 206, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				if requests.Add(1) == 1 {
					w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(partial)-1, len(partial)+1024))
					w.WriteHeader(tc.status)
					_, _ = w.Write(partial)
					return
				}
				_, _ = w.Write(full)
			}))
			defer srv.Close()
			out := t.TempDir()
			page, marker := filepath.Join(out, "0001.png"), filepath.Join(out, ".comic-pages", "0001.json")
			raw := srv.URL + "/page.png"
			var previous []byte
			if tc.legacy {
				record := myreadingPageRecord{Source: sha256.Sum256([]byte(srv.URL + "\x00" + raw)), Name: "0001.png", Digest: fmtSHA(partial), Validation: 2}
				var err error
				previous, err = json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.MkdirAll(filepath.Dir(marker), 0700); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(marker, previous, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(page, partial, 0600); err != nil {
					t.Fatal(err)
				}
			}
			fetch := func() (int, error) {
				n, _, err := downloadMyreadingImages(context.Background(), nil, []string{raw}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
				return n, err
			}
			if n, err := fetch(); n != 0 || err == nil || !strings.Contains(err.Error(), "partial image response") {
				t.Fatalf("ranged response not rejected: pages=%d err=%v", n, err)
			}
			if tc.legacy {
				for path, want := range map[string][]byte{marker: previous, page: partial} {
					if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
						t.Fatalf("old file changed: %s %v", path, err)
					}
				}
			} else {
				for _, path := range []string{marker, page} {
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Fatalf("unexpected publication: %s %v", path, err)
					}
				}
			}
			for i := 0; i < 2; i++ {
				if n, err := fetch(); n != 1 || err != nil || requests.Load() != 2 {
					t.Fatalf("full response / resume: pages=%d requests=%d err=%v", n, requests.Load(), err)
				}
			}
			if got, err := os.ReadFile(page); err != nil || !bytes.Equal(got, full) {
				t.Fatalf("full file not committed: %v", err)
			}
			if got, ok := loadMyreadingPageRecord(marker, 0); !ok || got.Validation != myreadingImageValidationVersion {
				t.Fatalf("invalid record: %+v", got)
			}
		})
	}
}
