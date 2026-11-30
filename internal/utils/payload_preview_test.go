package utils

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestRoutePreview_EscapesAndBounds pins the untrusted routing-key
// logging defense: publisher-controlled keys can carry CR/LF and
// terminal escapes (AMQP shortstr allows arbitrary octets), which must
// render escaped so a crafted key cannot forge log lines for consumers
// using their own slog handler; pathological keys are length-capped.
func TestRoutePreview_EscapesAndBounds(t *testing.T) {
	got := RoutePreview("a\n2026-08-31 INFO forged line\x1b[31m")
	if strings.Contains(got, "\n") || strings.Contains(got, "\x1b") {
		t.Fatalf("RoutePreview = %q, raw control bytes must not survive", got)
	}
	if !strings.Contains(got, `\n`) {
		t.Fatalf("RoutePreview = %q, want the newline visibly escaped", got)
	}
	long := strings.Repeat("k", 300)
	if got := RoutePreview(long); len(got) > 140 {
		t.Fatalf("RoutePreview(long) = %d bytes, want capped", len(got))
	}
}

// TestIdentifierPreview_KeepsShortIdsAndBoundsLongOnes: an ordinary id
// stays readable, a huge or control-laden one is cut to an escaped prefix
// with its full length alongside.
func TestIdentifierPreview_KeepsShortIdsAndBoundsLongOnes(t *testing.T) {
	if got, want := IdentifierPreview("od:match:7"), `"od:match:7" (len=10)`; got != want {
		t.Fatalf("IdentifierPreview(short) = %s, want %s", got, want)
	}
	long := "a\n" + strings.Repeat("b", 1<<20)
	got := IdentifierPreview(long)
	if len(got) > 2*identifierPreviewBytes+32 {
		t.Fatalf("IdentifierPreview is %d bytes for a %d byte id", len(got), len(long))
	}
	if strings.ContainsAny(got, "\n\r") || !strings.Contains(got, `\n`) {
		t.Fatalf("IdentifierPreview = %q, want control bytes escaped", got)
	}
	if !strings.HasSuffix(got, "(len=1048578)") {
		t.Fatalf("IdentifierPreview = %q, want the full length", got)
	}
}

// TestIdentifierPreview_EscapesControlBytes: the value is publisher-
// controlled, so a CR/LF, an ESC (terminal escape sequence) or a NUL in it
// must never reach a log line raw — for consumers that supply their own
// slog handler the escaping is the only defense against forged lines.
func TestIdentifierPreview_EscapesControlBytes(t *testing.T) {
	got := IdentifierPreview("od:match:1\r\n2026-10-28 INFO forged\x1b[31m\x00tail")
	for _, raw := range []string{"\r", "\n", "\x1b", "\x00"} {
		if strings.Contains(got, raw) {
			t.Fatalf("IdentifierPreview = %q carries the raw byte %q", got, raw)
		}
	}
	for _, escaped := range []string{`\r`, `\n`, `\x1b`, `\x00`} {
		if !strings.Contains(got, escaped) {
			t.Fatalf("IdentifierPreview = %q, want %s visibly escaped", got, escaped)
		}
	}
}

func TestErrorPreview_NilAndShortAreQuotedVerbatim(t *testing.T) {
	if got := ErrorPreview(nil); got != `""` {
		t.Fatalf("ErrorPreview(nil) = %s", got)
	}
	if got, want := ErrorPreview(errors.New("xml: bad thing")), `"xml: bad thing"`; got != want {
		t.Fatalf("ErrorPreview(short) = %s, want %s", got, want)
	}
}

func TestErrorPreview_BoundaryAndCut(t *testing.T) {
	exact := strings.Repeat("e", errorPreviewBytes)
	if got, want := ErrorPreview(errors.New(exact)), `"`+exact+`"`; got != want {
		t.Fatalf("ErrorPreview(%d bytes) = %.40s..., want it whole and quoted", len(exact), got)
	}
	long := strings.Repeat("e", errorPreviewBytes) + strings.Repeat("f", 1<<20)
	got := ErrorPreview(errors.New(long))
	want := `"` + strings.Repeat("e", errorPreviewBytes) + `"… (len=1048832)`
	if got != want {
		t.Fatalf("ErrorPreview(long) = %.60s... (%d bytes), want the first %d bytes and the original length", got, len(got), errorPreviewBytes)
	}
}

// CR, LF, ESC and NUL never reach the output raw, in the short branch and in
// the cut one: an error text can carry a payload value.
func TestErrorPreview_EscapesControlBytes(t *testing.T) {
	nasty := "a\r\n2026-10-28 INFO forged\x1b[31m\x00tail"
	for name, text := range map[string]string{
		"short": nasty,
		"cut":   nasty + strings.Repeat("z", 1<<10),
	} {
		got := ErrorPreview(errors.New(text))
		for _, raw := range []string{"\r", "\n", "\x1b", "\x00"} {
			if strings.Contains(got, raw) {
				t.Errorf("%s: ErrorPreview = %q carries the raw byte %q", name, got, raw)
			}
		}
		for _, escaped := range []string{`\r`, `\n`, `\x1b`, `\x00`} {
			if !strings.Contains(got, escaped) {
				t.Errorf("%s: ErrorPreview = %q, want %s visibly escaped", name, got, escaped)
			}
		}
	}
}

// A cut in the middle of a multi-byte sequence leaves an invalid byte, which
// strconv.Quote renders as a \x escape: the output stays valid UTF-8.
func TestErrorPreview_CutInsideARuneStaysValid(t *testing.T) {
	text := strings.Repeat("a", errorPreviewBytes-1) + "é" + "tail" // 'é' is 2 bytes: cut after its first
	got := ErrorPreview(errors.New(text))
	if !utf8.ValidString(got) {
		t.Fatalf("ErrorPreview = %q is not valid UTF-8", got)
	}
	if !strings.Contains(got, `\xc3"…`) {
		t.Fatalf("ErrorPreview = ...%q, want the cut byte escaped as \\xc3", got[len(got)-20:])
	}
}
