//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func TestDec4OutputPathClipsWindowsUTF16Component(t *testing.T) {
	root := t.TempDir()
	task := Task{ID: 42, URL: "https://myreadingmanga.info/local-title-fixture/"}
	images := []string{"http://127.0.0.1/page.png"}
	short := filepath.Base(mustReserveMyreadingOutput(t, root, "短标题", task, images))
	if short != "短标题" {
		t.Fatalf("ordinary title changed: %q", short)
	}
	out := mustReserveMyreadingOutput(t, root, strings.Repeat("😀", 120), task, images)
	if units := len(utf16.Encode([]rune(filepath.Base(out)))); units > 255 {
		t.Fatalf("directory still too long: %d UTF-16 units", units)
	}
	reserved := filepath.Base(mustReserveMyreadingOutput(t, root, "NUL.txt", task, images))
	if reserved != "_NUL.txt" {
		t.Fatalf("Windows reserved filename was not escaped: %q", reserved)
	}
}

func TestDec4InvalidConfigDoesNotPartiallyApply(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("MYREADING_ENGINE", "")
	for _, raw := range []string{`{"engine":"playwright","pageTimeoutSeconds":"invalid","requestDelayMs":42}`, "null"} {
		if err := os.WriteFile("config.json", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		c := loadMyreadingConfig()
		if c.Engine != "rod" || c.PageTimeout != 90 || c.RequestDelay != 250 {
			t.Fatalf("partial config: %+v", c)
		}
	}
	if err := os.WriteFile("config.json", []byte(`{"engine":"playwright","pageTimeoutSeconds":25,"requestDelayMs":42}`), 0600); err != nil {
		t.Fatal(err)
	}
	c := loadMyreadingConfig()
	if c.Engine != "playwright" || c.PageTimeout != 25 || c.RequestDelay != 42 {
		t.Fatalf("valid config not applied: %+v", c)
	}
	t.Setenv("MYREADING_ENGINE", "rod")
	if c := loadMyreadingConfig(); c.Engine != "rod" || c.PageTimeout != 25 {
		t.Fatalf("environment override changed other values: %+v", c)
	}
}

func TestDec4ValidatesEveryAPNGFrame(t *testing.T) {
	base := testPNGBytes(t)
	cfg, _, err := image.DecodeConfig(bytes.NewReader(base))
	if err != nil {
		t.Fatal(err)
	}
	var idat []byte
	for pos := 8; pos+12 <= len(base); {
		n := int(binary.BigEndian.Uint32(base[pos:]))
		tag := string(base[pos+4 : pos+8])
		if tag == "IDAT" {
			idat = append(idat, base[pos+8:pos+8+n]...)
		}
		pos += n + 12
	}
	if len(idat) == 0 {
		t.Fatal("fixture PNG has no image stream")
	}
	for _, tc := range []struct {
		name         string
		defaultFrame bool
		broken       string
	}{
		{"ordinary PNG", false, "static"},
		{"animation includes default", true, ""},
		{"animation separate from default", false, ""},
		{"missing frames", true, "missing"},
		{"invalid compressed frame", true, "compressed"},
		{"invalid frame sequence", false, "sequence"},
		{"invalid frame checksum", true, "crc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f bytes.Buffer
			if tc.broken == "static" {
				f.Write(base)
			} else {
				f.Write(base[:33])
				var actl [8]byte
				binary.BigEndian.PutUint32(actl[:4], 2)
				appendMyreadingPNGChunk(&f, "acTL", actl[:])
				if tc.broken == "missing" {
					appendMyreadingPNGChunk(&f, "IDAT", idat)
				} else {
					var seq uint32
					fctl := func() {
						var data [26]byte
						binary.BigEndian.PutUint32(data[:4], seq)
						seq++
						binary.BigEndian.PutUint32(data[4:8], uint32(cfg.Width))
						binary.BigEndian.PutUint32(data[8:12], uint32(cfg.Height))
						appendMyreadingPNGChunk(&f, "fcTL", data[:])
					}
					fdat := func(broken string) {
						payload := idat
						if broken == "compressed" {
							payload = []byte("not a complete frame")
						}
						data := make([]byte, 4, len(payload)+4)
						value := seq
						if broken == "sequence" {
							value++
						}
						binary.BigEndian.PutUint32(data, value)
						seq++
						appendMyreadingPNGChunk(&f, "fdAT", append(data, payload...))
						if broken == "crc" {
							f.Bytes()[f.Len()-1] ^= 1
						}
					}
					if tc.defaultFrame {
						fctl()
					}
					appendMyreadingPNGChunk(&f, "IDAT", idat)
					if !tc.defaultFrame {
						fctl()
						fdat("")
					}
					fctl()
					fdat(tc.broken)
				}
				appendMyreadingPNGChunk(&f, "IEND", nil)
			}
			path := filepath.Join(t.TempDir(), "fixture.png")
			if err := os.WriteFile(path, f.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			wantOK := tc.broken == "" || tc.broken == "static"
			if err := validateDownloadedImage(path, "image/png"); (err == nil) != wantOK {
				t.Fatalf("expected valid=%v, error=%v", wantOK, err)
			}
		})
	}
}

func TestDec4WaitsForInitialBrowserPage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	polls := 0
	if err := waitMyreadingInitialPage(ctx, time.Millisecond, func() bool { polls++; return polls == 3 }); err != nil || polls != 3 {
		t.Fatalf("delayed page not detected: %d %v", polls, err)
	}
	missing, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	if err := waitMyreadingInitialPage(missing, time.Millisecond, func() bool { return false }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing page did not timeout: %v", err)
	}
}

func TestDec4RevalidatesPreviouslyAcceptedAPNGOnResume(t *testing.T) {
	base := testPNGBytes(t)
	var incomplete bytes.Buffer
	incomplete.Write(base[:33])
	var actl [8]byte
	binary.BigEndian.PutUint32(actl[:4], 2)
	appendMyreadingPNGChunk(&incomplete, "acTL", actl[:])
	incomplete.Write(base[33:])
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(base)
	}))
	defer srv.Close()
	out := t.TempDir()
	dir := filepath.Join(out, ".comic-pages")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rawURL := srv.URL + "/page.png"
	marker := filepath.Join(dir, "0001.json")
	imagePath := filepath.Join(out, "0001.png")
	legacy := myreadingPageRecord{Source: sha256.Sum256([]byte(srv.URL + "\x00" + rawURL)), Name: "0001.png",
		Digest: fmt.Sprintf("%x", sha256.Sum256(incomplete.Bytes()))}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imagePath, incomplete.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		n, _, err := downloadMyreadingImages(context.Background(), nil, []string{rawURL}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
		if n != 1 || err != nil || requests != 1 {
			t.Fatalf("attempt %d: pages=%d requests=%d error=%v", attempt, n, requests, err)
		}
	}
	got, err := os.ReadFile(imagePath)
	if err != nil || !bytes.Equal(got, base) {
		t.Fatalf("invalid legacy image not repaired: %v", err)
	}
	if rec, ok := loadMyreadingPageRecord(marker, 0); !ok || rec.Validation != myreadingImageValidationVersion {
		t.Fatalf("validation version not recorded: %+v", rec)
	}
}
