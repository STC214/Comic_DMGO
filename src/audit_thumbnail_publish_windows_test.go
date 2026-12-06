package main

import (
	"bytes"
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestThumbnailRetainsPreviousFileWhenPublishIsBlocked(t *testing.T) {
	dir := t.TempDir()
	makeSource := func(name string, fill color.RGBA) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, auditPagePNG(t, fill), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	original := makeSource("red.png", color.RGBA{R: 255, A: 255})
	replacement := makeSource("blue.png", color.RGBA{B: 255, A: 255})
	path := filepath.Join(dir, "cover.jpg")
	if err := convertImageToThumbnailJPG(original, path, 64, 64); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// A preview reader can allow ordinary writes while withholding rename/delete sharing.
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	publishErr := convertImageToThumbnailJPG(replacement, path, 64, 64)
	_ = windows.CloseHandle(h)
	after, err := os.ReadFile(path)
	if publishErr == nil || err != nil || !bytes.Equal(before, after) {
		t.Errorf("blocked replacement changed the previous thumbnail: publish=%v read=%v unchanged=%t", publishErr, err, bytes.Equal(before, after))
	}
	if err := convertImageToThumbnailJPG(replacement, path, 64, 64); err != nil {
		t.Fatalf("replacement did not succeed after the preview closed: %v", err)
	}
	updated, err := os.ReadFile(path)
	if err != nil || bytes.Equal(before, updated) {
		t.Fatalf("updated thumbnail not visible: %v", err)
	}
	staged, err := filepath.Glob(filepath.Join(dir, ".thumbnail-*.tmp"))
	if err != nil || len(staged) != 0 {
		t.Fatalf("temporary thumbnail files remained: %v, %v", staged, err)
	}
}

func TestRelativeThumbnailPrefersSelectedProjectRoot(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "src")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "go.mod"), []byte("module selected-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	relative := filepath.Join("runtime", "thumb", "myreadingmanga", "task-5.jpg")
	expected, other := filepath.Join(root, relative), filepath.Join(cwd, relative)
	for _, path := range []string{expected, other} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(path), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got := resolveTaskAssetPath(relative); got != expected {
		t.Fatalf("project-root-relative thumbnail was shadowed: got %q, want %q", got, expected)
	}
}

func TestRelativeWorkerCoverSourceUsesWorkerDirectory(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "src")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "go.mod"), []byte("module cover-source-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	rel := filepath.Join("download", "book", "0001.png")
	expected := filepath.Join(root, rel)
	decoy := filepath.Join(cwd, rel)
	standalone := filepath.Join(cwd, "only-in-ui-cwd.png")
	output := filepath.Join(root, "output")
	write := func(path string, fill color.RGBA) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, auditPagePNG(t, fill), 0600); err != nil {
			t.Fatal(err)
		}
	}
	red := color.RGBA{R: 255, A: 255}
	blue := color.RGBA{B: 255, A: 255}
	write(expected, red)
	write(decoy, blue)
	write(standalone, blue)
	write(filepath.Join(output, "0001.png"), red)
	if got := firstDownloadedFilePath(map[string]any{"files": []string{rel}}); got != expected {
		t.Errorf("worker-relative cover picked %q, want %q", got, expected)
	}
	for i, reported := range []string{rel, filepath.Base(standalone)} {
		cover, err := buildTaskThumbnailFromResult(i+1, "worker-cover-fixture", "Local fixture", output, map[string]any{"files": []string{reported}})
		if err != nil {
			t.Fatal(err)
		}
		img, err := decodeStaticThumbnailImage(cover)
		if err != nil {
			t.Fatal(err)
		}
		r, _, b, _ := img.At(img.Bounds().Min.X, img.Bounds().Min.Y).RGBA()
		if r <= b {
			t.Errorf("cover for %q came from UI working directory: red=%d blue=%d", reported, r, b)
		}
	}
}
