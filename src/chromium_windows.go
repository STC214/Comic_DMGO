//go:build windows

package main

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var chromiumPathState struct {
	mu       sync.RWMutex
	path     string
	settings browserSettings
}

type browserSettings struct{ Path, Engine string }

func selectedBrowserSettings() browserSettings {
	chromiumPathState.mu.RLock()
	defer chromiumPathState.mu.RUnlock()
	return chromiumPathState.settings
}

func setBrowserSettings(settings browserSettings) {
	chromiumPathState.mu.Lock()
	defer chromiumPathState.mu.Unlock()
	chromiumPathState.settings = settings
}

func setChromiumPath(path string) {
	chromiumPathState.mu.Lock()
	chromiumPathState.path = strings.TrimSpace(path)
	chromiumPathState.mu.Unlock()
}

func configuredChromiumPath() string {
	return chromiumPathForSettings(selectedBrowserSettings())
}

func chromiumPathForSettings(settings browserSettings) string {
	if override := resolveChromiumExecutablePath(settings.Path); override != "" {
		return override
	}
	return automaticChromiumPath()
}

func automaticChromiumPath() string {
	// A portable bundle must remain self-contained even when this development
	// machine also has the legacy source checkout available.
	if bundled := bundledChromiumPath(); bundled != "" {
		return bundled
	}
	// Keep the refactored Go worker on the same portable Chromium build as the
	// proven desktop implementation. This takes precedence over stale UI state
	// that may still point at Edge.
	if legacy := sourceProjectChromiumPath(); legacy != "" {
		return legacy
	}
	chromiumPathState.mu.RLock()
	override := strings.TrimSpace(chromiumPathState.path)
	chromiumPathState.mu.RUnlock()
	if override != "" {
		if resolved := resolveChromiumExecutablePath(override); resolved != "" {
			return resolved
		}
	}
	return detectSystemChromiumPath()
}

func sourceProjectChromiumPath() string {
	return resolveChromiumExecutablePath(`F:\Project\01_Comics_Images\02_comic_downloader\runtime\chromium\chrome.exe`)
}

