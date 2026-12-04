package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func browserProfileSwapPrefix(dst string) string {
	key := sha256.Sum256([]byte(strings.ToLower(filepath.Base(dst))))
	return fmt.Sprintf(".profile-swap-%x-", key[:8])
}

// The caller serializes profile operations. Only restore a single known old
// tree when the destination is absent; never promote an uncommitted next tree.
func recoverBrowserProfileSwap(dst string) error {
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(dst)
	entries, err := os.ReadDir(parent)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	prefix := browserProfileSwapPrefix(dst)
	var previous string
	for _, entry := range entries {
		name := entry.Name()
		tagged := strings.HasPrefix(name, prefix)
		// The old verified-base is the only profile with swap directories at
		// the worker root. Task swaps live another level down, and their old
		// unnamed backups must not be guessed at.
		legacyID, legacy := strings.CutPrefix(name, ".profile-swap-")
		legacy = legacy && filepath.Base(dst) == "verified-base" && legacyID != "" &&
			strings.Trim(legacyID, "0123456789") == ""
		if !entry.IsDir() || (!tagged && !legacy) {
			continue
		}
		candidate := filepath.Join(parent, name, "previous")
		info, err := os.Lstat(candidate)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("unexpected profile backup at %q", candidate)
		}
		raw, err := readPageJournalFile(filepath.Join(candidate, ".profile-ready"), 4096)
		var marker browserProfileReadyMarker
		if err != nil || json.Unmarshal(raw, &marker) != nil || marker.Source == "" {
			return fmt.Errorf("unverified profile backup left at %q", candidate)
		}
		if previous != "" {
			return fmt.Errorf("multiple profile backups for %q; kept %q and %q", dst, previous, candidate)
		}
		previous = candidate
	}
	if previous == "" {
		return nil
	}
	if err := os.Rename(previous, dst); err != nil {
		return fmt.Errorf("restore browser profile from %q: %w", previous, err)
	}
	return nil
}
