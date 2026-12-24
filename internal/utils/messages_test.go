package utils

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
)

func TestMsgBlockBuilder_NewMsgBlockBuilder(t *testing.T) {
	builder := NewMsgBlockBuilder("prefix")
	if builder == nil {
		t.Fatal("NewMsgBlockBuilder() returned nil")
	}
	if builder.prefix != "prefix" {
		t.Errorf("NewMsgBlockBuilder().prefix = %q, want %q", builder.prefix, "prefix")
	}
	if len(builder.lines) != 0 {
		t.Errorf("NewMsgBlockBuilder().lines = %v, want empty", builder.lines)
	}
}

func TestMsgBlockBuilder_WriteString(t *testing.T) {
	builder := NewMsgBlockBuilder("")
	result := builder.WriteString("hello")
	if result != builder {
		t.Error("WriteString() should return the builder for chaining")
	}
	if builder.currentLine.String() != "hello" {
		t.Errorf("WriteString() currentLine = %q, want %q", builder.currentLine.String(), "hello")
	}

	// Test chaining
	builder.WriteString(" world").WriteString("!")
	if builder.currentLine.String() != "hello world!" {
		t.Errorf("WriteString() chaining failed, got %q", builder.currentLine.String())
	}
}

func TestMsgBlockBuilder_Writef(t *testing.T) {
	builder := NewMsgBlockBuilder("")
	result := builder.Writef("number: %d, string: %s", 42, "test")
	if result != builder {
		t.Error("Writef() should return the builder for chaining")
	}
	if builder.currentLine.String() != "number: 42, string: test" {
		t.Errorf("Writef() currentLine = %q, want %q", builder.currentLine.String(), "number: 42, string: test")
	}
}

func TestMsgBlockBuilder_WriteLn(t *testing.T) {
	builder := NewMsgBlockBuilder("> ")
	builder.WriteString("line1")
	builder.WriteLn()
	if builder.currentLine.Len() != 0 {
		t.Errorf("WriteLn() should reset currentLine, got %q", builder.currentLine.String())
	}
	if len(builder.lines) != 1 {
		t.Errorf("WriteLn() lines count = %d, want 1", len(builder.lines))
	}
	if builder.lines[0] != "line1" {
		t.Errorf("WriteLn() lines[0] = %q, want %q", builder.lines[0], "line1")
	}

	// Test WriteLn with arguments
	builder.WriteLn("arg1", "arg2")
	if len(builder.lines) != 2 {
		t.Errorf("WriteLn(args) lines count = %d, want 2", len(builder.lines))
	}
	if builder.lines[1] != "arg1arg2" {
		t.Errorf("WriteLn(args) lines[1] = %q, want %q", builder.lines[1], "arg1arg2")
	}
}

func TestMsgBlockBuilder_WriteLnf(t *testing.T) {
	builder := NewMsgBlockBuilder("> ")
	result := builder.WriteLnf("value=%d", 99)
	if result != builder {
		t.Error("WriteLnf() should return the builder for chaining")
	}
	if len(builder.lines) != 1 {
		t.Errorf("WriteLnf() lines count = %d, want 1", len(builder.lines))
	}
	if builder.lines[0] != "value=99" {
		t.Errorf("WriteLnf() lines[0] = %q, want %q", builder.lines[0], "value=99")
	}
}

func TestMsgBlockBuilder_String_Empty(t *testing.T) {
	builder := NewMsgBlockBuilder("> ")
	result := builder.String()
	if result != "" {
		t.Errorf("String() on empty builder = %q, want %q", result, "")
	}
}

func TestMsgBlockBuilder_String_SingleLine(t *testing.T) {
	builder := NewMsgBlockBuilder("> ")
	builder.WriteString("single line")
	result := builder.String()
	expected := "> single line"
	if result != expected {
		t.Errorf("String() = %q, want %q", result, expected)
	}
}

func TestMsgBlockBuilder_String_MultipleLines(t *testing.T) {
	builder := NewMsgBlockBuilder("> ")
	builder.WriteString("first").WriteLn()
	builder.WriteString("second").WriteLn()
	builder.WriteString("third")
	result := builder.String()

	lines := strings.Split(result, "\n")
	if len(lines) != 3 {
		t.Fatalf("String() produced %d lines, want 3: %q", len(lines), result)
	}

	if lines[0] != "> first" {
		t.Errorf("String() first line = %q, want %q", lines[0], "> first")
	}
	if lines[1] != TreeMidPrefix+"second" {
		t.Errorf("String() second line = %q, want %q", lines[1], TreeMidPrefix+"second")
	}
	if lines[2] != TreeFinalPrefix+"third" {
		t.Errorf("String() third line = %q, want %q", lines[2], TreeFinalPrefix+"third")
	}
}

func TestMsgBlockBuilder_String_OnlyWritesWithLn(t *testing.T) {
	builder := NewMsgBlockBuilder("> ")
	builder.WriteString("line1").WriteLn()
	builder.WriteString("line2") // No WriteLn - should be in currentLine
	result := builder.String()

	lines := strings.Split(result, "\n")
	if len(lines) != 2 {
		t.Fatalf("String() produced %d lines, want 2: %q", len(lines), result)
	}

	if lines[0] != "> line1" {
		t.Errorf("String() first line = %q, want %q", lines[0], "> line1")
	}
	if lines[1] != TreeFinalPrefix+"line2" {
		t.Errorf("String() second line = %q, want %q", lines[1], TreeFinalPrefix+"line2")
	}
}