func detectSystemChromiumPath() string {
	localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	programFiles := strings.TrimSpace(os.Getenv("ProgramFiles"))
	programFilesX86 := strings.TrimSpace(os.Getenv("ProgramFiles(x86)"))
	candidates := []string{
		filepath.Join(localAppData, "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(programFilesX86, "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(programFiles, "Microsoft", "Edge", "Application", "msedge.exe"),
		filepath.Join(localAppData, "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(programFiles, "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(programFilesX86, "Google", "Chrome", "Application", "chrome.exe"),
		filepath.Join(localAppData, "Chromium", "Application", "chrome.exe"),
		filepath.Join(programFiles, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
		filepath.Join(localAppData, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
	}
	for _, candidate := range candidates {
		if resolved := resolveChromiumExecutablePath(candidate); resolved != "" {
			return resolved
		}
	}
	for _, name := range []string{"msedge.exe", "chrome.exe", "chromium.exe", "brave.exe"} {
		if candidate, err := exec.LookPath(name); err == nil {
			if resolved := resolveChromiumExecutablePath(candidate); resolved != "" {
				return resolved
			}
		}
	}
	return ""
}

func currentChromiumPath() string {
	return configuredChromiumPath()
}

func chromiumPathReady() bool {
	return configuredChromiumPath() != ""
}

func resolveChromiumExecutablePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return resolveChromiumExecutableInDir(path)
	}
	if info.Mode().IsRegular() && (strings.EqualFold(filepath.Base(path), "chrome") || strings.EqualFold(filepath.Ext(path), ".exe")) {
		return path
	}
	return ""
}

func isRegularChromiumFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func resolveChromiumExecutableInDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	for _, relative := range []string{
		"chrome.exe",
		"Chrome.exe",
		"chrome",
	} {
		candidate := filepath.Join(dir, relative)
		if isRegularChromiumFile(candidate) {
			return candidate
		}
	}

	found := ""
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d == nil || d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if (name == "chrome.exe" || name == "chrome") && isRegularChromiumFile(path) {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func verifyChromiumExecutable(chromiumPath string) error {
	return verifyChromiumExecutableWithin(chromiumPath, 30*time.Second)
}

func verifyChromiumExecutableWithin(chromiumPath string, timeout time.Duration) error {
	return verifyChromiumExecutableContext(context.Background(), chromiumPath, timeout)
}

func verifyChromiumExecutableContext(parent context.Context, chromiumPath string, timeout time.Duration) error {
	chromiumPath = resolveChromiumExecutablePath(chromiumPath)
	if chromiumPath == "" {
		return errors.New("chromium executable not found")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, chromiumPath, "--version")
	cmd.SysProcAttr = hiddenSysProcAttr()
	// Leave stdio at the Windows null device: no copy goroutines or pipes
	// inherited by descendants can delay Wait after the probe exits.
	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("chromium verification timed out")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		return fmt.Errorf("chromium verification failed: %w", err)
	}
	return nil
}

var chromiumInstallMu sync.Mutex

const chromiumInstallPrefix = ".chromium-install-"
const chromiumPreviousDigest = "previous.sha256"

func downloadChromiumToRuntime(runtimeRoot string) (string, error) {
	if !chromiumInstallMu.TryLock() {
		return "", errors.New("Chromium installation is already in progress")
	}
	defer chromiumInstallMu.Unlock()
	runtimeRoot = strings.TrimSpace(runtimeRoot)
	if runtimeRoot == "" {
		runtimeRoot = runtimeRootDir()
	}
	targetRoot := filepath.Join(runtimeRoot, "chromium")
	if err := os.MkdirAll(runtimeRoot, 0o755); err != nil {
		return "", err
	}
	if restored, err := recoverChromiumInstall(targetRoot); err != nil || restored != "" {
		return restored, err
	}
	tempRoot, err := os.MkdirTemp(runtimeRoot, chromiumInstallPrefix)
	if err != nil {
		return "", err
	}
	keepStaging := false
	defer func() {
		if !keepStaging {
			if err := removeChromiumInstallStaging(tempRoot, os.RemoveAll, time.Sleep); err != nil {
				log.Printf("chromium installer cleanup left staging %q: %v", tempRoot, err)
			}
		}
	}()

	mirrors := []string{
		"https://repo.huaweicloud.com/chromium-browser-snapshots",
		"https://commondatastorage.googleapis.com/chromium-browser-snapshots",
	}
	revision, err := chromiumSnapshotRevision(mirrors)
	if err != nil {
		return "", err
	}

	zipPath := filepath.Join(tempRoot, "chromium-win.zip")
	if err := chromiumSnapshotDownload(zipPath, mirrors, revision); err != nil {
		return "", err
	}

	extractRoot := filepath.Join(tempRoot, "extract")
	if err := os.MkdirAll(extractRoot, 0o755); err != nil {
		return "", err
	}
	if err := unzipToDir(zipPath, extractRoot); err != nil {
		return "", err
	}

	chromeRoot, err := chromiumPackageRoot(extractRoot)
	if err != nil {
		return "", err
	}

	chromiumExe := resolveChromiumExecutableInDir(chromeRoot)
	if chromiumExe == "" {
		return "", errors.New("chromium download finished but chrome.exe was not found")
	}
	if err := verifyChromiumExecutable(chromiumExe); err != nil {
		return "", err
	}
	rel, err := filepath.Rel(chromeRoot, chromiumExe)
	if err != nil {
		return "", err
	}
	backup := filepath.Join(tempRoot, "previous")
	// Record the previous executable before moving the old directory.
	if err := recordChromiumInstallBackup(targetRoot, tempRoot); err != nil {
		return "", err
	}
	keepStaging, err = swapChromiumDir(targetRoot, chromeRoot, backup, os.Rename)
	if err != nil {
		return "", err
	}
	return filepath.Join(targetRoot, rel), nil
}

func removeChromiumInstallStaging(dir string, remove func(string) error, wait func(time.Duration)) error {
	// Windows can briefly retain a new executable's file handle after the
	// probe process exits. Retry only this invocation's staging directory.
	const attempts = 6
	var err error
	for attempt := 0; attempt < attempts; attempt++ {
		if err = remove(dir); err == nil {
			return nil
		}
		if attempt+1 < attempts {
			wait(200 * time.Millisecond)
		}
	}
	return err
}

func recordChromiumInstallBackup(target, transaction string) error {
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return nil // First installation.
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != os.ModeDir {
		return fmt.Errorf("unexpected Chromium installation at %q", target)
	}
	_, digest, err := chromiumBackupExecutable(target)
	if err != nil || digest == "" {
		return err // No executable to identify, so do not claim a recoverable backup.
	}
	f, err := os.OpenFile(filepath.Join(transaction, chromiumPreviousDigest), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(f, digest)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	return errors.Join(writeErr, f.Close())
}

func chromiumBackupExecutable(root string) (relative, digest string, err error) {
	executable := resolveChromiumExecutableInDir(root)
	if executable == "" {
		// Preserve errors for an invalid root chrome.exe, even if discovery
		// did not consider it usable.
		executable = filepath.Join(root, "chrome.exe")
	}
	digest, err = pageFileDigest(executable, maxChromiumSnapshotBytes)
	if err != nil || digest == "" {
		return "", digest, err
	}
	relative, err = filepath.Rel(root, executable)
	if err != nil || !filepath.IsLocal(relative) {
		return "", "", fmt.Errorf("invalid Chromium executable relative to %q", root)
	}
	return relative, digest, nil
}

// Restore only a single identified previous installation, never an unpacked
// new candidate. The caller holds the installer lock.
func recoverChromiumInstall(target string) (string, error) {
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return "", err
	}
	parent := filepath.Dir(target)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", err
	}
	var backup, backupExecutable string
	for _, entry := range entries {
		if entry.Type() != os.ModeDir || !strings.HasPrefix(entry.Name(), chromiumInstallPrefix) {
			continue
		}
		transaction := filepath.Join(parent, entry.Name())
		candidate := filepath.Join(transaction, "previous")
		info, err := os.Lstat(candidate)
		if os.IsNotExist(err) {
			continue // Stopped before moving the previous installation.
		}
		if err != nil {
			return "", err
		}
		raw, err := readPageJournalFile(filepath.Join(transaction, chromiumPreviousDigest), 64)
		if err != nil {
			return "", fmt.Errorf("read Chromium backup identifier at %q: %w", transaction, err)
		}
		if raw == nil {
			continue // Older installers did not identify their backups.
		}
		if info.Mode().Type() != os.ModeDir || !validPageDigest(string(raw)) {
			return "", fmt.Errorf("invalid Chromium backup at %q", candidate)
		}
		if backup != "" {
			return "", fmt.Errorf("multiple Chromium backups preserved at %q and %q", backup, candidate)
		}
		relative, digest, err := chromiumBackupExecutable(candidate)
		if err != nil {
			return "", fmt.Errorf("check Chromium backup at %q: %w", candidate, err)
		}
		if digest != string(raw) {
			return "", fmt.Errorf("Chromium backup at %q does not match its identifier", candidate)
		}
		backup, backupExecutable = candidate, relative
	}
	if backup == "" {
		return "", nil
	}
	if err := os.Rename(backup, target); err != nil {
		return "", fmt.Errorf("restore Chromium backup from %q: %w", backup, err)
	}
	return filepath.Join(target, backupExecutable), nil
}

// Keep the backup on disk if the filesystem also refuses to restore it.
func swapChromiumDir(target, staged, backup string, rename func(string, string) error) (bool, error) {
	_, err := os.Stat(target)
	hadTarget := err == nil
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	if hadTarget {
		if err := rename(target, backup); err != nil {
			return false, err
		}
	}
	if err := rename(staged, target); err != nil {
		if hadTarget {
			if rollbackErr := rename(backup, target); rollbackErr != nil {
				return true, fmt.Errorf("install: %v; restore failed, existing Chromium kept at %s: %w", err, backup, rollbackErr)
			}
		}
		return false, err
	}
	return false, nil
}

func chromiumSnapshotRevision(mirrors []string) (string, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	for _, mirror := range mirrors {
		mirror = strings.TrimRight(strings.TrimSpace(mirror), "/")
		if mirror == "" {
			continue
		}
		req, err := http.NewRequest(http.MethodGet, mirror+"/Win_x64/LAST_CHANGE", nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if !isCompleteChromiumResponse(resp) {
			_ = resp.Body.Close()
			continue
		}
		const maxRevisionBody = 64
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRevisionBody+1))
		_ = resp.Body.Close()
		if readErr != nil || len(body) > maxRevisionBody {
			continue
		}
		revision := strings.TrimSpace(string(body))
		if revision != "" && len(revision) <= 20 && strings.IndexFunc(revision, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
			return revision, nil
		}
	}
	return "", errors.New("unable to resolve chromium revision from mirrors")
}

