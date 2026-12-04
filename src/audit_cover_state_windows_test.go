//go:build windows && !legacyui

package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fyne.io/fyne/v2/test"
)

func TestCardCoverFollowsCurrentBytesAtSamePath(t *testing.T) {
	app := test.NewApp()
	t.Cleanup(app.Quit)
	path := filepath.Join(t.TempDir(), "cover.png")
	write := func(data []byte, revision int64) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000000+revision, 0)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	encode := func(pixel color.RGBA) []byte {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, 4, 4))
		img.SetRGBA(0, 0, pixel)
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.NoCompression}
		if err := enc.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	red := encode(color.RGBA{R: 255, A: 255})
	blue := encode(color.RGBA{B: 255, A: 255})
	write(red, 1)
	ui := &fyneUI{
		rowTaskIDs: []int{1},
		snapshot:   AppState{Tasks: []*Task{{ID: 1, State: TaskDone, ThumbnailPath: path}}},
	}
	card := newTaskCardItem(ui)
	card.setRow(0)
	renderer := card.CreateRenderer()
	defer renderer.Destroy()
	expect := func(want color.Color) {
		t.Helper()
		card.refreshContent()
		if card.thumbImage.Visible() != (want != nil) || card.thumbText.Visible() != (want == nil) {
			t.Fatal("wrong cover or placeholder visibility")
		}
		if want != nil {
			if card.thumbImage.Image == nil {
				t.Fatal("cover was not decoded")
			}
			actual := color.RGBAModel.Convert(card.thumbImage.Image.At(0, 0))
			if actual != want {
				t.Fatalf("cover color=%v want %v", actual, want)
			}
		}
	}
	expect(color.RGBA{R: 255, A: 255})
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	write(blue, 1)
	replacement, err := os.Stat(path)
	if err != nil || original.Size() != replacement.Size() || !original.ModTime().Equal(replacement.ModTime()) {
		t.Fatalf("replacement must preserve size and timestamp: %v", err)
	}
	expect(color.RGBA{B: 255, A: 255})
	write(red, 1)
	expect(color.RGBA{R: 255, A: 255})
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	expect(nil)
	write([]byte("not an image"), 3)
	expect(nil)
	write(red, 4)
	expect(color.RGBA{R: 255, A: 255})
}
