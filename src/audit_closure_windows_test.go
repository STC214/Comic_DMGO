//go:build windows

package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type emptyLaterReader struct {
	fakeMyreadingBrowser
	visits []string
}

func (b *emptyLaterReader) Snapshot(_ context.Context, target string) (myreadingSnapshot, error) {
	b.visits = append(b.visits, target)
	if len(b.visits) == 1 {
		return myreadingSnapshot{URL: target, Title: "Reader fixture", Images: []string{b.imageURL}, NextURLs: []string{"https://myreadingmanga.info/empty-later/2/"}}, nil
	}
	return myreadingSnapshot{URL: target, Title: "Empty reader fixture"}, nil
}

func TestClosureEmptyLaterPageDoesNotFinish(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("MYREADING_ENGINE", "rod")
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	if err := os.WriteFile("config.json", []byte(`{"maxPages":4,"requestDelayMs":0}`), 0600); err != nil {
		t.Fatal(err)
	}
	oldFactory, oldBrowserPath := createMyreadingBrowser, currentChromiumPath()
	defer func() { createMyreadingBrowser = oldFactory; setChromiumPath(oldBrowserPath) }()
	bin := filepath.Join(root, "chromium.exe")
	if err := os.WriteFile(bin, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	setChromiumPath(bin)
	b := &emptyLaterReader{fakeMyreadingBrowser: fakeMyreadingBrowser{imageURL: srv.URL + "/first.png"}}
	createMyreadingBrowser = func(string, string, string, bool, string) (myreadingBrowser, error) { return b, nil }
	manager := NewManager()
	task := manager.AddTask("https://myreadingmanga.info/empty-later/", "", root, false, false)
	manager.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "fresh-system-audit", daemonPrefix: "fresh-system-audit"})
	got, _ := manager.taskCopy(task.ID)
	if got.State != TaskError || len(b.visits) != 2 || !strings.Contains(got.Detail, "page 2 has no images") || got.OutputDir != "" {
		t.Fatalf("unexpected task result: state=%s visits=%v detail=%s", got.State, b.visits, got.Detail)
	}
	t.Logf("both reader URLs visited; empty reader ended with status=%s detail=%q", got.State, got.Detail)
}

