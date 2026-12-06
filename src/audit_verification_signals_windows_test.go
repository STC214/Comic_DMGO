package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestReaderTextDoesNotOverrideVerificationSignals(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires Chromium and MYREADING_BROWSER_SMOKE=1")
	}
	const reader = `<h1>Reader test</h1><div class="entry-content"><img data-src="/page.png"></div>`
	markup := map[string]string{
		"/caption":   reader + `<p>In the story, the screen says “verify you are human”.</p>`,
		"/widget":    reader + `<iframe src="/weekly-challenge"></iframe>`,
		"/text-gate": `<p>Verification required. Checking your browser.</p>`,
		"/title":     `<title>Just a moment...</title><p>Please wait.</p>`,
		"/form":      reader + `<form id="challenge-form"><p>Verification required</p></form>`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<!doctype html>"+markup[r.URL.Path])
	}))
	defer srv.Close()
	for _, engine := range []string{"rod", "playwright"} {
		t.Run(engine, func(t *testing.T) {
			b, err := newMyreadingBrowser(engine, bin, t.TempDir(), true, "")
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, path := range []string{"/caption", "/widget", "/text-gate", "/title", "/form"} {
				snap, err := b.Snapshot(ctx, srv.URL+path)
				want := path != "/caption" && path != "/widget"
				if err != nil || snap.Verification != want {
					t.Errorf("%s: verification=%t, want %t, images=%d, err=%v", path, snap.Verification, want, len(snap.Images), err)
				}
				if !want && (len(snap.Images) != 1 || snap.Images[0] != srv.URL+"/page.png") {
					t.Errorf("%s: lost the reader image: %v", path, snap.Images)
				}
			}
		})
	}
}
