package appdirs

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

func isTerminalControlRune(r rune, allowLineWhitespace bool) bool {
	if r < 0x20 {
		if allowLineWhitespace && (r == '\n' || r == '\t') {
			return false
		}
		return true
	}
	if r == 0x7f {
		return true
	}
	return r >= 0x80 && r <= 0x9f
}

// SanitizeTerminalText escapes all C0 control characters (except \n and \t),
// DEL (0x7F), and C1 control characters (U+0080..U+009F, e.g. 8-bit CSI U+009B)
// into unambiguous \uXXXX ASCII escape sequences to prevent ANSI/terminal escape
// injection in diagnostic output while preserving valid UTF-8 text.
func SanitizeTerminalText(s string) string {
	return sanitizeTerminal(s, true)
}

// SanitizeTerminalLine escapes all C0 (including \r, \n, \t), DEL (0x7F), and
// C1 (U+0080..U+009F) control characters into \uXXXX sequences for safe single-line
// CLI and log output.
func SanitizeTerminalLine(s string) string {
	return sanitizeTerminal(s, false)
}

func sanitizeTerminal(s string, allowLineWhitespace bool) string {
	needsEscape := false
	for _, r := range s {
		if isTerminalControlRune(r, allowLineWhitespace) {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		if isTerminalControlRune(r, allowLineWhitespace) {
			fmt.Fprintf(&b, `\u%04x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// SanitizeTerminalJSON escapes any raw DEL (0x7F), C1 control characters
// (U+0080..U+009F), or non-whitespace C0 bytes in serialized JSON into valid
// RFC 8259 \uXXXX JSON escapes so JSON written to terminals cannot inject
// ANSI/C1 control sequences (Go's encoding/json escapes C0 but emits raw 0x7F
// and U+0080..U+009F).
func SanitizeTerminalJSON(raw []byte) []byte {
	needsEscape := false
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			needsEscape = true
			break
		}
		i += size
	}
	if !needsEscape {
		return raw
	}
	var b bytes.Buffer
	b.Grow(len(raw) + 16)
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			b.Write(raw[i : i+size])
		}
		i += size
	}
	return b.Bytes()
}
