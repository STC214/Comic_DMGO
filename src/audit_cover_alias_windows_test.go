package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestAdoptedLegacyJPEGCanSupplyTaskCover(t *testing.T) {
	t.Chdir(t.TempDir())
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.SetRGBA(0, 0, color.RGBA{R: 255, A: 255})
	var payload bytes.Buffer
	if err := jpeg.Encode(&payload, img, nil); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(payload.Bytes())
	}))
	defer srv.Close()
	out := t.TempDir()
	old := filepath.Join(out, "0001.jfif")
	if err := os.WriteFile(old, payload.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		n, _, err := downloadMyreadingImages(context.Background(), nil, []string{srv.URL + "/page"}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
		if err != nil || n != 1 || requests.Load() != 1 {
			t.Fatalf("pages=%d fetches=%d err=%v", n, requests.Load(), err)
		}
	}
	if got := firstImageFileInDir(out); got != old {
		t.Fatalf("thumbnail source %q, want %q", got, old)
	}
	cover, err := buildTaskThumbnailFromResult(1, "legacy-alias-fix", "Fixture", out, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeStaticThumbnailImage(cover); err != nil {
		t.Fatalf("cover image invalid: %v", err)
	}
	if got, err := os.ReadFile(old); err != nil || !bytes.Equal(got, payload.Bytes()) {
		t.Fatalf("original changed: %v", err)
	}
}
