package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	playwright "github.com/mxschmitt/playwright-go"
)

func cancellationFixtureBrowser(t *testing.T, url string) *playwrightMyreadingBrowser {
	t.Helper()
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires Chromium and MYREADING_BROWSER_SMOKE=1")
	}
	raw, err := newPlaywrightMyreadingBrowser(bin, t.TempDir(), true, "")
	if err != nil {
		t.Fatal(err)
	}
	b := raw.(*playwrightMyreadingBrowser)
	t.Cleanup(b.Close)
	if _, err := b.page.Goto(url); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPlaywrightCurrentSnapshotCancelsWhileRendererBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!doctype html><title>Local fixture</title><script>
const original = document.querySelector.bind(document);
let slow = true;
document.querySelector = function(selector) {
  if (slow) {
    slow = false;
    console.log('fixture-snapshot-entered');
    const until = performance.now() + 4200;
    while (performance.now() < until) {}
  }
  return original(selector);
};
</script><h1>Reader test</h1>`)
	}))
	t.Cleanup(srv.Close)
	b := cancellationFixtureBrowser(t, srv.URL)
	started := make(chan struct{}, 1)
	b.page.OnConsole(func(msg playwright.ConsoleMessage) {
		if msg.Text() == "fixture-snapshot-entered" {
			select {
			case started <- struct{}{}:
			default:
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := b.CurrentSnapshot(ctx)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(8 * time.Second):
		t.Fatal("the snapshot did not reach the fixture renderer")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled snapshot returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("snapshot remained blocked after cancellation")
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("snapshot did not return after the fixture released the renderer")
		}
	}
}

func TestPlaywrightResourceCancelsWhileResponsePending(t *testing.T) {
	png := testPNGBytes(t)
	first := make(chan struct{}, 1)
	gate := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	defer release()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/image.png" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<!doctype html><title>Local fixture</title>")
			return
		}
		select {
		case first <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case <-gate:
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	t.Cleanup(srv.Close)
	b := cancellationFixtureBrowser(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := b.Resource(ctx, srv.URL+"/image.png", nil)
		done <- err
	}()
	select {
	case <-first:
	case <-time.After(8 * time.Second):
		t.Fatal("image request did not reach the fixture")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled resource returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("resource remained blocked waiting for a response after cancellation")
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("resource did not return after the fixture released the response")
		}
	}
}
