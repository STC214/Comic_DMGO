package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"comic_downloader/imageconvert"
)

const pageIntentFile = "intent.json"
const pageIntentDraft = "intent.tmp"

func findUnrecordedMyreadingPage(out, name string) (string, error) {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	var matched string
	for _, ext := range []string{".jpg", ".jpeg", ".jpe", ".jfif", ".png", ".gif", ".webp", ".avif", ".avifs", ".bmp", ".dib", ".tif", ".tiff"} {
		candidate := stem + ext
		if _, err := os.Lstat(filepath.Join(out, candidate)); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return "", err
		}
		if matched != "" {
			return "", fmt.Errorf("multiple unmanaged images for page %s; existing files preserved", stem)
		}
		matched = candidate
	}
	return matched, nil
}

func cleanMyreadingPageCommit(dir string) error {
	// Remove the intent last so a temporarily locked backup can be found on
	// the next recovery attempt. Never recursively remove unknown contents.
	for _, name := range []string{"previous-image", "previous.json", "new.json", pageIntentDraft, pageIntentFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", name, err)
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func adoptMatchingMyreadingPage(ctx context.Context, staged, existing, recordPath, name string, source [32]byte, rename func(string, string) error) error {
	want, err := pageFileDigest(staged, maxMyreadingImageBytes)
	if err != nil {
		return err
	}
	got, err := pageFileDigest(existing, maxMyreadingImageBytes)
	if err != nil || want == "" || got != want {
		return fmt.Errorf("refusing to replace an unmanaged image: %s", name)
	}
	if _, err := readPageJournalFile(recordPath, maxMyreadingPageRecordBytes); err != nil {
		return err
	}
	return writeMyreadingPageRecord(ctx, recordPath, myreadingPageRecord{Source: source, Name: name, Digest: want, Validation: myreadingImageValidationVersion}, rename)
}

func writeMyreadingPageRecord(ctx context.Context, recordPath string, record myreadingPageRecord, rename func(string, string) error) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(recordPath), ".record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return rename(f.Name(), recordPath)
}

type myreadingPageIntent struct {
	Page              int
	Next              myreadingPageRecord
	NewDigest         string
	OldName           string
	OldDigest         string
	HadRecord         bool
	PriorRecordDigest string `json:",omitempty"` // absent in journals written by older versions
}

func pageRecordDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func validPageDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && s == strings.ToLower(s)
}

