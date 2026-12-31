package rawui

import (
	"fmt"
	"strings"
)

// reservedPrefixKeys cannot be the prefix: the first two are commands that
// follow the prefix, the rest are what terminals send for ordinary keys.
var reservedPrefixKeys = map[byte]string{
	0x04: "the YMODEM download command",
	0x15: "the YMODEM upload command",
	0x08: "Backspace on some terminals",
	0x09: "Tab",
	0x0a: "Enter on some terminals",
	0x0d: "Enter",
}

// ParsePrefixKey parses a control key written as "C-a", "^A" or "<C-a>".
// It accepts C-a through C-z and C-\, C-], C-^, C-_.
func ParsePrefixKey(s string) (byte, error) {
	spec := strings.TrimSpace(s)
	if strings.HasPrefix(spec, "<") && strings.HasSuffix(spec, ">") {
		spec = spec[1 : len(spec)-1]
	}
	var key string
	switch {
	case len(spec) == 3 && (spec[:2] == "C-" || spec[:2] == "c-"):
		key = spec[2:]
	case len(spec) == 2 && spec[0] == '^':
		key = spec[1:]
	default:
		return 0, fmt.Errorf("invalid prefix key %q: want a control key such as C-a", s)
	}
	c := key[0]
	var b byte
	switch {
	case c >= 'a' && c <= 'z':
		b = c - 'a' + 1
	case c >= 'A' && c <= 'Z':
		b = c - 'A' + 1
	case strings.IndexByte(`\]^_`, c) >= 0:
		b = c - 0x40
	default:
		return 0, fmt.Errorf("invalid prefix key %q: want a control key such as C-a", s)
	}
	if reason, ok := reservedPrefixKeys[b]; ok {
		return 0, fmt.Errorf("prefix key %s is %s", prefixLabel(b), reason)
	}
	return b, nil
}

// prefixLabel writes a control key the way help and the status bar show it:
// "<C-p>".
func prefixLabel(key byte) string {
	if key >= 1 && key <= 26 {
		return fmt.Sprintf("<C-%c>", 'a'+key-1)
	}
	return fmt.Sprintf("<C-%c>", key+0x40)
}
