package main

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func mustReserveMyreadingOutput(t *testing.T, root, title string, task Task, images []string) string {
	t.Helper()
	dir, err := reserveMyreadingTaskOutputDir(root, title, task, images)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestMyreadingOutputUsesOnlyTitleAndPreservesOtherFiles(t *testing.T) {
	root := t.TempDir()
	title := "[Moonkun] The Final Exam [Eng]"
	task := Task{ID: 182, URL: "https://example.invalid/moonkun", CreatedAt: time.Now()}
	images := []string{"https://example.invalid/01.webp"}
	dir := mustReserveMyreadingOutput(t, root, title, task, images)
	if got := filepath.Base(dir); got != title {
		t.Fatalf("directory = %q, want %q", got, title)
	}
	foreign := filepath.Join(root, "Own Folder")
	if err := os.Mkdir(foreign, 0700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(foreign, "0001.png")
	if err := os.WriteFile(old, []byte("existing user file"), 0600); err != nil {
		t.Fatal(err)
	}
	task.ID++
	second := mustReserveMyreadingOutput(t, root, "Own Folder", task, images)
	if got := filepath.Base(second); got != "Own Folder (2)" {
		t.Fatalf("collision directory = %q", got)
	}
	task.OutputDir = second
	if got := mustReserveMyreadingOutput(t, root, "Changed title", task, images); got != second {
		t.Fatalf("renamed work lost its retry directory: %q", got)
	}
	if raw, err := os.ReadFile(old); err != nil || string(raw) != "existing user file" {
		t.Fatalf("existing user file was modified: %q, %v", raw, err)
	}
}

func TestMyreadingOutputConcurrentNamesAndUnclaimedMarker(t *testing.T) {
	root := t.TempDir()
	type result struct {
		path string
		err  error
	}
	res := make([]result, 2)
	var wg sync.WaitGroup
	for i := range res {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task := Task{ID: i + 1, URL: "https://example.invalid/title"}
			res[i].path, res[i].err = reserveMyreadingTaskOutputDir(root, "Same", task, []string{"page"})
		}()
	}
	wg.Wait()
	if res[0].err != nil || res[1].err != nil || res[0].path == res[1].path {
		t.Fatalf("same title allocation: %+v", res)
	}
	marker := filepath.Join(res[0].path, ".comic-pages", myreadingOutputOwnerFile)
	if err := os.WriteFile(marker, []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	task := Task{ID: 1, URL: "https://example.invalid/title", OutputDir: res[0].path}
	if got := filepath.Base(mustReserveMyreadingOutput(t, root, "Same", task, []string{"page"})); got != "Same (3)" {
		t.Fatalf("unclaimed directory reused: %q", got)
	}
}

func TestMyreadingOutputResumesLegacyWithoutRenaming(t *testing.T) {
	root := t.TempDir()
	title := "Existing work"
	task := Task{ID: 42, URL: "https://example.invalid/legacy"}
	images := []string{"https://example.invalid/01.webp"}
	old := legacyMyreadingTaskOutputDir(root, title, task, images)
	if err := os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	task.OutputDir = old
	if got := mustReserveMyreadingOutput(t, root, title, task, images); got != old {
		t.Fatalf("legacy retry path = %q, want %q", got, old)
	}
	images[0] = "https://example.invalid/02.webp"
	if got := filepath.Base(mustReserveMyreadingOutput(t, root, title, task, images)); got != title {
		t.Fatalf("new image set reused the legacy name: %q", got)
	}
}

func TestMyreadingOutputDoesNotMistakeTitleForLegacyOwnership(t *testing.T) {
	root := t.TempDir()
	title := "History"
	task := Task{ID: 15, URL: "https://example.invalid/history"}
	images := []string{"https://example.invalid/01.png"}
	legacy := legacyMyreadingTaskOutputDir(root, title, task, images)
	other := Task{ID: 16, URL: "https://example.invalid/other"}
	if got := mustReserveMyreadingOutput(t, root, filepath.Base(legacy), other, images); got != legacy {
		t.Fatalf("legacy-looking title fixture = %q, want %q", got, legacy)
	}
	task.OutputDir = legacy
	if got := filepath.Base(mustReserveMyreadingOutput(t, root, title, task, images)); got != title {
		t.Fatalf("foreign legacy-looking directory reused: %q", got)
	}
}

func TestMyreadingOutputFindsOwnedFolderAcrossNumberingGap(t *testing.T) {
	root := t.TempDir()
	title := "Numbered"
	firstName := filepath.Join(root, title)
	if err := os.Mkdir(firstName, 0700); err != nil {
		t.Fatal(err)
	}
	task := Task{ID: 20, URL: "https://example.invalid/numbered"}
	images := []string{"https://example.invalid/page.png"}
	owned := mustReserveMyreadingOutput(t, root, title, task, images)
	if filepath.Base(owned) != title+" (2)" {
		t.Fatalf("fixture did not create a numbered directory: %q", owned)
	}
	if err := os.WriteFile(filepath.Join(owned, "0001.png"), []byte("existing download"), 0600); err != nil {
		t.Fatal(err)
	}
	// The original collision disappears while a restart loses the last
	// task-state write; ownership still exists in the numbered directory.
	if err := os.Remove(firstName); err != nil {
		t.Fatal(err)
	}
	if got := mustReserveMyreadingOutput(t, root, title, task, images); got != owned {
		t.Fatalf("created a duplicate after a numbering gap: got %q, want %q", got, owned)
	}
	if _, err := os.Stat(firstName); !os.IsNotExist(err) {
		t.Fatalf("restart recreated the vacant title path: %v", err)
	}
}
