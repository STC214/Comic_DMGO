package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func fixtureWebPChunk(kind string, body []byte) []byte {
	chunk := make([]byte, 8+len(body)+len(body)%2)
	copy(chunk, kind)
	binary.LittleEndian.PutUint32(chunk[4:], uint32(len(body)))
	copy(chunk[8:], body)
	return chunk
}

func fixtureAnimatedWebP(t *testing.T) []byte {
	t.Helper()
	still, err := os.ReadFile(filepath.Join("..", "tests", "fixtures", "imageconvert", "sample.webp"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(still))
	if err != nil {
		t.Fatal(err)
	}
	put24 := func(dst []byte, n int) { dst[0], dst[1], dst[2] = byte(n), byte(n>>8), byte(n>>16) }
	vp8x := make([]byte, 10)
	vp8x[0] = 2
	put24(vp8x[4:], cfg.Width-1)
	put24(vp8x[7:], cfg.Height-1)
	frame := make([]byte, 16, 16+len(still)-12)
	put24(frame[6:], cfg.Width-1)
	put24(frame[9:], cfg.Height-1)
	put24(frame[12:], 100)
	frame = append(frame, still[12:]...)
	data := []byte("RIFF\x00\x00\x00\x00WEBP")
	data = append(data, fixtureWebPChunk("VP8X", vp8x)...)
	data = append(data, fixtureWebPChunk("ANIM", make([]byte, 6))...)
	data = append(data, fixtureWebPChunk("ANMF", frame)...)
	data = append(data, fixtureWebPChunk("ANMF", frame)...)
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	return data
}

type fixtureWebPBrowser struct {
	fakeMyreadingBrowser
	image []byte
}

func (b *fixtureWebPBrowser) Resource(context.Context, string, func(int64)) ([]byte, string, error) {
	return b.image, "image/webp", nil
}

func TestBrowserAnimatedWebPIsSavedBeforeHTTPFallback(t *testing.T) {
	data := fixtureAnimatedWebP(t)
	var fallback atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fallback.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	out := t.TempDir()
	n, _, err := downloadMyreadingImages(context.Background(), &fixtureWebPBrowser{image: data}, []string{srv.URL + "/page.webp"}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
	if n != 1 || err != nil || fallback.Load() != 0 {
		t.Fatalf("pages=%d fallback=%d err=%v", n, fallback.Load(), err)
	}
	f, err := os.ReadFile(filepath.Join(out, "0001.webp"))
	if err != nil || !bytes.Equal(f, data) {
		t.Fatalf("animation not preserved: %v", err)
	}
}

func TestAnimatedWebPValidatesLaterFrames(t *testing.T) {
	good := fixtureAnimatedWebP(t)
	if err := validateMyreadingWebPAnimation(good); err != nil {
		t.Fatal(err)
	}
	last := bytes.LastIndex(good, []byte("ANMF"))
	if last < 0 {
		t.Fatal("missing fixture frame")
	}
	outside := bytes.Clone(good)
	outside[last+8] = 255
	badBits := bytes.Clone(good)
	badBits[last+8+16+8] = 0 // invalidate the second frame's VP8L signature
	for name, data := range map[string][]byte{"truncated": good[:len(good)-1], "outside canvas": outside, "invalid second bitstream": badBits} {
		t.Run(name, func(t *testing.T) {
			if err := validateMyreadingWebPAnimation(data); err == nil {
				t.Fatal("accepted invalid animation")
			}
		})
	}
}

func TestBrowserFailureAndHTTPDenialRemainVisible(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	n, _, err := downloadMyreadingImages(context.Background(), &fixtureWebPBrowser{image: []byte("invalid image")}, []string{srv.URL + "/page.webp"}, srv.URL, t.TempDir(), nil, 3, func(int, int, int64, int64) {}, nil)
	if n != 0 || err == nil || !strings.Contains(err.Error(), "decode image") || !strings.Contains(err.Error(), "HTTP 403") || requests.Load() != 1 {
		t.Fatalf("pages=%d denial requests=%d err=%v", n, requests.Load(), err)
	}
}
