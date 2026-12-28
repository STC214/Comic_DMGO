//go:build windows

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

const persistedAppStateVersion = 5
const maxPersistedAppStateBytes = 64 << 20

type persistedPoint struct {
	X int32 `json:"x"`
	Y int32 `json:"y"`
}

type persistedRect struct {
	Left   int32 `json:"left"`
	Top    int32 `json:"top"`
	Right  int32 `json:"right"`
	Bottom int32 `json:"bottom"`
}

type persistedWindowPlacement struct {
	Valid          bool           `json:"valid"`
	Flags          uint32         `json:"flags"`
	ShowCmd        uint32         `json:"showCmd"`
	MinPosition    persistedPoint `json:"minPosition"`
	MaxPosition    persistedPoint `json:"maxPosition"`
	NormalPosition persistedRect  `json:"normalPosition"`
}

type persistedUIState struct {
	ActiveTab         string                   `json:"activeTab"`
	URLDraft          string                   `json:"urlDraft"`
	DownloadRootDraft string                   `json:"downloadRootDraft"`
	ChromiumPath      string                   `json:"chromiumPath"`
	BrowserPath       string                   `json:"browserPath,omitempty"`
	BrowserEngine     string                   `json:"browserEngine,omitempty"`
	SelectedTaskIDs   []int                    `json:"selectedTaskIds,omitempty"`
	AutoRetryTaskIDs  []int                    `json:"autoRetryTaskIds,omitempty"`
	Window            persistedWindowPlacement `json:"window"`
}

type persistedAppState struct {
	Version     int              `json:"version"`
	SavedAt     time.Time        `json:"savedAt"`
	NextTaskID  int              `json:"nextTaskId"`
	Concurrency int              `json:"concurrency"`
	Tasks       []*Task          `json:"tasks"`
	UI          persistedUIState `json:"ui"`
}

var persistedStateMu sync.Mutex
var persistedStateReadOnly atomic.Bool

func lockAppStateDirectory(root string) (windows.Handle, error) {
	path, err := filepath.Abs(root)
	if err != nil {
		return 0, err
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	key := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(path))))
	name := windows.StringToUTF16Ptr(fmt.Sprintf("Global\\ComicPC-state-%x", key))
	h, err := windows.CreateMutex(nil, false, name)
	if err != nil {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
		return 0, err
	}
	return h, nil
}

func unlockAppStateDirectory(h windows.Handle) { _ = windows.CloseHandle(h) }

func persistedStatePath() string {
	return filepath.Join(runtimeRootDir(), "comic_downloader_state.json")
}

func loadPersistedAppState() (*persistedAppState, error) {
	primary := persistedStatePath()
	state, err := loadPersistedAppStateFromPath(primary)
	if err != nil || state != nil {
		return state, err
	}
	// Older builds launched from bin treated the executable directory as the
	// project root. Import that state once after root discovery was corrected.
	if exe, exeErr := os.Executable(); exeErr == nil {
		legacy := filepath.Join(filepath.Dir(exe), "runtime", "comic_downloader_state.json")
		if !strings.EqualFold(filepath.Clean(legacy), filepath.Clean(primary)) {
			return loadPersistedAppStateFromPath(legacy)
		}
	}
	return nil, nil
}

func loadPersistedAppStateFromPath(path string) (*persistedAppState, error) {
	state, err := readPersistedAppState(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	return state, err
}

func readPersistedAppState(path string) (*persistedAppState, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("task state must be a regular file")
	}
	if info.Size() > maxPersistedAppStateBytes {
		return nil, fmt.Errorf("task state exceeds the %d MiB size limit", maxPersistedAppStateBytes>>20)
	}
	// A file can grow after Stat; never accept a valid-looking prefix.
	data, err := io.ReadAll(io.LimitReader(f, maxPersistedAppStateBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPersistedAppStateBytes {
		return nil, fmt.Errorf("task state exceeds the %d MiB size limit", maxPersistedAppStateBytes>>20)
	}
	return parsePersistedAppState(data)
}

// Local JSON edited on Windows may carry a UTF-8 BOM. Malformed characters
// must not be silently replaced in paths before the next state save.
func normalizeLocalJSONEncoding(data []byte) ([]byte, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return nil, errors.New("JSON must use valid UTF-8")
	}
	if err := checkLocalJSONSurrogates(data); err != nil {
		return nil, err
	}
	return data, nil
}

// encoding/json replaces unpaired UTF-16 escapes with U+FFFD, even when the
// JSON bytes themselves are valid UTF-8. Leave other syntax checks to it.
func checkLocalJSONSurrogates(data []byte) error {
	inString := false
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			inString = !inString
		case '\\':
			if !inString || i+1 >= len(data) {
				continue
			}
			start := i
			i++ // An escaped quote or backslash is not a new token.
			if data[i] != 'u' || len(data)-i < 5 {
				continue
			}
			unit, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
			if err != nil {
				continue
			}
			i += 4
			if unit < 0xD800 || unit > 0xDFFF {
				continue
			}
			if unit < 0xDC00 && len(data)-i >= 7 && data[i+1] == '\\' && data[i+2] == 'u' {
				next, err := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
				if err == nil && next >= 0xDC00 && next <= 0xDFFF {
					i += 6
					continue
				}
			}
			return fmt.Errorf("JSON contains an unpaired UTF-16 surrogate at byte %d", start+1)
		}
	}
	return nil
}

