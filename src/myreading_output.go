package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	myreadingOutputOwnerFile = ".output-owner-v1"
	myreadingOutputNameLimit = 9999
)

var myreadingOutputMu sync.Mutex

func myreadingOutputOwner(task Task, images []string) []byte {
	// Preserve the old page-list distinction, but keep it out of the name.
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00%s\x00%s\x00", task.ID, task.CreatedAt.UTC().Format(time.RFC3339Nano), strings.TrimSpace(task.URL))
	for _, image := range images {
		fmt.Fprintf(h, "%s\x00", stableMyreadingImageURL(image))
	}
	return []byte(fmt.Sprintf("%x\n", h.Sum(nil)))
}

func myreadingTitleFolder(title string) string {
	name := sanitizePathComponent(title)
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	stem = strings.TrimRight(stem, " ")
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return "_" + name
	}
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		switch stem[3:] {
		case "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return "_" + name
		}
	}
	return name
}

func myreadingPlainDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0
}

func myreadingOutputOwned(out string, owner []byte) bool {
	records := filepath.Join(out, ".comic-pages")
	if !myreadingPlainDirectory(out) || !myreadingPlainDirectory(records) {
		return false
	}
	raw, err := readPageJournalFile(filepath.Join(records, myreadingOutputOwnerFile), len(owner))
	return err == nil && bytes.Equal(raw, owner)
}

func myreadingOutputNameNumber(title, name string) int {
	if strings.EqualFold(name, title) {
		return 1
	}
	stem, ok := strings.CutSuffix(name, ")")
	if !ok {
		return 0
	}
	pos := strings.LastIndex(stem, " (")
	if pos < 0 || !strings.EqualFold(stem[:pos], title) {
		return 0
	}
	suffix := stem[pos+2:]
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 2 || n > myreadingOutputNameLimit || strconv.Itoa(n) != suffix {
		return 0
	}
	return n
}

func findOwnedMyreadingOutput(root, title string, owner []byte) (string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	// A vacant earlier name does not invalidate a numbered folder created
	// before the task-state write reached disk.
	best := myreadingOutputNameLimit + 1
	var out string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		n := myreadingOutputNameNumber(title, entry.Name())
		if n == 0 || n >= best {
			continue
		}
		if path := filepath.Join(root, entry.Name()); myreadingOutputOwned(path, owner) {
			best, out = n, path
		}
	}
	return out, nil
}

func reserveMyreadingTaskOutputDir(root, title string, task Task, images []string) (string, error) {
	myreadingOutputMu.Lock()
	defer myreadingOutputMu.Unlock()

	if err := os.MkdirAll(root, 0755); err != nil {
		return "", err
	}
	owner := myreadingOutputOwner(task, images)
	if task.OutputDir != "" && filepath.Clean(filepath.Dir(task.OutputDir)) == filepath.Clean(root) &&
		myreadingOutputOwned(task.OutputDir, owner) {
		return task.OutputDir, nil
	}
	// An old partial download can remain at its exact legacy path. Never
	// rename an existing download or adopt an unmarked title-only folder.
	legacy := legacyMyreadingTaskOutputDir(root, title, task, images)
	if filepath.Clean(task.OutputDir) == filepath.Clean(legacy) && myreadingPlainDirectory(legacy) {
		records := filepath.Join(legacy, ".comic-pages")
		if _, err := os.Lstat(records); errors.Is(err, os.ErrNotExist) {
			return legacy, nil
		}
		if myreadingPlainDirectory(records) {
			// A title may itself look like a legacy directory name. An
			// ownership marker here means this is a new-style directory.
			if _, err := os.Lstat(filepath.Join(records, myreadingOutputOwnerFile)); errors.Is(err, os.ErrNotExist) {
				return legacy, nil
			}
		}
	}

	name := myreadingTitleFolder(title)
	if out, err := findOwnedMyreadingOutput(root, name, owner); err != nil || out != "" {
		return out, err
	}
	for i := 1; i <= myreadingOutputNameLimit; i++ {
		candidate := name
		if i > 1 {
			candidate = fmt.Sprintf("%s (%d)", name, i)
		}
		out := filepath.Join(root, candidate)
		if err := os.Mkdir(out, 0755); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return "", err
			}
			if myreadingOutputOwned(out, owner) {
				return out, nil
			}
			continue
		}
		records := filepath.Join(out, ".comic-pages")
		if err := os.Mkdir(records, 0755); err != nil {
			_ = os.Remove(out) // Only removes the empty directory created above.
			return "", err
		}
		if err := os.WriteFile(filepath.Join(records, myreadingOutputOwnerFile), owner, 0600); err != nil {
			// Leave an uncommitted directory unclaimed; a retry will not
			// treat incomplete metadata as proof of ownership.
			return "", err
		}
		return out, nil
	}
	return "", fmt.Errorf("no available output directory for %q", name)
}
