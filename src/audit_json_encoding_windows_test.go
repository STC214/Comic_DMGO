package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHistoryAcceptsUTF8BOMWithoutSkippingSchemaChecks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	good := []byte("\xef\xbb\xbf" + `{"version":5,"tasks":[{"id":8,"title":"\u6d4b\u8bd5","state":"done"}]}`)
	if err := os.WriteFile(path, good, 0600); err != nil {
		t.Fatal(err)
	}
	state, err := loadPersistedAppStateFromPath(path)
	if err != nil || state == nil || len(state.Tasks) != 1 || state.Tasks[0].ID != 8 || state.Tasks[0].Title != "\u6d4b\u8bd5" {
		t.Errorf("valid UTF-8 BOM history was rejected: state=%+v err=%v", state, err)
	}
	read, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(read, good) {
		t.Fatalf("history was rewritten while loading: %v", err)
	}
	for _, raw := range []string{
		"\xef\xbb\xbf" + `{"version":5,"tasks":[],"TASKS":[]}`,
		"\xef\xbb\xbf" + `{"version":5,"tasks":[{"id":8},{"id":8}]}`,
	} {
		if state, err := parsePersistedAppState([]byte(raw)); state != nil || err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("expected duplicate validation after reading BOM: state=%+v err=%v", state, err)
		}
	}
}

func TestHistoryRejectsInvalidUTF8InsteadOfChangingPath(t *testing.T) {
	raw := []byte(`{"version":5,"tasks":[{"id":2,"downloadRoot":"D:/fixture/` + "\xff" + `/saved"}]}`)
	if state, err := parsePersistedAppState(raw); state != nil || err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("expected encoding error rather than silently changing a path: state=%+v err=%v", state, err)
	}
}

func TestHistoryRejectsUnpairedEscapedSurrogates(t *testing.T) {
	for _, pathSuffix := range []string{`\uD800`, `\uDC00`, `\uD800\u0041`, `\uD800\\uDC00`} {
		raw := []byte(`{"version":5,"tasks":[{"id":2,"downloadRoot":"D:/fixture/` + pathSuffix + `/saved"}]}`)
		state, err := parsePersistedAppState(raw)
		if state != nil || err == nil || !strings.Contains(err.Error(), "surrogate") {
			got := ""
			if state != nil && len(state.Tasks) > 0 {
				got = state.Tasks[0].DownloadRoot
			}
			t.Errorf("unpaired escape %q: got path=%q err=%v", pathSuffix, got, err)
		}
	}
}

func TestHistoryPreservesValidPairedAndLiteralEscapes(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`\ud83d\uDe42`, "🙂"},
		{`\\uD800`, `\uD800`},
		{`quote\"\ud83d\ude42`, `quote"🙂`},
		{`\uFFFD`, "�"},
	} {
		raw := []byte(`{"version":5,"tasks":[{"id":2,"title":"` + tc.raw + `"}]}`)
		state, err := parsePersistedAppState(raw)
		if err != nil || state == nil || len(state.Tasks) != 1 || state.Tasks[0].Title != tc.want {
			t.Errorf("valid escape %q did not yield %q: state=%+v err=%v", tc.raw, tc.want, state, err)
		}
	}
}

func TestMyreadingConfigHandlesBOMAndRejectsInvalidUTF8(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("MYREADING_ENGINE", "")
	for _, tc := range []struct {
		name, raw, engine string
		pages             int
	}{
		{"with BOM", "\xef\xbb\xbf" + `{"engine":"playwright","maxPages":7}`, "playwright", 7},
		{"with BOM and duplicate fields", "\xef\xbb\xbf" + `{"maxPages":7,"MAXPAGES":1}`, "rod", 100},
		{"invalid UTF-8", `{"engine":"playwright","maxPages":7,"notes":"` + "\xff" + `"}`, "rod", 100},
		{"unpaired surrogate", `{"engine":"playwright","maxPages":7,"notes":"\uDE42"}`, "rod", 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile("config.json", []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			if cfg := loadMyreadingConfig(); cfg.Engine != tc.engine || cfg.MaxPages != tc.pages {
				t.Errorf("configuration encoding handling: engine=%s maxPages=%d, want %s/%d", cfg.Engine, cfg.MaxPages, tc.engine, tc.pages)
			}
		})
	}
}

func TestMyreadingConfigRejectsOversizedFileWithoutApplyingIt(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("MYREADING_ENGINE", "")
	const fixtureLimit = 1 << 20
	const settings = `{"engine":"playwright","maxPages":7,"proxy":"direct://"}`
	// Valid JSON, including when padded over the cap: the oversized file
	// must be rejected as a whole, not decoded from its valid prefix.
	for _, tc := range []struct {
		size, pages   int
		engine, proxy string
	}{
		{fixtureLimit, 7, "playwright", "direct://"},
		{fixtureLimit + 1, 100, "rod", ""},
	} {
		raw := settings + strings.Repeat(" ", tc.size-len(settings))
		if err := os.WriteFile("config.json", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		cfg := loadMyreadingConfig()
		if cfg.MaxPages != tc.pages || cfg.Engine != tc.engine || cfg.Proxy != tc.proxy {
			t.Errorf("config size=%d: got pages=%d engine=%s proxy=%q; want %d %s %q",
				tc.size, cfg.MaxPages, cfg.Engine, cfg.Proxy, tc.pages, tc.engine, tc.proxy)
		}
	}
}