func TestMsgBlockBuilder_Chaining(t *testing.T) {
	result := NewMsgBlockBuilder("").
		WriteString("a").
		Writef("-%d", 1).
		WriteLn().
		WriteString("b").
		WriteLnf("-%d", 2).
		WriteString("c").
		String()

	expected := TreeFinalPrefix + "c"
	if !strings.HasSuffix(result, expected) {
		t.Errorf("Chained String() = %q, expected to end with %q", result, expected)
	}
}

func TestTreePrefixConstants(t *testing.T) {
	if TreeFinalPrefix == "" {
		t.Error("TreeFinalPrefix should not be empty")
	}
	if TreeMidPrefix == "" {
		t.Error("TreeMidPrefix should not be empty")
	}
	if TreeFinalPrefix == TreeMidPrefix {
		t.Error("TreeFinalPrefix and TreeMidPrefix should be different")
	}
}

// TestSanitizeUTF8 pins the contract Bedrock imposes on every tool result:
// the output is always valid UTF-8, invalid runs collapse to a single U+FFFD
// (per-run, per the Ruler's ruling), and valid multi-byte text survives
// byte-for-byte.
func TestSanitizeUTF8(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"ascii untouched", "plain text", "plain text"},
		{"valid multi-byte untouched", "─ → 中書令 🏛", "─ → 中書令 🏛"},
		{"single invalid byte", "a\xffb", "a\uFFFDb"},
		{"invalid run collapses to one replacement", "a\xff\xfe\xfdb", "a\uFFFDb"},
		{"truncated multi-byte sequence", "ok\xe4\xb8", "ok\uFFFD"},
		{"lone invalid byte", "\xff", "\uFFFD"},
		{"boundaries preserved around a newline", "a\xff\nb", "a\uFFFD\nb"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeUTF8(tc.in)
			if !utf8.ValidString(got) {
				t.Fatalf("SanitizeUTF8(%q) = %q is not valid UTF-8", tc.in, got)
			}
			if got != tc.want {
				t.Errorf("SanitizeUTF8(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestSanitizeUTF8_ValidInputIsByteIdentical guards the cost of the fix: no
// valid string is ever rewritten, so the repair cannot silently corrupt CJK,
// box-drawing or emoji output that the court reads every day.
func TestSanitizeUTF8_ValidInputIsByteIdentical(t *testing.T) {
	for _, s := range []string{"", "ascii", "─ → 中書令 🏛", "日本語のテキスト", "émoji 🏛 ✓"} {
		if !utf8.ValidString(s) {
			t.Fatalf("test setup: fixture %q must be valid", s)
		}
		if got := SanitizeUTF8(s); got != s {
			t.Errorf("valid string mutated: got %q, want %q", got, s)
		}
	}
}

func TestGroupDigits(t *testing.T) {
	cases := map[int]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 21386: "21,386", 1234567: "1,234,567"}
	for in, want := range cases {
		if got := GroupDigits(in); got != want {
			t.Errorf("GroupDigits(%d) = %q, want %q", in, got, want)
		}
	}
}

// TestTruncateMiddle_ASCII pins the plain-ASCII behaviour: maxWidth is the
// rune budget, the head gets 1/3 and the tail 2/3 of what remains after the
// ellipsis, and a string that fits is returned untouched.
func TestTruncateMiddle_ASCII(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		maxWidth int
		want     string
	}{
		{"fits unchanged", "hello", 5, "hello"},
		{"empty", "", 5, ""},
		{"zero width", "hello", 0, ""},
		{"negative width", "hello", -3, ""},
		{"cuts to 1/3 and 2/3", "abcdefghij", 6, "a…ghij"},
		{"narrow width keeps prefix", "abcdefghij", 3, "abc"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateMiddle(tc.in, tc.maxWidth)
			if got != tc.want {
				t.Errorf("TruncateMiddle(%q, %d) = %q, want %q", tc.in, tc.maxWidth, got, tc.want)
			}
		})
	}
}

// TestTruncateMiddle_DisplayWidth guards the width contract: a double-width
// glyph occupies two cells, so counting runes would let the result overflow
// maxWidth. Every result must fit within maxWidth display columns and keep the
// ellipsis separator.
func TestTruncateMiddle_DisplayWidth(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		maxWidth int
	}{
		{"CJK only", "中書令中書令中書令中書令", 10},
		{"CJK mixed with ascii", "log: 中書令 尚書省 門下省 御史臺 done", 12},
		{"wide at both ends", "中abcdefghij令", 8},
		{"narrow width with wide glyph", "中書令", 3},
		{"fits unchanged", "中書令", 6},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := TruncateMiddle(tc.in, tc.maxWidth)
			if w := lipgloss.Width(got); w > tc.maxWidth {
				t.Errorf("TruncateMiddle(%q, %d) = %q has width %d, want <= %d",
					tc.in, tc.maxWidth, got, w, tc.maxWidth)
			}
			if tc.maxWidth >= 4 && lipgloss.Width(tc.in) > tc.maxWidth && !strings.Contains(got, "…") {
				t.Errorf("TruncateMiddle(%q, %d) = %q should keep the ellipsis separator",
					tc.in, tc.maxWidth, got)
			}
		})
	}
}
