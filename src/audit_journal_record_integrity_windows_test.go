package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecoveryPreservesChangedPreviousPageRecord(t *testing.T) {
	for _, phase := range []string{"live record changed before moves", "backup record changed after moves"} {
		t.Run(phase, func(t *testing.T) {
			out := t.TempDir()
			recordDir := filepath.Join(out, ".comic-pages")
			journal := filepath.Join(recordDir, ".page-commit-fixture")
			if err := os.MkdirAll(journal, 0700); err != nil {
				t.Fatal(err)
			}
			oldPage, staged := filepath.Join(out, "0001.png"), filepath.Join(out, "incoming.png")
			marker := filepath.Join(recordDir, "0001.json")
			oldBytes, newBytes := []byte("previous fixture image"), testPNGBytes(t)
			prior, err := json.Marshal(myreadingPageRecord{Source: [32]byte{1}, Name: "0001.png", Digest: fmtSHA(oldBytes), Validation: myreadingImageValidationVersion})
			if err != nil {
				t.Fatal(err)
			}
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(oldPage, oldBytes)
			write(staged, newBytes)
			write(marker, prior)
			if err := saveMyreadingPageIntent(journal, staged, out, marker, "0001.png", "0001.png", [32]byte{2}); err != nil {
				t.Fatal(err)
			}
			changed, err := json.Marshal(myreadingPageRecord{Source: [32]byte{3}, Name: "0001.png", Digest: fmtSHA(oldBytes), Validation: myreadingImageValidationVersion})
			if err != nil {
				t.Fatal(err)
			}
			recordToCheck, imageToCheck := marker, oldPage
			if phase == "backup record changed after moves" {
				recordToCheck = filepath.Join(journal, "previous.json")
				imageToCheck = filepath.Join(journal, "previous-image")
				for _, pair := range [][2]string{{marker, recordToCheck}, {oldPage, imageToCheck}} {
					if err := os.Rename(pair[0], pair[1]); err != nil {
						t.Fatal(err)
					}
				}
			}
			write(recordToCheck, changed)
			intent := filepath.Join(journal, pageIntentFile)
			before, err := os.ReadFile(intent)
			if err != nil {
				t.Fatal(err)
			}
			if err := recoverMyreadingPageCommits(out, recordDir); err == nil || !strings.Contains(err.Error(), "record") {
				t.Errorf("changed old record was not reported as a conflict: %v", err)
			}
			for path, want := range map[string][]byte{recordToCheck: changed, imageToCheck: oldBytes, intent: before, staged: newBytes} {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
					t.Errorf("recovery changed or discarded %s: %v", filepath.Base(path), err)
				}
			}
			if recordToCheck != marker {
				if _, err := os.Lstat(marker); !os.IsNotExist(err) {
					t.Errorf("unverified backup was restored as the live marker: %v", err)
				}
			}
		})
	}
}