func TestClosureBrokenMarkerRecovery(t *testing.T) {
	png := testPNGBytes(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	out := t.TempDir()
	download := func() (int, error) {
		n, _, err := downloadMyreadingImages(context.Background(), nil, []string{srv.URL + "/page.png"}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
		return n, err
	}
	if n, err := download(); n != 1 || err != nil {
		t.Fatalf("fixture initial download: %d %v", n, err)
	}
	marker := filepath.Join(out, ".comic-pages", "0001.json")
	bad := []byte(`{"Source":`)
	if err := os.WriteFile(marker, bad, 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(out, "0001.png")
	oldTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(file, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if n, err := download(); n != 1 || err != nil {
		t.Fatalf("repair: %d %v", n, err)
	}
	info, err := os.Stat(file)
	if err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("image was rewritten: %v %v", info, err)
	}
	if record, ok := loadMyreadingPageRecord(marker, 0); !ok || record.Digest == "" {
		t.Fatalf("record not recovered: %+v", record)
	}
	leftover, _ := filepath.Glob(filepath.Join(out, ".download-page-*"))
	if len(leftover) > 0 {
		t.Fatalf("staging leak: %v", leftover)
	}
	if err := os.WriteFile(marker, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("unmanaged content"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := download(); n != 0 || err == nil || !strings.Contains(err.Error(), "unmanaged image") {
		t.Fatalf("unsafe replacement: %d %v", n, err)
	}
	image, err := os.ReadFile(file)
	if err != nil || string(image) != "unmanaged content" {
		t.Fatalf("unmanaged image changed: %v", err)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || !bytes.Equal(raw, bad) {
		t.Fatalf("unmanaged marker changed: %v", err)
	}
}

func TestClosureImageURLRefreshKeepsOutput(t *testing.T) {
	png := testPNGBytes(t)
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	task := Task{ID: 42, URL: "https://myreadingmanga.info/refresh-fixture/"}
	root := t.TempDir()
	var paths []string
	for _, token := range []string{"first", "second", "second"} {
		images := []string{srv.URL + "/page.png?token=" + token}
		out := mustReserveMyreadingOutput(t, root, "Fixture", task, images)
		paths = append(paths, out)
		if n, _, err := downloadMyreadingImages(context.Background(), nil, images, task.URL, out, nil, 1, func(int, int, int64, int64) {}, nil); n != 1 || err != nil {
			t.Fatalf("download: %d %v", n, err)
		}
	}
	if paths[0] != paths[1] || paths[1] != paths[2] || requests != 2 {
		t.Fatalf("unexpected request/output identity: requests=%d paths=%v", requests, paths)
	}
	for _, out := range paths {
		got, err := os.ReadFile(filepath.Join(out, "0001.png"))
		if err != nil || !bytes.Equal(got, png) {
			t.Fatalf("duplicate copy missing: %v", err)
		}
	}
	if mustReserveMyreadingOutput(t, root, "Fixture", task, []string{srv.URL + "/page.png?page=1"}) == mustReserveMyreadingOutput(t, root, "Fixture", task, []string{srv.URL + "/page.png?page=2"}) {
		t.Fatal("content selectors were removed from directory identity")
	}
	t.Logf("token refresh revalidated once; unchanged full URL reused; requests=%d", requests)
}

func TestClosureRejectsIncompleteGIF(t *testing.T) {
	palette := color.Palette{color.Black, color.White}
	a := image.NewPaletted(image.Rect(0, 0, 2, 2), palette)
	b := image.NewPaletted(image.Rect(0, 0, 2, 2), palette)
	b.SetColorIndex(0, 0, 1)
	var buffer bytes.Buffer
	if err := gif.EncodeAll(&buffer, &gif.GIF{Image: []*image.Paletted{a, b}, Delay: []int{1, 1}}); err != nil {
		t.Fatal(err)
	}
	full := buffer.Bytes()
	validPath := filepath.Join(t.TempDir(), "complete.gif")
	if err := os.WriteFile(validPath, full, 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateDownloadedImage(validPath, "image/gif"); err != nil {
		t.Fatalf("complete GIF: %v", err)
	}
	for length := len(full) - 2; length > len(full)/2; length-- {
		broken := full[:length]
		if _, err := gif.Decode(bytes.NewReader(broken)); err != nil {
			continue
		}
		if _, err := gif.DecodeAll(bytes.NewReader(broken)); err == nil {
			continue
		}
		path := filepath.Join(t.TempDir(), "truncated.gif")
		if err := os.WriteFile(path, broken, 0600); err != nil {
			t.Fatal(err)
		}
		if err := validateDownloadedImage(path, "image/gif"); err == nil {
			t.Fatal("truncated GIF passed validation")
		}
		t.Logf("validator rejected %d of %d bytes; first frame decodes, full GIF stream fails", length, len(full))
		return
	}
	t.Fatal("did not produce a truncated GIF after its first frame")
}

func TestClosureStartupTimeoutLeavesRetryableState(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("MYREADING_ENGINE", "rod")
	if err := os.WriteFile("config.json", []byte(`{"maxPages":1,"pageTimeoutSeconds":10}`), 0600); err != nil {
		t.Fatal(err)
	}
	oldFactory, oldPath := createMyreadingBrowser, currentChromiumPath()
	t.Cleanup(func() { createMyreadingBrowser = oldFactory; setChromiumPath(oldPath) })
	bin := filepath.Join(root, "chromium.exe")
	if err := os.WriteFile(bin, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	setChromiumPath(bin)
	b := &fakeMyreadingBrowser{}
	createMyreadingBrowser = func(string, string, string, bool, string) (myreadingBrowser, error) {
		time.Sleep(10100 * time.Millisecond)
		return b, nil
	}
	m := NewManager()
	task := m.AddTask("https://myreadingmanga.info/timeout-fixture/", "", root, false, false)
	m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "closure-timeout-fixture", daemonPrefix: "closure-timeout-fixture"})
	got, _ := m.taskCopy(task.ID)
	if got.State != TaskError || !strings.Contains(got.Detail, "timed out") || !b.closed {
		t.Fatalf("expected retryable timeout and closed browser; state=%s detail=%q closed=%v", got.State, got.Detail, b.closed)
	}
}