func isCompleteChromiumResponse(resp *http.Response) bool {
	return resp.StatusCode == http.StatusOK && len(resp.Header.Values("Content-Range")) == 0
}

func chromiumSnapshotDownload(zipPath string, mirrors []string, revision string) error {
	err := chromiumSnapshotDownloadAtRevision(zipPath, mirrors, revision)
	if err == nil || isChromiumSnapshotLocalError(err) {
		return err
	}
	// LAST_CHANGE and the package tree may be at different replication
	// points on each mirror. After trying the preferred revision, use a
	// mirror's own advertised revision rather than assuming it has that tarball.
	preferredErr := err
	for _, mirror := range mirrors {
		target := []string{mirror}
		alternate, revErr := chromiumSnapshotRevision(target)
		if revErr != nil || alternate == revision {
			continue
		}
		err = chromiumSnapshotDownloadAtRevision(zipPath, target, alternate)
		if err == nil || isChromiumSnapshotLocalError(err) {
			return err
		}
		preferredErr = errors.Join(preferredErr, fmt.Errorf("chromium mirror revision %s: %w", alternate, err))
	}
	return preferredErr
}

func isChromiumSnapshotLocalError(err error) bool {
	var path *os.PathError
	var link *os.LinkError
	return errors.As(err, &path) || errors.As(err, &link)
}

