package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestBrowserProfileCleanupStillAttemptsFirstStopAfterScanBudget(t *testing.T) {
	// Shadow CIM and Stop-Process in a dedicated PowerShell session. No
	// real processes are inspected or stopped by this timing test.
	const fixture = `
$script:stopped = $false
function Get-CimInstance {
  param($ClassName, $Filter)
  if (!$script:stopped -or $env:COMIC_TEST_STILL_RUNNING -eq '1') {
    [pscustomobject]@{ ProcessId = 701; CommandLine = ('chrome.exe --user-data-dir="' + $env:COMIC_PROFILE_PATH + '"') }
  }
  [pscustomobject]@{ ProcessId = 7101; CommandLine = ('chrome.exe --user-data-dir="' + $env:COMIC_PROFILE_PATH + '-sibling"') }
}
function Stop-Process {
  param($Id, [switch]$Force)
  Write-Output ("stop " + $Id)
  $script:stopped = $true
}
`
	// Expire the soft budget before the first scan returns; keep the actual
	// production decision order and profile filter.
	script := strings.Replace(browserProfileCleanupScript, "$clock.Elapsed.TotalSeconds -ge 16", "$clock.Elapsed.TotalSeconds -ge 0", 1)
	if script == browserProfileCleanupScript {
		t.Fatal("could not inject elapsed soft budget")
	}
	for _, tc := range []struct {
		name, stillRunning string
		exit               int
	}{
		{"cleared after first stop", "0", 0},
		{"still present after first stop", "1", 23},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", fixture+script)
			cmd.SysProcAttr = hiddenSysProcAttr()
			cmd.Env = append(os.Environ(), "COMIC_PROFILE_PATH="+t.TempDir(), "COMIC_PROFILE_CHILDREN=false", "COMIC_TEST_STILL_RUNNING="+tc.stillRunning)
			output, err := cmd.CombinedOutput()
			exit := 0
			if err != nil {
				var processErr *exec.ExitError
				if !errors.As(err, &processErr) {
					t.Fatal(err)
				}
				exit = processErr.ExitCode()
			}
			if exit != tc.exit || strings.TrimSpace(string(output)) != "stop 701" {
				t.Fatalf("cleanup exit=%d, output=%q; want exit=%d and one stop of the owned process", exit, output, tc.exit)
			}
		})
	}
}

func TestPlaywrightCloseLetsOwnedChromiumExitNormally(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires Chromium and MYREADING_BROWSER_SMOKE=1")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<!doctype html><title>Local shutdown fixture</title>"))
	}))
	defer server.Close()
	browser, err := newPlaywrightMyreadingBrowser(bin, t.TempDir(), true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	b := browser.(*playwrightMyreadingBrowser)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := b.Snapshot(ctx, server.URL); err != nil {
		t.Fatal(err)
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(b.process.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	b.Close()
	if status, err := windows.WaitForSingleObject(h, 3000); err != nil || status != uint32(windows.WAIT_OBJECT_0) {
		t.Fatalf("Chromium was still running after Close: status=%d error=%v", status, err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil || code != 0 {
		t.Fatalf("Chromium did not exit normally: exit=%#x error=%v", code, err)
	}
}

func TestTaskCleanupReleasesNestedChromiumWithoutTouchingSibling(t *testing.T) {
	bin := os.Getenv("MYREADING_BROWSER_BIN")
	if bin == "" || os.Getenv("MYREADING_BROWSER_SMOKE") != "1" {
		t.Skip("requires Chromium and MYREADING_BROWSER_SMOKE=1")
	}
	root := t.TempDir()
	t.Chdir(root)
	if err := os.Mkdir("workers", 0700); err != nil {
		t.Fatal(err)
	}
	const worker = "cleanup fixture"
	const id = 7
	profile := taskBrowserProfileDir(worker, id, "playwright")
	sibling := taskBrowserProfileDir(worker, 71, "playwright")
	for _, path := range []string{profile, sibling} {
		relative, err := filepath.Rel(root, path)
		if err != nil || !filepath.IsLocal(relative) {
			t.Fatalf("profile not isolated: %q (%v)", path, err)
		}
	}
	live, err := startManualChromium(bin, profile, true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	other, err := startManualChromium(bin, sibling, true, "")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	if err := cleanupTaskBrowserProfiles(id, worker); err != nil {
		t.Errorf("cleanup left the app-owned Chromium profile open: %v", err)
	}
	select {
	case <-live.exit:
	case <-time.After(3 * time.Second):
		t.Error("cleanup returned while nested Chromium still owned the profile")
	}
	if _, err := os.Stat(taskBrowserProfileRoot(worker, id)); !os.IsNotExist(err) {
		t.Errorf("task profile root survived cleanup: %v", err)
	}
	select {
	case err := <-other.exit:
		t.Fatalf("cleanup touched the sibling Chromium: %v", err)
	default:
	}
}
