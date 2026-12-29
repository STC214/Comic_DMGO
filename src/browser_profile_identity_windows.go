//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type chromiumProfileIdentity struct {
	family  string
	major   uint32
	product string
}

func inspectChromiumProfileIdentity(executable string) chromiumProfileIdentity {
	product, major := windowsBrowserProduct(executable)
	return chromiumProfileIdentity{family: browserProfileFamily(product), major: major, product: product}
}

func windowsBrowserProduct(executable string) (string, uint32) {
	var ignored windows.Handle
	size, err := windows.GetFileVersionInfoSize(executable, &ignored)
	if err != nil || size == 0 || size > 4<<20 {
		return "", 0
	}
	data := make([]byte, size)
	block := unsafe.Pointer(&data[0])
	if err := windows.GetFileVersionInfo(executable, 0, size, block); err != nil {
		return "", 0
	}
	var major uint32
	var fixed *windows.VS_FIXEDFILEINFO
	var count uint32
	if windows.VerQueryValue(block, `\`, unsafe.Pointer(&fixed), &count) == nil && fixed != nil && uintptr(count) >= unsafe.Sizeof(*fixed) {
		major = fixed.ProductVersionMS >> 16
		if major == 0 {
			major = fixed.FileVersionMS >> 16
		}
	}
	type translation struct{ language, codePage uint16 }
	var translations *translation
	var tables []translation
	if windows.VerQueryValue(block, `\VarFileInfo\Translation`, unsafe.Pointer(&translations), &count) == nil &&
		translations != nil && count >= 4 && count <= 256 && count%4 == 0 {
		tables = append(tables, unsafe.Slice(translations, int(count/4))...)
	}
	tables = append(tables, translation{0x0409, 0x04b0}, translation{0x0409, 0x04e4})
	for _, entry := range tables {
		path := fmt.Sprintf(`\StringFileInfo\%04x%04x\ProductName`, entry.language, entry.codePage)
		var value *uint16
		if windows.VerQueryValue(block, path, unsafe.Pointer(&value), &count) == nil && value != nil && count > 0 && count <= 512 {
			if text := strings.TrimSpace(windows.UTF16ToString(unsafe.Slice(value, int(count)))); text != "" {
				return text, major
			}
		}
	}
	return "", major
}

func browserProfileFamily(product string) string {
	product = strings.ToLower(strings.TrimSpace(product))
	switch {
	case strings.Contains(product, "chromium"):
		return "chromium"
	case strings.Contains(product, "google chrome"):
		return "chrome"
	case strings.Contains(product, "microsoft edge"):
		return "edge"
	case strings.Contains(product, "brave"):
		return "brave"
	}
	return ""
}

func (i chromiumProfileIdentity) userDataRoot(executable, localAppData string) string {
	if localAppData == "" {
		return ""
	}
	switch i.family {
	case "chromium":
		return filepath.Join(localAppData, "Chromium", "User Data")
	case "chrome":
		return filepath.Join(localAppData, "Google", i.channel(executable), "User Data")
	case "edge":
		return filepath.Join(localAppData, "Microsoft", i.channel(executable), "User Data")
	case "brave":
		return filepath.Join(localAppData, "BraveSoftware", i.channel(executable), "User Data")
	}
	return ""
}

func (i chromiumProfileIdentity) channel(executable string) string {
	var standard, beta, dev, nightly string
	switch i.family {
	case "chrome":
		standard, beta, dev, nightly = "Chrome", "Chrome Beta", "Chrome Dev", "Chrome SxS"
	case "edge":
		standard, beta, dev, nightly = "Edge", "Edge Beta", "Edge Dev", "Edge SxS"
	case "brave":
		standard, beta, dev, nightly = "Brave-Browser", "Brave-Browser-Beta", "", "Brave-Browser-Nightly"
	default:
		return ""
	}
	product := strings.ToLower(strings.TrimSpace(i.product))
	for _, suffix := range []struct{ label, dir string }{
		{" beta", beta}, {" dev", dev}, {" canary", nightly}, {" nightly", nightly},
	} {
		if suffix.dir != "" && strings.HasSuffix(product, suffix.label) {
			return suffix.dir
		}
	}
	for dir := filepath.Dir(executable); ; dir = filepath.Dir(dir) {
		name := filepath.Base(dir)
		for _, channel := range []string{standard, beta, dev, nightly} {
			if channel != "" && strings.EqualFold(name, channel) {
				return channel
			}
		}
		if filepath.Dir(dir) == dir {
			return standard
		}
	}
}

// The application always passes its own user-data root. Respect the profile
// folder named by Chromium's Local State inside that root, not a fixed Default.
func chromiumActiveProfileFolder(root string) string {
	var state struct {
		Profile struct {
			LastUsed   string                     `json:"last_used"`
			LastActive []string                   `json:"last_active_profiles"`
			InfoCache  map[string]json.RawMessage `json:"info_cache"`
		} `json:"profile"`
	}
	data, err := readPageJournalFile(filepath.Join(root, "Local State"), 8<<20)
	if err != nil || json.Unmarshal(data, &state) != nil {
		return ""
	}
	if name := state.Profile.LastUsed; name != "" {
		return chromiumExistingProfileFolder(root, name)
	}
	if len(state.Profile.LastActive) == 1 {
		return chromiumExistingProfileFolder(root, state.Profile.LastActive[0])
	}
	if len(state.Profile.InfoCache) == 1 {
		for name := range state.Profile.InfoCache {
			return chromiumExistingProfileFolder(root, name)
		}
	}
	return ""
}

func chromiumExistingProfileFolder(root, name string) string {
	if name == "" || name == "." || name == ".." || strings.TrimSpace(name) != name ||
		strings.TrimRight(name, ".") != name || strings.ContainsAny(name, `\/:*?"<>|`+"\x00\r\n\t") ||
		strings.EqualFold(name, "System Profile") || strings.EqualFold(name, "Guest Profile") {
		return ""
	}
	info, err := os.Lstat(filepath.Join(root, name))
	if err != nil || !info.IsDir() {
		return ""
	}
	return name
}