const (
	maxChromiumSnapshotBytes = 1 << 30
	maxChromiumExpandedBytes = 3 << 30
)

var errChromiumSnapshotTooLarge = errors.New("chromium snapshot exceeds archive size limit")

func copyChromiumSnapshot(dst io.Writer, src io.Reader, limit int64) error {
	n, err := io.Copy(dst, io.LimitReader(src, limit))
	if err != nil || n < limit {
		return err
	}
	// Probe an exact-size body without writing any byte beyond the limit.
	var extra [1]byte
	if _, err = io.ReadFull(src, extra[:]); err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errChromiumSnapshotTooLarge
}

func chromiumSnapshotDownloadAtRevision(zipPath string, mirrors []string, revision string) error {
	client := &http.Client{Timeout: 30 * time.Minute}
	rel := fmt.Sprintf("/Win_x64/%s/chrome-win.zip", revision)
	var validationErr error
	for i, mirror := range mirrors {
		mirror = strings.TrimRight(strings.TrimSpace(mirror), "/")
		if mirror == "" {
			continue
		}
		url := mirror + rel
		if i == 0 {
			log.Printf("chromium download start: %s", url)
		} else {
			log.Printf("chromium download fallback: %s", url)
		}
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			continue
		}
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if !isCompleteChromiumResponse(resp) {
			_ = resp.Body.Close()
			continue
		}
		if resp.ContentLength > maxChromiumSnapshotBytes {
			validationErr = errChromiumSnapshotTooLarge
			_ = resp.Body.Close()
			continue
		}
		tmpPath := zipPath + ".tmp"
		file, err := os.Create(tmpPath)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		copyErr := copyChromiumSnapshot(file, resp.Body, maxChromiumSnapshotBytes)
		closeErr := file.Close()
		_ = resp.Body.Close()
		if copyErr != nil {
			_ = os.Remove(tmpPath)
			if errors.Is(copyErr, errChromiumSnapshotTooLarge) {
				validationErr = copyErr
			}
			continue
		}
		if closeErr != nil {
			_ = os.Remove(tmpPath)
			return closeErr
		}
		if err := validateChromiumSnapshotZip(tmpPath); err != nil {
			validationErr = err
			_ = os.Remove(tmpPath)
			continue
		}
		if err := os.Rename(tmpPath, zipPath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		return nil
	}
	if validationErr != nil {
		return fmt.Errorf("failed to download a valid chromium package from mirrors: %w", validationErr)
	}
	return errors.New("failed to download chromium package from mirrors")
}

