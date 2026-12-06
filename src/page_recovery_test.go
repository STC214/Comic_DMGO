package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMyreadingConfigBoundsTaskDeadline(t *testing.T) {
	t.Chdir(t.TempDir())
	const settings = `{"maxPages":2000000000,"pageTimeoutSeconds":2000000000,"retries":2000000000,"requestDelayMs":2000000000}`
	if err := os.WriteFile("config.json", []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := loadMyreadingConfig()
	if cfg.MaxPages != maxMyreadingPages || cfg.PageTimeout != maxMyreadingPageTimeout ||
		cfg.Retries != maxMyreadingRetries || cfg.RequestDelay != maxMyreadingRequestDelay {
		t.Fatalf("expected bounded config, got %+v", cfg)
	}
	if deadline := time.Duration(cfg.PageTimeout) * time.Duration(cfg.MaxPages) * time.Second; deadline <= 0 {
		t.Fatalf("overflowed deadline: %s", deadline)
	}
}

func TestPageCommitResumesAfterProcessInterruption(t *testing.T) {
	for _, cut := range []string{"before-moves", "old-image-changed-before-moves", "old-image-missing-before-moves", "unrelated-final-before-moves", "after-record-backup", "after-image-backup", "legacy-after-image-backup", "after-image-publish", "after-record-publish", "unrelated-final"} {
		t.Run(cut, func(t *testing.T) {
			out := t.TempDir()
			records := filepath.Join(out, ".comic-pages")
			dir := filepath.Join(records, ".page-commit-fixture")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			move := func(from, to string) {
				t.Helper()
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
			}
			verify := func(path string, want []byte) {
				t.Helper()
				got, err := os.ReadFile(path)
				if string(got) != string(want) || err != nil {
					t.Fatalf("%s: got %q, %v; want %q", filepath.Base(path), got, err, want)
				}
			}
			missing := func(path string) {
				t.Helper()
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s: expected absent, got %v", filepath.Base(path), err)
				}
			}
			const oldName, newName = "0001.jpg", "0001.png"
			marker := filepath.Join(records, "0001.json")
			oldFile, newFile := filepath.Join(out, oldName), filepath.Join(out, newName)
			newBytes, oldBytes := []byte("new image bytes"), []byte("old image bytes")
			nextSource := sha256.Sum256([]byte("new fixture source"))
			oldRecord, _ := json.Marshal(myreadingPageRecord{Source: sha256.Sum256([]byte("old fixture source")), Name: oldName})
			if cut == "after-record-backup" {
				oldRecord = []byte{} // Existing invalid marker still needs to be restored.
			}
			staged := filepath.Join(out, "staged.tmp")
			stagedRecord := filepath.Join(dir, "new.json")
			priorRecord, priorImage := filepath.Join(dir, "previous.json"), filepath.Join(dir, "previous-image")
			write(staged, newBytes)
			write(oldFile, oldBytes)
			write(marker, oldRecord)
			if err := saveMyreadingPageIntent(dir, staged, out, marker, newName, oldName, nextSource); err != nil {
				t.Fatal(err)
			}
			if cut == "legacy-after-image-backup" {
				intentPath := filepath.Join(dir, pageIntentFile)
				raw, err := os.ReadFile(intentPath)
				if err != nil {
					t.Fatal(err)
				}
				var intent myreadingPageIntent
				if err := json.Unmarshal(raw, &intent); err != nil {
					t.Fatal(err)
				}
				intent.PriorRecordDigest = "" // Old journals did not store this field.
				raw, err = json.Marshal(intent)
				if err != nil {
					t.Fatal(err)
				}
				write(intentPath, raw)
			}
			newRecord, err := os.ReadFile(stagedRecord)
			if err != nil {
				t.Fatal(err)
			}
			switch cut {
			case "old-image-changed-before-moves", "old-image-missing-before-moves", "unrelated-final-before-moves":
				intentPath := filepath.Join(dir, pageIntentFile)
				intent, err := os.ReadFile(intentPath)
				if err != nil {
					t.Fatal(err)
				}
				other := []byte("unrelated image bytes")
				switch cut {
				case "old-image-changed-before-moves":
					write(oldFile, other)
				case "old-image-missing-before-moves":
					move(oldFile, filepath.Join(out, "moved-by-user.jpg"))
				case "unrelated-final-before-moves":
					write(newFile, other)
				}
				if err := recoverMyreadingPageCommits(out, records); err == nil {
					t.Errorf("unexpected successful cleanup of journal for %s", cut)
				}
				verify(intentPath, intent)
				verify(stagedRecord, newRecord)
				verify(marker, oldRecord)
				switch cut {
				case "old-image-changed-before-moves":
					verify(oldFile, other)
					missing(newFile)
				case "old-image-missing-before-moves":
					missing(oldFile)
					missing(newFile)
					verify(filepath.Join(out, "moved-by-user.jpg"), oldBytes)
				case "unrelated-final-before-moves":
					verify(oldFile, oldBytes)
					verify(newFile, other)
				}
				return
			}
			if cut != "before-moves" {
				move(marker, priorRecord)
			}
			if cut != "before-moves" && cut != "after-record-backup" {
				move(oldFile, priorImage)
			}
			if cut == "after-image-publish" || cut == "after-record-publish" {
				move(staged, newFile)
			}
			if cut == "after-record-publish" {
				move(stagedRecord, marker)
			}
			if cut == "unrelated-final" {
				unrelated := []byte("unrelated file")
				write(newFile, unrelated)
				if err := recoverMyreadingPageCommits(out, records); err == nil {
					t.Fatal("overlapping unrelated file was accepted")
				}
				verify(newFile, unrelated)
				verify(priorRecord, oldRecord)
				verify(priorImage, oldBytes)
				missing(marker)
				return
			}
			for attempt := 0; attempt < 2; attempt++ {
				if err := recoverMyreadingPageCommits(out, records); err != nil {
					t.Fatal(err)
				}
			}
			if cut == "after-image-publish" || cut == "after-record-publish" {
				verify(newFile, newBytes)
				verify(marker, newRecord)
				missing(oldFile)
			} else {
				verify(oldFile, oldBytes)
				verify(marker, oldRecord)
				missing(newFile)
			}
			missing(dir)
		})
	}
}
