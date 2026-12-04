package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestChromiumResolverSkipsDirectoryNamedLikeExecutable(t *testing.T) {
	root := t.TempDir()
	decoy := filepath.Join(root, "chrome.exe")
	if err := os.Mkdir(decoy, 0700); err != nil {
		t.Fatal(err)
	}
	if got := resolveChromiumExecutablePath(root); got != "" {
		t.Fatalf("directory accepted as executable: %q", got)
	}
	if got := resolveChromiumExecutablePath(decoy); got != "" {
		t.Fatalf("directory accepted on direct selection: %q", got)
	}
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "chrome.exe")
	if err := os.WriteFile(file, []byte("path fixture; not executed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := resolveChromiumExecutablePath(root); got != file {
		t.Fatalf("selected %q, want %q", got, file)
	}
	if got := resolveChromiumExecutablePath(file); got != file {
		t.Fatalf("direct selection changed: %q", got)
	}
	other := filepath.Join(root, "msedge.EXE")
	if err := os.WriteFile(other, []byte("path fixture; not executed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := resolveChromiumExecutablePath(other); got != other {
		t.Fatalf("alternate direct selection changed: %q", got)
	}
}

func TestBundledChromiumPathRequiresRegularFile(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(root, "runtime", "chromium")
	if err := os.MkdirAll(filepath.Join(dir, "chrome.exe"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := bundledChromiumPath(); got != "" {
		t.Fatalf("bundled selector accepted directory: %q", got)
	}
	fallback := filepath.Join(dir, "chrome")
	if err := os.WriteFile(fallback, []byte("path fixture; not executed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := bundledChromiumPath(); got != fallback {
		t.Fatalf("bundled selector returned %q, want %q", got, fallback)
	}
}