func validateChromiumSnapshotZip(path string) error {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer reader.Close()
	if err := checkChromiumExpandedSize(reader.File, maxChromiumExpandedBytes); err != nil {
		return err
	}
	found := false
	for _, entry := range reader.File {
		if entry.Mode().IsRegular() && strings.EqualFold(filepath.Base(entry.Name), "chrome.exe") {
			found = true
			break
		}
	}
	if !found {
		return errors.New("downloaded zip does not contain a Chromium executable candidate")
	}
	// A readable central directory does not prove the entries are intact.
	// Consume each entry to EOF so archive/zip checks its size and CRC.
	for _, entry := range reader.File {
		if entry.FileInfo().IsDir() {
			continue
		}
		body, err := entry.Open()
		if err != nil {
			return err
		}
		_, readErr := io.Copy(io.Discard, body)
		closeErr := body.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return fmt.Errorf("read chromium archive entry %q: %w", entry.Name, err)
		}
	}
	return nil
}

func checkChromiumExpandedSize(files []*zip.File, remaining uint64) error {
	for _, entry := range files {
		if entry.FileInfo().IsDir() {
			continue
		}
		if entry.UncompressedSize64 > remaining {
			return errors.New("chromium snapshot exceeds expanded archive size limit")
		}
		remaining -= entry.UncompressedSize64
	}
	return nil
}

func unzipToDir(zipPath, dstDir string) error {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer reader.Close()
	if err := checkChromiumExpandedSize(reader.File, maxChromiumExpandedBytes); err != nil {
		return err
	}

	for _, file := range reader.File {
		targetPath, err := safeZipTargetPath(dstDir, file.Name)
		if err != nil {
			return err
		}
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			return err
		}
		src, err := file.Open()
		if err != nil {
			return err
		}
		dst, err := os.Create(targetPath)
		if err != nil {
			_ = src.Close()
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			_ = src.Close()
			_ = dst.Close()
			return err
		}
		_ = src.Close()
		if err := dst.Close(); err != nil {
			return err
		}
	}
	return nil
}

func safeZipTargetPath(dstDir, name string) (string, error) {
	dstDir = filepath.Clean(dstDir)
	targetPath := filepath.Join(dstDir, name)
	cleanTarget := filepath.Clean(targetPath)
	rel, err := filepath.Rel(dstDir, cleanTarget)
	if err != nil {
		return "", err
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return "", fmt.Errorf("zip entry escapes target directory: %s", name)
	}
	return cleanTarget, nil
}

func chromiumPackageRoot(extractRoot string) (string, error) {
	candidates := []string{
		filepath.Join(extractRoot, "chrome-win"),
		filepath.Join(extractRoot, "chrome-win64"),
	}
	for _, candidate := range candidates {
		if isRegularChromiumFile(filepath.Join(candidate, "chrome.exe")) {
			return candidate, nil
		}
	}
	found := ""
	err := filepath.WalkDir(extractRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if d == nil || d.IsDir() {
			return nil
		}
		if strings.EqualFold(d.Name(), "chrome.exe") && isRegularChromiumFile(path) {
			found = filepath.Dir(path)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", errors.New("chrome.exe not found in downloaded chromium package")
	}
	return found, nil
}

func copyDirContents(srcDir, dstDir string) error {
	return filepath.WalkDir(srcDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		dst, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			return err
		}
		return dst.Close()
	})
}
