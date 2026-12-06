package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type auditImageRoundTripper func(*http.Request) (*http.Response, error)

func (f auditImageRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHTTPFallbackDoesNotWaitAfterFinalTransportFailure(t *testing.T) {
	fixtureErr := errors.New("fixture connection was reset")
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	out := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var timer *time.Timer
	requests := 0
	http.DefaultTransport = auditImageRoundTripper(func(*http.Request) (*http.Response, error) {
		requests++
		timer = time.AfterFunc(100*time.Millisecond, cancel)
		return nil, fixtureErr
	})
	const address = "http://127.0.0.1/page.png"
	n, _, err := downloadMyreadingImages(ctx, nil, []string{address}, address, out, nil, 1, func(int, int, int64, int64) {
		t.Error("reported completed image without a response")
	}, nil)
	if timer != nil {
		timer.Stop()
	}
	if !errors.Is(err, fixtureErr) || n != 0 || requests != 1 {
		t.Fatalf("final transport error lost: pages=%d requests=%d err=%v", n, requests, err)
	}
	t.Logf("pages=%d requests=%d err=%v", n, requests, err)
}

func TestHTTPFallbackKeepsBackoffBetweenTransportAttempts(t *testing.T) {
	png := testPNGBytes(t)
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	requests := 0
	var first, second time.Time
	http.DefaultTransport = auditImageRoundTripper(func(*http.Request) (*http.Response, error) {
		requests++
		if requests == 1 {
			first = time.Now()
			return nil, errors.New("fixture transient connection error")
		}
		second = time.Now()
		return &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"image/png"}},
			ContentLength: int64(len(png)), Body: io.NopCloser(bytes.NewReader(png)),
		}, nil
	})
	const address = "http://127.0.0.1/page.png"
	n, _, err := downloadMyreadingImages(context.Background(), nil, []string{address}, address, t.TempDir(), nil, 2, func(int, int, int64, int64) {}, nil)
	if n != 1 || err != nil || requests != 2 || second.Sub(first) < 290*time.Millisecond {
		t.Fatalf("missing real retry or backoff: pages=%d requests=%d spacing=%v err=%v", n, requests, second.Sub(first), err)
	}
}

func TestHTTPFallbackWaitsForRetryAfter(t *testing.T) {
	png := testPNGBytes(t)
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var first atomic.Int64
			var count atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				now := time.Now().UnixNano()
				if first.CompareAndSwap(0, now) || now-first.Load() < int64(time.Second) {
					count.Add(1)
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(status)
					return
				}
				count.Add(1)
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(png)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			n, _, err := downloadMyreadingImages(ctx, nil, []string{srv.URL + "/page.png"}, srv.URL, t.TempDir(), nil, 2, func(int, int, int64, int64) {}, nil)
			if err != nil || n != 1 || count.Load() != 2 {
				t.Fatalf("early or missing retry: pages=%d requests=%d err=%v", n, count.Load(), err)
			}
		})
	}
}

func TestHTTPFallbackRetryWaitIsCancellable(t *testing.T) {
	var count atomic.Int32
	first := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := count.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		if n == 1 {
			close(first)
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, _, err := downloadMyreadingImages(ctx, nil, []string{srv.URL + "/page.png"}, srv.URL, out, nil, 3, func(int, int, int64, int64) {}, nil)
		done <- err
	}()
	select {
	case <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not receive first request")
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || count.Load() != 1 {
			t.Fatalf("retry did not stop through cancellation: requests=%d err=%v", count.Load(), err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not interrupt the retry wait")
	}
}

func TestHTTPFallbackDoesNotShortenLongRetryAfter(t *testing.T) {
	for _, retryAfter := range []string{"3600", "99999999999999999999999999999", "Sat, 31 Dec 2099 23:59:59 GMT"} {
		var count atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			count.Add(1)
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		n, _, err := downloadMyreadingImages(ctx, nil, []string{srv.URL + "/page.png"}, srv.URL, t.TempDir(), nil, 2, func(int, int, int64, int64) {}, nil)
		cancel()
		srv.Close()
		if n != 0 || count.Load() != 1 || err == nil || !strings.Contains(err.Error(), "retry later") {
			t.Errorf("long Retry-After %q: pages=%d requests=%d err=%v", retryAfter, n, count.Load(), err)
		}
	}
}

func TestHTTPFallbackUnderstandsRetryAfterDates(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		header string
		delay  time.Duration
	}{
		{now.Add(10 * time.Second).Format(http.TimeFormat), 10 * time.Second},
		{now.Add(-time.Minute).Format(http.TimeFormat), 0},
		{"invalid date", 600 * time.Millisecond},
		{"0", 0},
	} {
		if got, retry := myreadingRetryWait(tc.header, now, 2); !retry || got != tc.delay {
			t.Errorf("%q: got %v (retry=%t); want %v", tc.header, got, retry, tc.delay)
		}
	}
}
