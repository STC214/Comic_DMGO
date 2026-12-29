//go:build windows

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeProfileFixture(t *testing.T, root, folder, note string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, folder), 0700); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(map[string]any{"profile": map[string]string{"last_used": folder}})
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{
		filepath.Join(root, "Local State"):         state,
		filepath.Join(root, folder, "Preferences"): []byte(note),
	} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertProfileFixture(t *testing.T, root, folder, want string) {
	t.Helper()
	if found := chromiumActiveProfileFolder(root); found != folder {
		t.Fatalf("active profile = %q, want %q", found, folder)
	}
	data, err := os.ReadFile(filepath.Join(root, folder, "Preferences"))
	if err != nil || string(data) != want {
		t.Fatalf("profile fixture = %q, err=%v, want %q", data, err, want)
	}
}

func isolatedAdaptiveProfileFixture(t *testing.T) (root, local string) {
	t.Helper()
	root, local = t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "workers"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	t.Setenv("LOCALAPPDATA", local)
	return root, local
}

func TestAdaptiveBrowserProfileUpgradeAndRename(t *testing.T) {
	root, local := isolatedAdaptiveProfileFixture(t)
	const worker, engine = "profile-upgrade", "rod"
	old := newAdaptiveBrowserProfile(worker, engine, filepath.Join(root, "chrome-win", "153", "chrome.exe"), "",
		chromiumProfileIdentity{family: "chromium", major: 153})
	wrong := filepath.Join(local, "Google", "Chrome", "User Data")
	writeProfileFixture(t, wrong, "Default", "unrelated Google Chrome")
	// No standard Chromium folder: discover the unique moved user-data root
	// beneath the same product, and its non-Default active profile.
	renamed := filepath.Join(local, "Chromium", "Build 153", "User Data")
	writeProfileFixture(t, renamed, "Reader custom", "manual browser state")
	first, err := old.prepare(1, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, first, "Reader custom", "manual browser state")
	writeProfileFixture(t, first, "Reader custom", "app state 153")
	firstTime := time.Now().Add(-time.Minute)
	if err := old.publish(first, firstTime, false); err != nil {
		t.Fatal(err)
	}

	current := newAdaptiveBrowserProfile(worker, engine, filepath.Join(root, "renamed-installation", "162", "browser.exe"), "",
		chromiumProfileIdentity{family: "chromium", major: 162})
	if old.shared != current.shared {
		t.Fatalf("moved/versioned executable changed app profile scope: %s != %s", old.shared, current.shared)
	}
	second, err := current.prepare(2, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, second, "Reader custom", "app state 153")
	writeProfileFixture(t, second, "Reader V2", "app state 162")
	lastTime := time.Now()
	if err := current.publish(second, lastTime, false); err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, current.shared, "Reader V2", "app state 162")
	if err := current.publish(first, firstTime, false); err != nil {
		t.Fatal(err)
	}
	if err := old.publish(first, lastTime.Add(time.Minute), false); err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, current.shared, "Reader V2", "app state 162")
	downgraded, err := old.prepare(3, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, downgraded, "Reader custom", "manual browser state")

	chrome := newAdaptiveBrowserProfile(worker, engine, filepath.Join(root, "chrome-win", "chrome.exe"), "",
		chromiumProfileIdentity{family: "chrome", major: 162})
	other, err := chrome.prepare(4, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, other, "Default", "unrelated Google Chrome")
	assertProfileFixture(t, renamed, "Reader custom", "manual browser state")
}

