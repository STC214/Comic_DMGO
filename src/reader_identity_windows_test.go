package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReaderIdentity(t *testing.T) {
	const work = "https://myreadingmanga.info/reader-identity/"
	const first = "/page.png?image=1"
	const second = "/page.png?image=2"
	const third = "/page.png?image=3"
	page := func(url, next string, images ...string) myreadingSnapshot {
		return myreadingSnapshot{URL: url, Title: "Reader identity", Images: images, NextURLs: []string{next}}
	}
	multipleNext := page(work+"2/", work+"2/", second)
	multipleNext.NextURLs = append(multipleNext.NextURLs, work+"#top", work+"3/")
	for _, tc := range []struct {
		name         string
		pages        []myreadingSnapshot
		wantRequests []string
		wantError    string
	}{
		{"other work after navigation", []myreadingSnapshot{
			page(work, work+"2/", first),
			page("https://myreadingmanga.info/other-work/", "", second),
		}, nil, "left the requested comic"},
		{"nonreader subpath after navigation", []myreadingSnapshot{
			page(work, work+"2/", first), page(work+"unrelated/", "", second),
		}, nil, "left the requested comic"},
		{"same host different port after navigation", []myreadingSnapshot{
			page(work, work+"2/", first),
			page("https://myreadingmanga.info:8443/reader-identity/2/", "", second),
		}, nil, "left the requested comic"},
		{"same host different port next link", []myreadingSnapshot{
			page(work, "https://myreadingmanga.info:8443/reader-identity/2/", first),
		}, []string{first}, ""},
		{"HTTPS reader ignores HTTP next link", []myreadingSnapshot{
			page(work, "http://myreadingmanga.info/reader-identity/2/", first),
		}, []string{first}, ""},
		{"missing final address", []myreadingSnapshot{page("", "", first)}, nil, "left the requested comic"},
		{"canonical redirect and final anchor", []myreadingSnapshot{
			page(work, work+"2/", first),
			page(work+"page/2/", work+"page/2/#top", second),
		}, []string{first, second}, ""},
		{"last page anchor", []myreadingSnapshot{page(work, work+"#top", first)}, []string{first}, ""},
		{"fragment on genuine next page", []myreadingSnapshot{
			page(work, work+"2/#reader", first), page(work+"2/#reader", "", second),
		}, []string{first, second}, ""},
		{"real pagination cycle", []myreadingSnapshot{
			page(work, work+"2/", first), page(work+"2/", work+"#top", second),
		}, nil, "repeated a page"},
		{"stale next links before a genuine next page", []myreadingSnapshot{
			page(work, work+"2/", first), multipleNext, page(work+"3/", "", third),
		}, []string{first, second, third}, ""},
		{"redirect loop to previously visited page", []myreadingSnapshot{
			page(work, work+"2/", first), page(work, "", second),
		}, nil, "repeated a page"},
		{"image fragments only", []myreadingSnapshot{
			page(work, "", first+"#view1", first+"#view2", second+"#view3"),
		}, []string{first, second}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			png := testPNGBytes(t)
			requests := make(chan string, 8)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.URL.RequestURI()
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(png)
			}))
			defer srv.Close()
			visits := 0
			root := flowFixSetup(t, `{"maxPages":3,"requestDelayMs":0}`, func() myreadingBrowser {
				return &flowFixBrowser{snapshot: func(context.Context) (myreadingSnapshot, error) {
					if visits >= len(tc.pages) {
						t.Errorf("unexpected navigation after %d visits", visits)
						return myreadingSnapshot{}, nil
					}
					snap := tc.pages[visits]
					visits++
					snap.Images = append([]string(nil), snap.Images...)
					for i := range snap.Images {
						snap.Images[i] = srv.URL + snap.Images[i]
					}
					return snap, nil
				}}
			})
			m := NewManager()
			task := m.AddTask(work, "", root, false, false)
			m.runGoMyreadingTask(task.ID, *task, siteAdapter{name: "identity-fixture", daemonPrefix: "identity-fixture"})
			got, _ := m.taskCopy(task.ID)
			if tc.wantError != "" {
				if got.State != TaskError || !strings.Contains(got.Detail, tc.wantError) || got.OutputDir != "" {
					t.Errorf("expected %q with no output, got %s (%s), output=%q", tc.wantError, got.State, got.Detail, got.OutputDir)
				}
			} else if got.State != TaskDone {
				t.Errorf("expected completed task, got %s (%s)", got.State, got.Detail)
			} else if pages, err := filepath.Glob(filepath.Join(got.OutputDir, "*.png")); err != nil || len(pages) != len(tc.wantRequests) {
				t.Errorf("numbered pages = %v, error = %v", pages, err)
			} else {
				for _, path := range pages {
					if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, png) {
						t.Errorf("wrong image contents in %s: %v", path, err)
					}
				}
			}
			var actual []string
			for len(requests) > 0 {
				actual = append(actual, <-requests)
			}
			if !reflect.DeepEqual(actual, tc.wantRequests) {
				t.Errorf("HTTP requests = %v, want %v", actual, tc.wantRequests)
			}
		})
	}
}
