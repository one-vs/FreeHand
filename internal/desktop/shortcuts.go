package desktop

import (
	"errors"
	"regexp"
	"strings"

	"github.com/wailsapp/wails/v2/pkg/menu/keys"
)

// shortcutNames are the actions a person may give their own keys.
var shortcutNames = map[string]bool{"new": true, "switcher": true, "settings": true, "sidebar": true,
	"files": true, "git": true, "terminal": true, "tasks": true, "health": true, "panel": true}

var shortcutForm = regexp.MustCompile(`^(?:Mod\+)?(?:Alt\+)?(?:Shift\+)?[A-Z0-9,./;` + "`" + `=-]$`)

// reservedKeys stay the system's and the editor's own.
var reservedKeys = map[string]bool{"Mod+Q": true, "Mod+W": true, "Mod+R": true, "Mod+L": true, "Mod+T": true,
	"Mod+C": true, "Mod+V": true, "Mod+X": true, "Mod+Z": true, "Mod+A": true}

// ErrShortcut is a shortcut set that is refused.
var ErrShortcut = errors.New("invalid or conflicting shortcut")

// ValidShortcuts checks a set of shortcuts from the page: known actions, keys
// like "Mod+Shift+K" with at least one modifier, none twice, none reserved.
func ValidShortcuts(set map[string]string) error {
	seen := map[string]bool{}
	for name, key := range set {
		if !shortcutNames[name] || !shortcutForm.MatchString(key) || !strings.Contains(key, "+") ||
			reservedKeys[key] || seen[key] {
			return ErrShortcut
		}
		seen[key] = true
	}
	return nil
}

// Accelerator turns a shortcut ("Mod+Alt+1") into the menu's; nil for one that
// cannot be.
func Accelerator(shortcut string) *keys.Accelerator {
	parts := strings.Split(shortcut, "+")
	key := parts[len(parts)-1]
	if key == "" {
		return nil
	}
	a := &keys.Accelerator{Key: strings.ToLower(key)}
	for _, m := range parts[:len(parts)-1] {
		switch m {
		case "Mod", "CmdOrCtrl":
			a.Modifiers = append(a.Modifiers, keys.CmdOrCtrlKey)
		case "Alt":
			a.Modifiers = append(a.Modifiers, keys.OptionOrAltKey)
		case "Shift":
			a.Modifiers = append(a.Modifiers, keys.ShiftKey)
		case "Ctrl":
			a.Modifiers = append(a.Modifiers, keys.ControlKey)
		default:
			return nil
		}
	}
	return a
}
