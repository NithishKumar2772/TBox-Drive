package virtualdrive

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/NithishKumar2772/TBox-Drive/internal/providers/terabox"
	"golang.org/x/text/unicode/norm"
)

var (
	ErrUnsupported            = errors.New("Windows virtual drives require Windows and WinFsp")
	ErrFolderCreateUnsupported = errors.New("TeraBox Open Platform does not currently document folder creation for this application")
	ErrInvalidVirtualPath      = errors.New("invalid virtual-drive path")
)

const (
	maxVirtualPathBytes      = 4096
	maxVirtualComponentBytes = 240
	forbiddenVirtualChars    = `<>:"/\\|?*`
)

type APIClientFactory func(context.Context) (*terabox.APIClient, error)

type Status struct {
	Mounted    bool   `json:"mounted"`
	Mountpoint string `json:"mountpoint,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Mode       string `json:"mode,omitempty"`
	Message    string `json:"message"`
}

// NormalizeVirtualPath returns a normalized path beneath the mounted TeraBox
// root. It accepts either slash convention from filesystem callbacks but
// rejects traversal, ambiguous separators and names that Windows cannot store.
// Unicode names are normalized to NFC to avoid duplicate path spellings.
func NormalizeVirtualPath(name string) (string, error) {
	if name == "" || name == "/" || name == "\\" {
		return "", nil
	}
	if !utf8.ValidString(name) {
		return "", invalidVirtualPath("path is not valid UTF-8")
	}

	name = strings.ReplaceAll(name, "\\", "/")
	if strings.ContainsRune(name, '\x00') {
		return "", invalidVirtualPath("path contains a NUL character")
	}
	if strings.HasPrefix(name, "//") {
		return "", invalidVirtualPath("UNC paths are not allowed")
	}
	name = strings.TrimPrefix(name, "/")
	if name == "" {
		return "", nil
	}
	if strings.HasSuffix(name, "/") {
		name = strings.TrimSuffix(name, "/")
	}
	if strings.HasSuffix(name, "/") {
		return "", invalidVirtualPath("empty path component")
	}

	components := strings.Split(name, "/")
	for i, component := range components {
		if component == "" || component == "." || component == ".." {
			return "", invalidVirtualPath("empty or traversal path component")
		}
		component = norm.NFC.String(component)
		if len(component) > maxVirtualComponentBytes {
			return "", invalidVirtualPath("path component exceeds %d bytes", maxVirtualComponentBytes)
		}
		if strings.HasSuffix(component, ".") || strings.HasSuffix(component, " ") {
			return "", invalidVirtualPath("trailing dots and spaces are not allowed")
		}
		for _, character := range component {
			if unicode.IsControl(character) || unicode.Is(unicode.Bidi_Control, character) ||
				strings.ContainsRune(forbiddenVirtualChars, character) {
				return "", invalidVirtualPath("path component contains a non-portable character")
			}
		}
		if isWindowsReservedVirtualName(component) {
			return "", invalidVirtualPath("Windows device names are not allowed")
		}
		components[i] = component
	}

	normalized := strings.Join(components, "/")
	if len(normalized) > maxVirtualPathBytes {
		return "", invalidVirtualPath("path exceeds %d bytes", maxVirtualPathBytes)
	}
	return normalized, nil
}

func isWindowsReservedVirtualName(component string) bool {
	stem := component
	if index := strings.IndexByte(stem, '.'); index >= 0 {
		stem = stem[:index]
	}
	stem = strings.ToUpper(stem)
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CLOCK$":
		return true
	}
	characters := []rune(stem)
	if len(characters) != 4 || (string(characters[:3]) != "COM" && string(characters[:3]) != "LPT") {
		return false
	}
	switch characters[3] {
	case '1', '2', '3', '4', '5', '6', '7', '8', '9', '\u00b9', '\u00b2', '\u00b3':
		return true
	default:
		return false
	}
}

func invalidVirtualPath(format string, values ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidVirtualPath, fmt.Sprintf(format, values...))
}

// ValidateAccountDisconnect prevents removing credentials for an account whose
// virtual drive is still mounted. If the mounted account is unknown, fail closed.
func ValidateAccountDisconnect(status Status, mountedAccountID, accountID string) error {
	if strings.TrimSpace(accountID) == "" {
		return errors.New("account ID is required")
	}
	if status.Mounted && (mountedAccountID == "" || mountedAccountID == accountID) {
		return errors.New("unmount the TeraBox virtual drive before disconnecting this account")
	}
	return nil
}
