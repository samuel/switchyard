package command

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Keys are written as Bubble Tea names them: modifiers in the order ctrl, alt, shift,
// joined with "+", then the key: "f5", "shift+f8", "alt+c", "ctrl+r", "space", "*". A
// sequence (chord) separates keys with spaces: "esc 5".

var modifiers = []string{"ctrl", "alt", "shift", "meta", "hyper", "super"}

var namedKeys = map[string]string{
	"enter": "enter", "return": "enter",
	"tab":       "tab",
	"backspace": "backspace", "bs": "backspace",
	"esc": "esc", "escape": "esc",
	"space":  "space",
	"up":     "up",
	"down":   "down",
	"left":   "left",
	"right":  "right",
	"insert": "insert", "ins": "insert",
	"delete": "delete", "del": "delete",
	"home": "home",
	"end":  "end",
	"pgup": "pgup", "pageup": "pgup",
	"pgdown": "pgdown", "pagedown": "pgdown", "pgdn": "pgdown",
}

// ParseKey returns the canonical form of one key, accepting "+" or "-" after modifier
// names and any case for names: "Shift-F8" is "shift+f8".
func ParseKey(s string) (string, error) {
	rest := s
	var mods []string
	for {
		found := false
		for _, m := range modifiers {
			if len(rest) > len(m)+1 && strings.EqualFold(rest[:len(m)], m) && (rest[len(m)] == '+' || rest[len(m)] == '-') {
				mods = append(mods, m)
				rest = rest[len(m)+1:]
				found = true
				break
			}
		}
		if !found {
			break
		}
	}
	var name string
	switch lower := strings.ToLower(rest); {
	case rest == "":
		return "", fmt.Errorf("key %q: no key after the modifiers", s)
	case utf8.RuneCountInString(rest) == 1:
		// With modifiers a letter is reported unshifted; alone, "A" is its own key.
		name = rest
		if len(mods) > 0 {
			name = lower
		}
		if rest == " " {
			name = "space"
		}
	case namedKeys[lower] != "":
		name = namedKeys[lower]
	case lower[0] == 'f':
		n, err := strconv.Atoi(lower[1:])
		if err != nil || n < 1 || n > 24 {
			return "", fmt.Errorf("unknown key %q", s)
		}
		name = lower
	default:
		return "", fmt.Errorf("unknown key %q", s)
	}
	var b strings.Builder
	for _, m := range modifiers {
		if slices.Contains(mods, m) {
			b.WriteString(m + "+")
		}
	}
	b.WriteString(name)
	return b.String(), nil
}

// ParseSeq returns the canonical form of a key sequence such as "Esc 5".
func ParseSeq(s string) (string, error) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return "", fmt.Errorf("empty key %q", s)
	}
	for i, f := range fields {
		k, err := ParseKey(f)
		if err != nil {
			return "", err
		}
		fields[i] = k
	}
	return strings.Join(fields, " "), nil
}

// Display formats a canonical key sequence for people: "Shift-F8", "Esc 5", "Ctrl-R".
func Display(seq string) string {
	keys := strings.Fields(seq)
	for i, k := range keys {
		parts := strings.Split(k, "+")
		if k == "+" || strings.HasSuffix(k, "++") {
			parts = append(strings.Split(strings.TrimSuffix(k, "++"), "+"), "+")
			if k == "+" {
				parts = []string{"+"}
			}
		}
		for j, p := range parts {
			switch {
			case utf8.RuneCountInString(p) == 1 && len(parts) > 1:
				parts[j] = strings.ToUpper(p)
			case utf8.RuneCountInString(p) == 1:
			case len(p) > 1 && p[0] == 'f' && p[1] >= '0' && p[1] <= '9':
				parts[j] = strings.ToUpper(p)
			case p == "pgup":
				parts[j] = "PgUp"
			case p == "pgdown":
				parts[j] = "PgDn"
			default:
				parts[j] = strings.ToUpper(p[:1]) + p[1:]
			}
		}
		keys[i] = strings.Join(parts, "-")
	}
	return strings.Join(keys, " ")
}
