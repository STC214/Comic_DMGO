package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func TestRodImageDiagnosticDistinguishesResponses(t *testing.T) {
	const target = "https://images.example.invalid/image.png?private=fixture"
	for _, tc := range []struct {
		name                        string
		requestID                   proto.NetworkRequestID
		status                      int
		hasRange, matched, accepted bool
		want                        string
	}{
		{"complete", "req", 200, false, true, true, "matchedResponses=1 status=200 contentRange=false"},
		{"partial", "req", 206, true, true, false, "matchedResponses=1 status=206 contentRange=true"},
		{"range with OK status", "req", 200, true, true, false, "matchedResponses=1 status=200 contentRange=true"},
		{"denied", "req", 403, false, true, false, "matchedResponses=1 status=403 contentRange=false"},
		{"different request", "other", 200, false, false, false, "unpairedURLResponses=1 unpairedStatus=200"},
		{"request event missing", "", 200, false, false, false, "unpairedURLResponses=1 unpairedStatus=200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &proto.NetworkResponse{URL: target, Status: tc.status, FromDiskCache: true}
			if tc.hasRange {
				response.Headers = proto.NetworkHeaders{"cOnTeNt-RaNgE": {}}
			}
			var diagnostic rodImageNetworkDiagnostic
			accepted, matched := diagnostic.observeResponse(tc.requestID, target, &proto.NetworkResponseReceived{RequestID: "req", Response: response})
			got := diagnostic.String()
			if accepted != tc.accepted || matched != tc.matched || !strings.Contains(got, tc.want) || strings.Contains(got, "private") {
				t.Fatalf("accepted=%t matched=%t diagnostic=%s", accepted, matched, got)
			}
		})
	}
}

func TestRodImageDiagnosticTraceKeepsFailureContext(t *testing.T) {
	const target = "https://images.example.invalid/image.png?private=fixture"
	d := rodImageNetworkDiagnostic{start: time.Now()}
	d.observeExtra(&proto.NetworkResponseReceivedExtraInfo{RequestID: "target", StatusCode: 403})
	d.observeExtra(&proto.NetworkResponseReceivedExtraInfo{RequestID: "other", StatusCode: 418})
	d.observeRequest(target, &proto.NetworkRequestWillBeSent{RequestID: "target", Request: &proto.NetworkRequest{URL: target}})
	d.observeRequest(target, &proto.NetworkRequestWillBeSent{
		RequestID: "target", Request: &proto.NetworkRequest{URL: "https://other.invalid/private"},
		RedirectResponse: &proto.NetworkResponse{Status: 302},
	})
	d.observeFailure(&proto.NetworkLoadingFailed{RequestID: "other", ErrorText: "net::ERR_TIMED_OUT"})
	for i := 0; i < 50; i++ {
		d.observeExtra(&proto.NetworkResponseReceivedExtraInfo{RequestID: "target", StatusCode: 200})
	}
	d.observeFailure(&proto.NetworkLoadingFailed{
		RequestID: "target", ErrorText: "net::ERR_ABORTED", Canceled: true, BlockedReason: "inspector",
		CorsErrorStatus: &proto.NetworkCorsErrorStatus{CorsError: "MissingAllowOriginHeader", FailedParameter: "private"},
	})
	got := strings.Join(d.trace, " ")
	for _, want := range []string{"wire-response-early", "status=403", "redirectStatus=302", "net::ERR_ABORTED", "canceled=true", "inspector", "MissingAllowOriginHeader"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q: %s", want, got)
		}
	}
	for _, unwanted := range []string{"private", "418", "ERR_TIMED_OUT"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected %q: %s", unwanted, got)
		}
	}
	if len(d.trace) != 32 || d.omitted == 0 {
		t.Fatalf("trace should be bounded: entries=%d omitted=%d", len(d.trace), d.omitted)
	}
	if got := rodImageNetError("net::ERR_FAILED https://private.invalid"); got != "unrecognized" {
		t.Fatalf("noncanonical error not redacted: %q", got)
	}
}

func TestRodImageDiagnosticRealBrowser(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" {
		t.Skip("set MYREADING_BROWSER_BIN to exercise Chromium against the loopback fixture")
	}
	gif, err := base64.StdEncoding.DecodeString("R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==")
	if err != nil {
		t.Fatal(err)
	}
	var retryCalls atomic.Int32
	firstCanceled := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/retry.gif":
			w.Header().Set("Cache-Control", "no-store")
			if retryCalls.Add(1) == 1 {
				select {
				case <-r.Context().Done():
					close(firstCanceled)
				case <-time.After(5 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Type", "image/gif")
			w.Write(gif)
		case "/partial.gif":
			w.Header().Set("Content-Type", "image/gif")
			w.Header().Set("Content-Range", "bytes 0-41/90")
			w.WriteHeader(http.StatusPartialContent)
			w.Write(gif)
		case "/ok.gif":
			w.Header().Set("Content-Type", "image/gif")
			w.Write(gif)
		case "/denied.gif":
			w.Header().Set("Set-Cookie", "diagnostic_cookie=private-fixture")
			w.WriteHeader(http.StatusForbidden)
		default:
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><body><img id="retry" data-fixture="/retry.gif">
				<script>
				const img = document.getElementById('retry');
				new MutationObserver((_, observer) => {
					observer.disconnect();
					img.src = new URL(img.dataset.fixture, location.href).href;
				}).observe(img, {attributeFilter:['loading']});
				</script></body></html>`))
		}
	}))
	defer srv.Close()
	browser, err := newRodMyreadingBrowser(bin, t.TempDir(), true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := browser.Snapshot(ctx, srv.URL); err != nil {
		t.Fatal(err)
	}
	if got, _, err := browser.Resource(ctx, srv.URL+"/ok.gif", nil); err != nil || !bytes.Equal(got, gif) {
		t.Fatalf("complete image: got %d bytes, err=%v", len(got), err)
	}
	// Mark the existing page element without putting it in the snapshot's
	// lazy-image loader. Its first load starts only inside Resource.
	rodBrowser := browser.(*rodMyreadingBrowser)
	if _, err := rodBrowser.page.Context(ctx).Eval(`(url) => document.getElementById('retry').setAttribute('data-src', url)`, srv.URL+"/retry.gif"); err != nil {
		t.Fatal(err)
	}
	if got, _, err := browser.Resource(ctx, srv.URL+"/retry.gif", nil); err != nil || !bytes.Equal(got, gif) {
		t.Fatalf("canceled then completed: got %d bytes, requests=%d, err=%v", len(got), retryCalls.Load(), err)
	}
	select {
	case <-firstCanceled:
	case <-ctx.Done():
		t.Fatal("fixture did not observe cancellation of the first request")
	}
	if retryCalls.Load() != 2 {
		t.Fatalf("retry requests=%d, want 2", retryCalls.Load())
	}
	if got, _, err := browser.Resource(ctx, srv.URL+"/partial.gif", nil); err == nil || len(got) != 0 {
		t.Fatalf("partial response accepted: got %d bytes, err=%v", len(got), err)
	}
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	_, _, err = browser.Resource(ctx, srv.URL+"/denied.gif?private-fixture", nil)
	log.SetOutput(old)
	got := output.String()
	if err == nil || !strings.Contains(got, "status=403") || !strings.Contains(got, "event=\"error\"") ||
		!strings.Contains(got, "myreading Rod image interception") || strings.Contains(got, "private-fixture") {
		t.Fatalf("403 diagnostics: err=%v log=%s", err, got)
	}
	t.Log("local Chromium: full GIF delivered, 403 classified and diagnostic URL/cookie omitted")
}
