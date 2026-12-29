//go:build windows

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type adaptiveBrowserProfile struct {
	identity chromiumProfileIdentity
	shared   string
	exe      string
	seeded   *browserProfileReadyMarker
}

func newAdaptiveBrowserProfile(worker, engine, browserPath, proxy string, identity chromiumProfileIdentity) adaptiveBrowserProfile {
	scope := identity.family
	switch scope {
	case "chrome", "edge", "brave":
		scope += "/" + identity.channel(browserPath)
	case "":
		// Unknown executables must not share profiles with known products or
		// unrelated executables whose formats may be incompatible.
		scope = "unknown/" + strings.ToLower(filepath.Clean(browserPath))
	}
	key := sha256.Sum256([]byte(scope + "\x00" + engine + "\x00" + strings.TrimSpace(proxy)))
	base := verifiedBrowserProfileDir(worker)
	shared := filepath.Join(filepath.Dir(base), "verified-"+hex.EncodeToString(key[:16]))
	return adaptiveBrowserProfile{identity: identity, shared: shared, exe: browserPath}
}

func (p adaptiveBrowserProfile) usableDataRoot(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	info, err = os.Lstat(filepath.Join(path, "Local State"))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	// Some Chromium builds write this marker. If present, don't open a
	// profile written by a newer major with an older executable.
	version, err := readPageJournalFile(filepath.Join(path, "Last Version"), 256)
	if err != nil {
		return false
	}
	if major, _ := strconv.ParseUint(strings.SplitN(strings.TrimSpace(string(version)), ".", 2)[0], 10, 32); major > 0 &&
		p.identity.major > 0 && major > uint64(p.identity.major) {
		return false
	}
	if chromiumActiveProfileFolder(path) != "" {
		return true
	}
	info, err = os.Lstat(filepath.Join(path, "Default", "Preferences"))
	return err == nil && info.Mode().IsRegular()
}

func (p adaptiveBrowserProfile) machineSource(localAppData string) string {
	if p.identity.family == "" {
		return ""
	}
	dir := filepath.Dir(p.exe)
	// Explicit portable layouts are more specific than the installed browser
	// family. Only adopt an unambiguous candidate with actual Chromium data.
	var portable string
	for _, name := range []string{"User Data", filepath.Join("Data", "profile")} {
		candidate := filepath.Join(dir, name)
		if p.usableDataRoot(candidate) {
			if portable != "" {
				return ""
			}
			portable = candidate
		}
	}
	if portable != "" {
		return portable
	}
	if installed := p.identity.userDataRoot(p.exe, localAppData); installed != "" {
		if p.usableDataRoot(installed) {
			return installed
		}
		if renamed, ambiguous := p.findRenamedDataRoot(filepath.Dir(installed), true); renamed != "" || ambiguous {
			return renamed
		}
	}
	// A portable profile may have been renamed. Probe only siblings of the
	// selected executable; do not search other products' app-data directories.
	portable, _ = p.findRenamedDataRoot(dir, false)
	return portable
}

func (p adaptiveBrowserProfile) findRenamedDataRoot(dir string, searchVersionFolders bool) (string, bool) {
	parent, err := os.Open(dir)
	if err != nil {
		return "", false
	}
	defer parent.Close()
	entries, err := parent.ReadDir(129)
	if (err != nil && err != io.EOF) || len(entries) > 128 {
		return "", true
	}
	var found string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		possible := []string{path}
		if searchVersionFolders {
			possible = append(possible, filepath.Join(path, "User Data"))
		}
		for _, candidate := range possible {
			if p.usableDataRoot(candidate) {
				if found != "" {
					return "", true
				}
				found = candidate
			}
		}
	}
	return found, false
}

func (p *adaptiveBrowserProfile) prepare(taskID int, worker, engine string) (string, error) {
	browserProfileOperationMu.Lock()
	defer browserProfileOperationMu.Unlock()
	p.seeded = nil
	if err := recoverBrowserProfileSwap(p.shared); err != nil {
		return "", err
	}
	marker, err := loadBrowserProfileReadyMarker(p.shared)
	if err != nil {
		return "", err
	}
	var source string
	kind := "fresh"
	if marker != nil && p.compatible(marker) && browserProfileSourceExists(p.shared) {
		source, kind = p.shared, "app"
	} else {
		local := os.Getenv("LOCALAPPDATA")
		if strings.TrimSpace(local) == "" {
			local = os.Getenv("APPDATA")
		}
		if source = p.machineSource(local); source != "" {
			kind = "browser"
		}
	}
	dest, err := ensureTaskBrowserProfileLocked(taskID, worker, engine, p.exe, source, true, true)
	if err == nil {
		if kind == "app" {
			p.seeded = marker
		}
		log.Printf("myreading profile seed id=%d engine=%s family=%q major=%d source=%s namedProfile=%t",
			taskID, engine, p.identity.family, p.identity.major, kind, chromiumActiveProfileFolder(dest) != "")
	}
	return dest, err
}

func (p adaptiveBrowserProfile) compatible(marker *browserProfileReadyMarker) bool {
	return marker.BrowserMajor == p.identity.major ||
		(marker.BrowserMajor != 0 && p.identity.major > marker.BrowserMajor)
}

// Called only after the task browser has exited. An older task or a browser
// downgrade must not overwrite a newer compatible shared profile.
func (p adaptiveBrowserProfile) publish(source string, verifiedAt time.Time, completed bool) error {
	if verifiedAt.IsZero() && !completed {
		return nil
	}
	browserProfileOperationMu.Lock()
	defer browserProfileOperationMu.Unlock()
	if err := recoverBrowserProfileSwap(p.shared); err != nil {
		return err
	}
	marker, err := loadBrowserProfileReadyMarker(p.shared)
	if err != nil {
		return err
	}
	next := browserProfileReadyMarker{BrowserMajor: p.identity.major}
	if marker != nil {
		if !p.compatible(marker) {
			return nil
		}
		if verifiedAt.IsZero() {
			// Let successful tasks retain ordinary browser-state updates, but
			// only when their starting snapshot is still the current one.
			if p.seeded == nil || *p.seeded != *marker || marker.Generation == ^uint64(0) {
				return nil
			}
			next.VerifiedAt = marker.VerifiedAt
		} else if marker.VerifiedAt >= verifiedAt.UnixNano() || marker.Generation == ^uint64(0) {
			return nil
		}
		next.Generation = marker.Generation + 1
	} else {
		if p.seeded != nil && verifiedAt.IsZero() {
			return nil
		}
		next.Generation = 1
	}
	if !browserProfileSourceExists(source) {
		// No real data to publish (e.g. a browser that did not start).
		return nil
	}
	if !verifiedAt.IsZero() {
		next.VerifiedAt = verifiedAt.UnixNano()
	}
	return replaceBrowserProfileTreeWithMarker(source, p.shared, os.Rename, next)
}