func TestAdaptiveBrowserProfileAmbiguousAndInvalidFolders(t *testing.T) {
	root, local := isolatedAdaptiveProfileFixture(t)
	p := newAdaptiveBrowserProfile("rename", "rod", filepath.Join(root, "portable", "chrome.exe"), "",
		chromiumProfileIdentity{family: "chromium", major: 153})
	portable := filepath.Dir(p.exe)
	first := filepath.Join(portable, "Renamed data one")
	second := filepath.Join(portable, "Renamed data two")
	writeProfileFixture(t, first, "Work", "one")
	if got := p.machineSource(local); got != first {
		t.Fatalf("renamed portable data root = %q", got)
	}
	writeProfileFixture(t, second, "Work", "two")
	if got := p.machineSource(local); got != "" {
		t.Fatalf("ambiguous personal data root chosen: %q", got)
	}
	if err := os.WriteFile(filepath.Join(second, "Last Version"), []byte("162.0.0.0"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := p.machineSource(local); got != first {
		t.Fatalf("newer portable data root was not excluded: %q", got)
	}
	if err := os.WriteFile(filepath.Join(first, "Local State"), []byte(`{"profile":{"last_used":"../Renamed data two"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if folder := chromiumActiveProfileFolder(first); folder != "" {
		t.Fatalf("path traversal accepted: %q", folder)
	}
}

func TestAdaptiveProfileRealExecutableMetadata(t *testing.T) {
	bin := os.Getenv("MYREADING_CHROMIUM_METADATA_FIXTURE")
	if bin == "" {
		t.Skip("set MYREADING_CHROMIUM_METADATA_FIXTURE to a Chromium executable")
	}
	product, major := windowsBrowserProduct(bin)
	if family := browserProfileFamily(product); family != "chromium" || major == 0 {
		t.Fatalf("product=%q major=%d family=%q", product, major, family)
	}
	t.Logf("verified executable metadata: product=%s major=%d", product, major)
}

func TestAdaptiveBrowserProfileChannelSurvivesRelocation(t *testing.T) {
	root, local := isolatedAdaptiveProfileFixture(t)
	beta := chromiumProfileIdentity{family: "brave", major: 162, product: "Brave Beta"}
	moved := filepath.Join(root, "moved", "brave.exe")
	want := filepath.Join(local, "BraveSoftware", "Brave-Browser-Beta", "User Data")
	if got := beta.userDataRoot(moved, local); got != want {
		t.Fatalf("relocated Beta user data=%s, want %s", got, want)
	}
	beta.product = "Brave"
	installed := filepath.Join(root, "Brave-Browser-Beta", "Application", "brave.exe")
	if got := beta.userDataRoot(installed, local); got != want {
		t.Fatalf("installed Beta user data=%s, want %s", got, want)
	}
}

func TestAdaptiveBrowserProfileCloneDoesNotFollowLink(t *testing.T) {
	source, outside, dest := t.TempDir(), t.TempDir(), t.TempDir()
	writeProfileFixture(t, source, "Reader", "within profile")
	file := filepath.Join(outside, "outside.fixture")
	if err := os.WriteFile(file, []byte("outside profile"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(source, "outside-link")); err != nil {
		t.Skipf("Windows symbolic links are unavailable in this fixture: %v", err)
	}
	if err := cloneBrowserProfileTree(source, dest); err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, dest, "Reader", "within profile")
	if _, err := os.Lstat(filepath.Join(dest, "outside-link")); !os.IsNotExist(err) {
		t.Fatalf("profile clone retained or followed a link: %v", err)
	}
}

func TestAdaptiveBrowserProfileRefreshDoesNotPublishStaleTask(t *testing.T) {
	root, _ := isolatedAdaptiveProfileFixture(t)
	const worker, engine = "profile-refresh", "rod"
	bin := filepath.Join(root, "chrome.exe")
	identity := chromiumProfileIdentity{family: "chromium", major: 162}
	a := newAdaptiveBrowserProfile(worker, engine, bin, "", identity)
	initial, err := a.prepare(1, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now()
	writeProfileFixture(t, initial, "Reader", "initial verification")
	if err := a.publish(initial, stamp, true); err != nil {
		t.Fatal(err)
	}
	b := newAdaptiveBrowserProfile(worker, engine, bin, "", identity)
	c := newAdaptiveBrowserProfile(worker, engine, bin, "", identity)
	refresh, err := b.prepare(2, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := c.prepare(3, worker, engine)
	if err != nil {
		t.Fatal(err)
	}
	writeProfileFixture(t, refresh, "Reader", "updated without challenge")
	if err := b.publish(refresh, time.Time{}, true); err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, a.shared, "Reader", "updated without challenge")
	writeProfileFixture(t, stale, "Reader", "concurrent older state")
	if err := c.publish(stale, time.Time{}, true); err != nil {
		t.Fatal(err)
	}
	assertProfileFixture(t, a.shared, "Reader", "updated without challenge")
	marker, err := loadBrowserProfileReadyMarker(a.shared)
	if err != nil || marker == nil || marker.VerifiedAt != stamp.UnixNano() {
		t.Fatalf("ordinary refresh lost the last verification timestamp: %+v %v", marker, err)
	}
}

func TestAdaptiveProfileRealChromiumPersistsNamedFolder(t *testing.T) {
	bin := os.Getenv("MYREADING_CHROMIUM_METADATA_FIXTURE")
	if bin == "" {
		t.Skip("set MYREADING_CHROMIUM_METADATA_FIXTURE to a Chromium executable")
	}
	isolatedAdaptiveProfileFixture(t)
	p := newAdaptiveBrowserProfile("named-real", "rod", bin, "", inspectChromiumProfileIdentity(bin))
	first, err := p.prepare(1, "named-real", "rod")
	if err != nil {
		t.Fatal(err)
	}
	const name = "Reader Profile 17"
	writeProfileFixture(t, first, name, "{}")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<html><title>Profile fixture</title></html>"))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	open := func(profile string) *rodMyreadingBrowser {
		t.Helper()
		browser, err := newRodMyreadingBrowser(bin, profile, true, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(browser.Close)
		for _, arg := range browser.(*rodMyreadingBrowser).process.cmd.Args {
			if arg == "--profile-directory="+name {
				if _, err := browser.Snapshot(ctx, server.URL); err != nil {
					t.Fatal(err)
				}
				return browser.(*rodMyreadingBrowser)
			}
		}
		t.Fatal("Chromium did not launch with the named profile folder")
		return nil
	}
	a := open(first)
	if _, err := a.page.Context(ctx).Eval(`() => localStorage.setItem('fixture', 'persisted-local-profile')`); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if err := p.publish(first, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	second, err := p.prepare(2, "named-real", "rod")
	if err != nil {
		t.Fatal(err)
	}
	b := open(second)
	val, err := b.page.Context(ctx).Eval(`() => localStorage.getItem('fixture')`)
	if err != nil || val.Value.Str() != "persisted-local-profile" {
		t.Fatalf("named Chromium profile storage did not survive restart: %v", err)
	}
}

func TestGoMyreadingProfileSurvivesTaskImageFailure(t *testing.T) {
	root, _ := isolatedAdaptiveProfileFixture(t)
	fakeBin := filepath.Join(root, "chromium.exe")
	if err := os.WriteFile(fakeBin, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	oldSettings, oldFactory := selectedBrowserSettings(), createMyreadingBrowser
	t.Cleanup(func() { setBrowserSettings(oldSettings); createMyreadingBrowser = oldFactory })
	setBrowserSettings(browserSettings{Path: fakeBin, Engine: "rod"})
	png := testPNGBytes(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/denied.png" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(png)
	}))
	defer server.Close()
	launches := 0
	createMyreadingBrowser = func(_, _, profile string, _ bool, _ string) (myreadingBrowser, error) {
		launches++
		if launches == 1 {
			writeProfileFixture(t, profile, "Renamed reader", "verified task state")
			return &fakeMyreadingBrowser{verification: true, imageURL: server.URL + "/denied.png"}, nil
		}
		assertProfileFixture(t, profile, "Renamed reader", "verified task state")
		return &fakeMyreadingBrowser{imageURL: server.URL + "/valid.png"}, nil
	}
	m := NewManager()
	adapter := siteAdapter{name: "profile-failure-retry", daemonPrefix: "profile-failure-retry"}
	for _, want := range []TaskState{TaskError, TaskDone} {
		task := m.AddTask("https://myreadingmanga.info/fixture-work/", "", t.TempDir(), true, false)
		m.runGoMyreadingTask(task.ID, *task, adapter)
		got, ok := m.taskCopy(task.ID)
		if !ok || got.State != want {
			t.Fatalf("task=%+v, wanted %s", got, want)
		}
	}
}
