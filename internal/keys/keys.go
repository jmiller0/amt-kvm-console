// Package keys maps key names, X11 keysyms (RFB) and DOM KeyboardEvent codes (kvmd).
package keys

import (
	"fmt"
	"sort"
	"strings"
)

// Named keys accepted by the agent API.
var named = map[string]uint32{
	"enter": 0xFF0D, "return": 0xFF0D, "esc": 0xFF1B, "escape": 0xFF1B, "tab": 0xFF09,
	"backspace": 0xFF08, "space": 0x20, "delete": 0xFFFF, "del": 0xFFFF, "insert": 0xFF63,
	"up": 0xFF52, "down": 0xFF54, "left": 0xFF51, "right": 0xFF53,
	"home": 0xFF50, "end": 0xFF57, "pgup": 0xFF55, "pageup": 0xFF55, "pgdn": 0xFF56, "pagedown": 0xFF56,
	"shift": 0xFFE1, "ctrl": 0xFFE3, "control": 0xFFE3, "alt": 0xFFE9, "win": 0xFFEB, "super": 0xFFEB, "meta": 0xFFEB,
	"rshift": 0xFFE2, "rctrl": 0xFFE4, "ralt": 0xFFEA,
	"printscreen": 0xFF61, "pause": 0xFF13, "menu": 0xFF67,
}

func init() {
	for n := 1; n <= 12; n++ {
		named[fmt.Sprintf("f%d", n)] = 0xFFBE + uint32(n) - 1
	}
}

// Names lists the accepted named keys.
func Names() []string {
	out := make([]string, 0, len(named))
	for k := range named {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Keysym resolves a key name or a single character to an X11 keysym.
func Keysym(name string) (uint32, error) {
	if r := []rune(name); len(r) == 1 && r[0] >= 0x20 && r[0] < 0x7F {
		return uint32(r[0]), nil
	}
	if k, ok := named[strings.ToLower(name)]; ok {
		return k, nil
	}
	return 0, fmt.Errorf("unknown key %q (named keys: %s, or one printable ASCII character)", name, strings.Join(Names(), " "))
}

// US layout: characters typed with shift held.
const shifted = `~!@#$%^&*()_+{}|:"<>?`

// NeedsShift reports whether a printable ASCII character needs shift on a US layout.
func NeedsShift(c rune) bool {
	return (c >= 'A' && c <= 'Z') || strings.ContainsRune(shifted, c)
}

// Shift is the left shift keysym.
const Shift = 0xFFE1

var domSpecial = map[uint32]string{
	0xFF0D: "Enter", 0xFF8D: "NumpadEnter", 0xFF1B: "Escape", 0xFF09: "Tab", 0xFE20: "Tab", 0xFF08: "Backspace",
	0x20: "Space", 0xFFFF: "Delete", 0xFF63: "Insert",
	0xFF52: "ArrowUp", 0xFF54: "ArrowDown", 0xFF51: "ArrowLeft", 0xFF53: "ArrowRight",
	0xFF50: "Home", 0xFF57: "End", 0xFF55: "PageUp", 0xFF56: "PageDown",
	0xFFE1: "ShiftLeft", 0xFFE2: "ShiftRight", 0xFFE3: "ControlLeft", 0xFFE4: "ControlRight",
	0xFFE9: "AltLeft", 0xFFEA: "AltRight", 0xFE03: "AltRight", 0xFFE7: "MetaLeft", 0xFFE8: "MetaRight",
	0xFFEB: "MetaLeft", 0xFFEC: "MetaRight", 0xFF61: "PrintScreen", 0xFF13: "Pause", 0xFF67: "ContextMenu",
	0xFFE5: "CapsLock", 0xFF14: "ScrollLock", 0xFF7F: "NumLock",
}

// US layout punctuation -> DOM code of the physical key.
var domPunct = map[rune]string{
	'`': "Backquote", '~': "Backquote", '-': "Minus", '_': "Minus", '=': "Equal", '+': "Equal",
	'[': "BracketLeft", '{': "BracketLeft", ']': "BracketRight", '}': "BracketRight",
	'\\': "Backslash", '|': "Backslash", ';': "Semicolon", ':': "Semicolon",
	'\'': "Quote", '"': "Quote", ',': "Comma", '<': "Comma", '.': "Period", '>': "Period",
	'/': "Slash", '?': "Slash",
	'!': "Digit1", '@': "Digit2", '#': "Digit3", '$': "Digit4", '%': "Digit5",
	'^': "Digit6", '&': "Digit7", '*': "Digit8", '(': "Digit9", ')': "Digit0",
}

// DOMCode maps a keysym to the DOM code of the US-layout physical key, or "".
func DOMCode(sym uint32) string {
	if c, ok := domSpecial[sym]; ok {
		return c
	}
	if sym >= 0xFFBE && sym <= 0xFFC9 {
		return fmt.Sprintf("F%d", sym-0xFFBE+1)
	}
	if sym < 0x80 {
		r := rune(sym)
		switch {
		case r >= 'a' && r <= 'z':
			return "Key" + strings.ToUpper(string(r))
		case r >= 'A' && r <= 'Z':
			return "Key" + string(r)
		case r >= '0' && r <= '9':
			return "Digit" + string(r)
		}
		return domPunct[r]
	}
	return ""
}