func parsePersistedAppState(data []byte) (*persistedAppState, error) {
	data, err := normalizeLocalJSONEncoding(data)
	if err != nil {
		return nil, err
	}
	var state *persistedAppState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if state == nil {
		return nil, errors.New("task state must be a JSON object, not null")
	}
	if state.Version < 0 || state.Version > persistedAppStateVersion {
		return nil, fmt.Errorf("unsupported task state version %d (maximum supported: %d)", state.Version, persistedAppStateVersion)
	}
	// A valid version alone does not establish that this is a task library.
	// Preserve historical empty libraries, which may explicitly use null.
	fields, err := persistedStateFields(data)
	if err != nil {
		return nil, err
	}
	if !fields["tasks"] {
		return nil, errors.New("task state has no task list")
	}
	seenIDs := make(map[int]struct{}, len(state.Tasks))
	for _, task := range state.Tasks {
		if task == nil {
			continue
		}
		if task.ID <= 0 || task.ID == math.MaxInt {
			return nil, fmt.Errorf("invalid task ID %d", task.ID)
		}
		if _, duplicate := seenIDs[task.ID]; duplicate {
			return nil, fmt.Errorf("duplicate task ID %d; original state preserved", task.ID)
		}
		seenIDs[task.ID] = struct{}{}
	}
	if state.NextTaskID < 0 || state.NextTaskID == math.MaxInt {
		return nil, fmt.Errorf("invalid next task ID %d", state.NextTaskID)
	}
	state.normalize()
	return state, nil
}

func persistedStateFields(data []byte) (map[string]bool, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New("task state must be an object")
	}
	return stateObjectFields(dec, 0)
}

func stateObjectFields(dec *json.Decoder, depth int) (map[string]bool, error) {
	fields := make(map[string]bool)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, errors.New("invalid task state field")
		}
		// Match encoding/json's Unicode simple folding, not just lowercase.
		key = foldPersistedStateKey(key)
		if fields[key] {
			return nil, fmt.Errorf("duplicate task state field %q", key)
		}
		fields[key] = true
		if err := checkStateValue(dec, depth+1); err != nil {
			return nil, err
		}
	}
	_, err := dec.Token()
	return fields, err
}

func foldPersistedStateKey(key string) string {
	return strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			for {
				next := unicode.SimpleFold(r)
				if next <= r {
					r = next
					break
				}
				r = next
			}
		}
		// Keep the ASCII representative lowercase for fields["tasks"].
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, key)
}

func checkStateValue(dec *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("task state nesting exceeds limit")
	}
	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		_, err = stateObjectFields(dec, depth)
	case json.Delim('['):
		for dec.More() {
			if err := checkStateValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token()
	}
	return err
}

func savePersistedAppState(state *persistedAppState) error {
	if persistedStateReadOnly.Load() {
		return errors.New("original task state could not be read; saving disabled until it is recovered")
	}
	if state == nil {
		return nil
	}
	state.normalize()
	enc, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	// Do not replace a readable history with one this program cannot reopen.
	if len(enc) > maxPersistedAppStateBytes {
		return fmt.Errorf("task state exceeds the %d MiB size limit", maxPersistedAppStateBytes>>20)
	}

	path := persistedStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "comic_downloader_state_*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(enc); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return nil
}

func (s *persistedAppState) normalize() {
	if s == nil {
		return
	}
	if s.Version <= 0 {
		s.Version = persistedAppStateVersion
	}
	if s.UI.ActiveTab == "" {
		s.UI.ActiveTab = "base"
	}
	for _, task := range s.Tasks {
		if task == nil {
			continue
		}
		task.URL = strings.TrimSpace(task.URL)
		task.Title = strings.TrimSpace(task.Title)
		task.DownloadRoot = strings.TrimSpace(task.DownloadRoot)
		task.Detail = strings.TrimSpace(task.Detail)
		task.SpeedText = strings.TrimSpace(task.SpeedText)
		task.ThumbnailPath = strings.TrimSpace(task.ThumbnailPath)
		if task.CreatedAt.IsZero() {
			task.CreatedAt = task.UpdatedAt
		}
		if task.CreatedAt.IsZero() {
			task.CreatedAt = time.Now()
		}
		if task.UpdatedAt.IsZero() {
			task.UpdatedAt = task.CreatedAt
		}
	}
}