// A positive limit applies to downloaded content. An old managed file may
// exceed it but must still be identified for a safe rollback.
func pageFileDigest(path string, limit int64) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || (limit > 0 && info.Size() > limit) {
		return "", fmt.Errorf("unexpected or oversized page file: %s", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	n, err := io.CopyN(sum, f, info.Size())
	if err != nil {
		return "", err
	}
	after, err := f.Stat()
	if err != nil {
		return "", err
	}
	if n != after.Size() || !after.ModTime().Equal(info.ModTime()) {
		return "", errors.New("page changed while hashing")
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func saveMyreadingPageIntent(dir, staged, out, recordPath, name, oldName string, source [32]byte) error {
	page, err := strconv.Atoi(strings.TrimSuffix(name, filepath.Ext(name)))
	if err != nil || page < 1 {
		return errors.New("invalid journal page number")
	}
	digest, err := pageFileDigest(staged, maxMyreadingImageBytes)
	if err != nil {
		return err
	}
	if digest == "" {
		return errors.New("staged page is missing")
	}
	intent := myreadingPageIntent{Page: page, Next: myreadingPageRecord{Source: source, Name: name, Digest: digest, Validation: myreadingImageValidationVersion}, NewDigest: digest, OldName: oldName}
	if oldName != "" {
		if intent.OldDigest, err = pageFileDigest(filepath.Join(out, oldName), 0); err != nil {
			return err
		}
	}
	prior, err := readPageJournalFile(recordPath, maxMyreadingPageRecordBytes)
	if err != nil {
		return err
	}
	intent.HadRecord = prior != nil
	if intent.HadRecord {
		intent.PriorRecordDigest = pageRecordDigest(prior)
	}
	marker, err := json.Marshal(intent.Next)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "new.json"), marker, 0600); err != nil {
		return err
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	draft := filepath.Join(dir, pageIntentDraft)
	f, err := os.OpenFile(draft, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(draft, filepath.Join(dir, pageIntentFile))
}

func readPageJournalFile(path string, max int) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > int64(max) {
		return nil, errors.New("invalid page journal file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > max {
		return nil, errors.New("invalid page journal size")
	}
	return raw, nil
}

func recoverMyreadingPageCommits(out, recordDir string) error {
	entries, err := os.ReadDir(recordDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), ".page-commit-") {
			continue
		}
		dir := filepath.Join(recordDir, entry.Name())
		if err := recoverMyreadingPageCommit(out, recordDir, dir); err != nil {
			return fmt.Errorf("page recovery left files intact in %s: %w", dir, err)
		}
	}
	return nil
}

func recoverMyreadingPageCommit(out, recordDir, dir string) error {
	raw, err := readPageJournalFile(filepath.Join(dir, pageIntentFile), 4096)
	if err != nil {
		return err
	}
	if raw == nil {
		// No validated intent (for example, a candidate from before journals).
		// Never guess which existing image belongs to it.
		return nil
	}
	var i myreadingPageIntent
	if json.Unmarshal(raw, &i) != nil || i.Page < 1 {
		return errors.New("invalid page commit intent")
	}
	if _, err := persistedStateFields(raw); err != nil {
		return fmt.Errorf("invalid page commit intent: %w", err)
	}
	validName := func(name string) bool {
		ext := filepath.Ext(name)
		return imageconvert.CanonicalImageExtension(ext) != "" && name == fmt.Sprintf("%04d%s", i.Page, ext)
	}
	if !validName(i.Next.Name) || i.Next.Source == ([32]byte{}) || !validPageDigest(i.NewDigest) ||
		(i.Next.Digest != "" && i.Next.Digest != i.NewDigest) ||
		(i.OldName != "" && !validName(i.OldName)) || (i.OldDigest != "" && (i.OldName == "" || !validPageDigest(i.OldDigest))) ||
		(i.PriorRecordDigest != "" && (!i.HadRecord || !validPageDigest(i.PriorRecordDigest))) {
		return errors.New("unsafe page journal")
	}
	path := filepath.Join(recordDir, fmt.Sprintf("%04d.json", i.Page))
	live, err := readPageJournalFile(path, maxMyreadingPageRecordBytes)
	if err != nil {
		return err
	}
	priorPath := filepath.Join(dir, "previous.json")
	prior, err := readPageJournalFile(priorPath, maxMyreadingPageRecordBytes)
	if err != nil {
		return err
	}
	priorImage := filepath.Join(dir, "previous-image")
	backed, err := pageFileDigest(priorImage, 0)
	if err != nil {
		return err
	}
	if prior != nil && !i.HadRecord {
		return errors.New("saved record was not part of the commit intent")
	}
	if prior != nil && i.PriorRecordDigest != "" && pageRecordDigest(prior) != i.PriorRecordDigest {
		return errors.New("saved record does not match commit intent")
	}
	if backed != "" && (i.OldDigest == "" || backed != i.OldDigest) {
		return errors.New("saved image does not match commit intent")
	}
	final := filepath.Join(out, i.Next.Name)
	limit := int64(maxMyreadingImageBytes)
	if i.OldName == i.Next.Name && i.OldDigest != "" {
		limit = 0
	}
	digest, err := pageFileDigest(final, limit)
	if err != nil {
		return err
	}
	if live != nil {
		r, valid := readMyreadingPageRecord(live, i.Page-1)
		if valid && r == i.Next && digest == i.NewDigest {
			return cleanMyreadingPageCommit(dir)
		}
		if !valid && digest == i.NewDigest {
			// The journal and complete final bytes agree. Repair the invalid
			// marker, but never replace a different valid page record.
			if err := writeMyreadingPageRecord(context.Background(), path, i.Next, os.Rename); err != nil {
				return err
			}
			return cleanMyreadingPageCommit(dir)
		}
		if prior != nil || backed != "" {
			return errors.New("current record conflicts with an interrupted commit")
		}
		if !i.HadRecord || (valid && r == i.Next && (i.OldName != i.Next.Name || digest != i.OldDigest)) {
			return errors.New("current record or page does not match the commit intent")
		}
		if i.PriorRecordDigest != "" && pageRecordDigest(live) != i.PriorRecordDigest {
			return errors.New("current record does not match the original record in the commit intent")
		}
		// The process stopped before moving the old record (or after restoration).
		// Keep the journal if the images contradict that state, even when the record agrees.
		original := digest
		if i.OldName != i.Next.Name {
			if digest != "" {
				return errors.New("new image path conflicts with an interrupted commit")
			}
			if i.OldName != "" {
				original, err = pageFileDigest(filepath.Join(out, i.OldName), 0)
				if err != nil {
					return err
				}
			}
		}
		if original != i.OldDigest {
			return errors.New("original image is missing or changed")
		}
		return cleanMyreadingPageCommit(dir)
	}
	if digest == i.NewDigest {
		// The new bytes are already in their final location. Publish only their
		// verified provenance; a matching older marker is never synthesized.
		staged := filepath.Join(dir, "new.json")
		marker, err := readPageJournalFile(staged, maxMyreadingPageRecordBytes)
		if err != nil {
			return err
		}
		if marker == nil {
			// The staged marker may already have been moved before the live
			// marker was lost. The verified final digest still binds the record.
			if err := writeMyreadingPageRecord(context.Background(), path, i.Next, os.Rename); err != nil {
				return err
			}
			return cleanMyreadingPageCommit(dir)
		}
		if r, valid := readMyreadingPageRecord(marker, i.Page-1); !valid || r != i.Next {
			return errors.New("staged record does not match commit intent")
		}
		if err := os.Rename(staged, path); err != nil {
			return err
		}
		return cleanMyreadingPageCommit(dir)
	}
	if digest != "" && (i.OldName != i.Next.Name || digest != i.OldDigest) {
		return errors.New("existing image is not owned by the interrupted commit")
	}
	if i.HadRecord && prior == nil {
		return errors.New("original record is missing")
	}
	if i.OldName != "" {
		oldPath := filepath.Join(out, i.OldName)
		current, err := pageFileDigest(oldPath, 0)
		if err != nil {
			return err
		}
		if backed != "" {
			if current != "" {
				return errors.New("existing old page conflicts with its backup")
			}
			if err := os.Rename(priorImage, oldPath); err != nil {
				return err
			}
		} else if current != i.OldDigest {
			return errors.New("original image is missing or changed")
		}
	}
	if prior != nil {
		if err := os.Rename(priorPath, path); err != nil {
			return err
		}
	}
	return cleanMyreadingPageCommit(dir)
}
