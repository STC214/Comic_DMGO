//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const chromiumProbeFixtureEnv = "COMIC_TEST_CHROMIUM_VERSION_PROBE"

func init() {
	if len(os.Args) != 2 || os.Args[1] != "--version" {
		return
	}
	switch os.Getenv(chromiumProbeFixtureEnv) {
	case "success":
		os.Exit(0)
	case "nonzero":
		os.Exit(7)
	case "slow":
		marker := os.Getenv("COMIC_TEST_CHROMIUM_PROBE_PID_FILE")
		if err := os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			os.Exit(2)
		}
		time.Sleep(15 * time.Second)
		os.Exit(3) // The test must observe cancellation, not a natural exit.
	}
}

func TestChromiumVersionProbeExitStatus(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("success", func(t *testing.T) {
		t.Setenv(chromiumProbeFixtureEnv, "success")
		if err := verifyChromiumExecutable(exe); err != nil {
			t.Fatalf("exit 0: %v", err)
		}
	})
	t.Run("failure", func(t *testing.T) {
		t.Setenv(chromiumProbeFixtureEnv, "nonzero")
		err := verifyChromiumExecutable(exe)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 7 || !strings.Contains(err.Error(), "chromium verification failed") {
			t.Fatalf("exit 7: %v", err)
		}
	})
}

func TestChromiumVersionProbeTimeoutWaitsForExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "pid")
	t.Setenv(chromiumProbeFixtureEnv, "slow")
	t.Setenv("COMIC_TEST_CHROMIUM_PROBE_PID_FILE", marker)
	const timeout = 4 * time.Second
	done := make(chan struct{})
	start := time.Now()
	var probeErr error
	go func() {
		probeErr = verifyChromiumExecutableWithin(exe, timeout)
		close(done)
	}()
	defer func() {
		select {
		case <-done:
		case <-time.After(16 * time.Second):
			t.Error("probe goroutine did not terminate")
		}
	}()

	// Open a handle before cancellation, so the check refers to this exact
	// process even if Windows releases its PID after the exit.
	var process windows.Handle
	for process == 0 {
		raw, _ := os.ReadFile(marker)
		if pid, err := strconv.ParseUint(string(raw), 10, 32); err == nil {
			process, err = windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
			if err != nil {
				t.Fatalf("open fixture process: %v", err)
			}
			break
		}
		select {
		case <-done:
			t.Fatalf("probe returned before fixture process announced its PID: %v", probeErr)
		case <-time.After(15 * time.Millisecond):
		}
	}
	defer windows.CloseHandle(process)
	select {
	case <-done:
	case <-time.After(timeout + 2*time.Second):
		t.Fatal("probe did not return within its time budget")
	}
	if probeErr == nil || probeErr.Error() != "chromium verification timed out" {
		t.Fatalf("timeout result: %v", probeErr)
	}
	if status, err := windows.WaitForSingleObject(process, 0); err != nil || status != windows.WAIT_OBJECT_0 {
		t.Fatalf("probe returned before its child exited: status=%d err=%v", status, err)
	}
	t.Logf("timeout returned after %s; child already signaled exit", time.Since(start))
}
