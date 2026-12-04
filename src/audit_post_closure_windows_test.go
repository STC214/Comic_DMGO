//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRepairAfterAuditMissingProfileSourcePreservesLastGoodCopy(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "missing-profile")
	dst := filepath.Join(root, "verified-base")
	if err := os.Mkdir(dst, 0700); err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(dst, "fixture-data")
	if err := os.WriteFile(saved, []byte("last good data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cloneBrowserProfileTreeAtomic(src, dst); !os.IsNotExist(errors.Unwrap(err)) {
		t.Fatalf("expected missing source error, got %v", err)
	}
	if got, err := os.ReadFile(saved); err != nil || string(got) != "last good data" {
		t.Fatalf("previous profile was changed: %q %v", got, err)
	}
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	for _, failRollback := range []bool{false, true} {
		injected := errors.New("fixture cannot publish staged profile")
		err := replaceBrowserProfileTree(src, dst, func(from, to string) error {
			if filepath.Base(from) == "next" || (failRollback && filepath.Base(from) == "previous") {
				return injected
			}
			return os.Rename(from, to)
		})
		if !errors.Is(err, injected) {
			t.Fatalf("expected publication failure: %v", err)
		}
		if !failRollback {
			if got, err := os.ReadFile(saved); err != nil || string(got) != "last good data" {
				t.Fatalf("rollback: %q %v", got, err)
			}
		} else {
			backups, _ := filepath.Glob(filepath.Join(root, ".profile-swap-*", "previous", "fixture-data"))
			if len(backups) != 1 {
				t.Fatalf("backup lost after failed rollback: %v", backups)
			}
		}
	}
}

func TestRepairAfterAuditChangedImageExtensionKeepsOriginalFile(t *testing.T) {
	out := t.TempDir()
	png := testPNGBytes(t)
	var changed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if changed.Load() {
			w.Header().Set("Content-Type", "image/png")
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		_, _ = w.Write(png)
	}))
	defer srv.Close()
	fetch := func() {
		n, _, err := downloadMyreadingImages(context.Background(), nil, []string{srv.URL + "/image"}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil)
		if n != 1 || err != nil {
			t.Fatalf("download: %d, %v", n, err)
		}
	}
	fetch()
	// Simulate an unmanaged file previously named by a legacy build.
	if err := os.Rename(filepath.Join(out, "0001.png"), filepath.Join(out, "0001.jpg")); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(out, ".comic-pages", "0001.json")
	if err := os.WriteFile(marker, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	changed.Store(true)
	fetch()
	got, err := os.ReadFile(filepath.Join(out, "0001.jpg"))
	if err != nil || !bytes.Equal(got, png) {
		t.Fatalf("original image changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "0001.png")); !os.IsNotExist(err) {
		t.Fatalf("duplicate image: %v", err)
	}
	record, ok := loadMyreadingPageRecord(marker, 0)
	if !ok || record.Name != "0001.jpg" {
		t.Fatalf("current record: %+v", record)
	}
	if err := os.WriteFile(marker, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	conflict := filepath.Join(out, "0001.png")
	if err := os.WriteFile(conflict, []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := downloadMyreadingImages(context.Background(), nil, []string{srv.URL + "/image"}, srv.URL, out, nil, 1, func(int, int, int64, int64) {}, nil); err == nil {
		t.Fatal("ambiguous page was adopted")
	}
	if got, err := os.ReadFile(conflict); err != nil || string(got) != "unrelated" {
		t.Fatalf("unrelated file changed: %q %v", got, err)
	}
}

func TestRepairAfterAuditLockedBackupKeepsIntentForRetry(t *testing.T) {
	out := t.TempDir()
	records := filepath.Join(out, ".comic-pages")
	dir := filepath.Join(records, ".page-commit-fixture")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(out, "0001.png")
	marker := filepath.Join(records, "0001.json")
	staged := filepath.Join(out, "new.tmp")
	for path, data := range map[string]string{final: "old page", marker: "legacy record", staged: "new page"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	source := sha256.Sum256([]byte("local fixture"))
	if err := saveMyreadingPageIntent(dir, staged, out, marker, "0001.png", "0001.png", source); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "previous-image")
	for _, m := range [][2]string{{final, backup}, {marker, filepath.Join(dir, "previous.json")}, {staged, final}, {filepath.Join(dir, "new.json"), marker}} {
		if err := os.Rename(m[0], m[1]); err != nil {
			t.Fatal(err)
		}
	}
	path, err := windows.UTF16PtrFromString(backup)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = recoverMyreadingPageCommits(out, records)
	_ = windows.CloseHandle(handle)
	if err == nil {
		t.Fatal("recovery reported success with a locked backup")
	}
	if _, err := os.Stat(filepath.Join(dir, pageIntentFile)); err != nil {
		t.Fatalf("intent lost: %v", err)
	}
	if err := recoverMyreadingPageCommits(out, records); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("obsolete journal not cleaned: %v", err)
	}
	got, err := os.ReadFile(final)
	if err != nil || string(got) != "new page" {
		t.Fatalf("published image changed: %q %v", got, err)
	}

}
