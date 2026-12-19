package appdirs

import (
	"encoding/json"
	"strings"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestSanitizeTerminalTextAndLine(t *testing.T) {
	in := "ok\x07\x1b[31mred\x1b[0m\rspoof\x7f\u0080\u009b31mCSI\u009dOSC中文\nline2\tok"

	gotText := SanitizeTerminalText(in)
	for _, forbidden := range []string{"\x07", "\x1b", "\r", "\x7f", "\u0080", "\u009b", "\u009d"} {
		if strings.Contains(gotText, forbidden) {
			t.Fatalf("SanitizeTerminalText retained control sequence %q in %q", forbidden, gotText)
		}
	}
	for _, want := range []string{`\u0007`, `\u001b[31m`, `\u000d`, `\u007f`, `\u0080`, `\u009b`, `\u009d`, "中文\nline2\tok"} {
		if !strings.Contains(gotText, want) {
			t.Fatalf("SanitizeTerminalText missing %q in %q", want, gotText)
		}
	}

	gotLine := SanitizeTerminalLine(in)
	if strings.ContainsAny(gotLine, "\r\n\t\x07\x1b\x7f") || strings.Contains(gotLine, "\u009b") {
		t.Fatalf("SanitizeTerminalLine retained raw control/newline char: %q", gotLine)
	}
	if !strings.Contains(gotLine, `中文\u000aline2\u0009ok`) {
		t.Fatalf("SanitizeTerminalLine = %q", gotLine)
	}
}

func TestSanitizeTerminalJSONEscapesDELAndC1(t *testing.T) {
	payload := struct {
		Msg string `json:"msg"`
	}{
		Msg: "title \x1b[31m \x07 \x7f \u009b31m \u009d中文",
	}
	raw, err := json.Marshal(payload)
	testutil.NoError(t, err)
	safe := SanitizeTerminalJSON(raw)
	s := string(safe)
	for _, rawCtrl := range []string{"\x1b", "\x07", "\x7f", "\u009b", "\u009d"} {
		if strings.Contains(s, rawCtrl) {
			t.Fatalf("SanitizeTerminalJSON leaked raw control char %q in %s", rawCtrl, s)
		}
	}
	for _, want := range []string{`\u001b`, `\u0007`, `\u007f`, `\u009b`, `\u009d`, "中文"} {
		if !strings.Contains(s, want) {
			t.Fatalf("SanitizeTerminalJSON missing %q in %s", want, s)
		}
	}
	// Output must remain 100% valid JSON and decode back losslessly.
	var decoded struct {
		Msg string `json:"msg"`
	}
	if err := json.Unmarshal(safe, &decoded); err != nil {
		t.Fatalf("SanitizeTerminalJSON broke JSON validity: %v (%s)", err, s)
	}
	if decoded.Msg != payload.Msg {
		t.Fatalf("decoded = %q, want %q", decoded.Msg, payload.Msg)
	}
}
