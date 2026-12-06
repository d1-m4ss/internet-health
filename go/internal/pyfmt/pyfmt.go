// Package pyfmt reproduces the few Python behaviours the API contract depends on.
package pyfmt

import (
	"fmt"
	"html"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Int is Python's int(str): surrounding whitespace, an optional sign, digits with single underscores between them.
func Int(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" || s[0] == '_' || s[len(s)-1] == '_' || strings.Contains(s, "__") {
		return 0, false
	}
	digits := strings.ReplaceAll(s, "_", "")
	var b strings.Builder
	for _, r := range digits {
		d, ok := decimalDigit(r)
		if !ok {
			return 0, false
		}
		b.WriteByte(byte('0' + d))
	}
	n, err := strconv.ParseInt(b.String(), 10, 64)
	if err != nil {
		n = 1 << 62 // beyond int64: every caller only compares such values, so a clamp behaves like Python's big int
	}
	if neg {
		n = -n
	}
	return n, true
}

// decimalDigit is the digit value of any Unicode decimal digit (Python's int() accepts them all).
func decimalDigit(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	if r < 0x80 || !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	start := r
	for unicode.Is(unicode.Nd, start-1) {
		start--
	}
	return int(r-start) % 10, true
}

// Float is repr(float) of Python (1.0, 0.1, 1e-05, 1e+16, inf, nan).
func Float(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	mant, expS, _ := strings.Cut(e, "e")
	exp, _ := strconv.Atoi(expS)
	if exp < -4 || exp >= 16 {
		sign := "+"
		if exp < 0 {
			sign = "-"
			exp = -exp
		}
		return fmt.Sprintf("%se%s%02d", mant, sign, exp)
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// ISO is datetime.fromtimestamp(ts, utc).isoformat().
func ISO(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05") + "+00:00" }

// ISOAny is ISO for a stored timestamp that may be an integer or (in a hand-edited database) a REAL.
func ISOAny(v any) string {
	if f, ok := v.(float64); ok {
		whole := math.Floor(f)
		micro := int64(math.Round((f - whole) * 1e6))
		t := time.Unix(int64(whole), micro*1000).UTC()
		out := t.Format("2006-01-02T15:04:05")
		if micro != 0 {
			out += fmt.Sprintf(".%06d", t.Nanosecond()/1000)
		}
		return out + "+00:00"
	}
	n, _ := v.(int64)
	return ISO(n)
}

// BadRequestHTML is the body werkzeug sends for BadRequest(description).
func BadRequestHTML(description string) string {
	return "<!doctype html>\n<html lang=en>\n<title>400 Bad Request</title>\n<h1>Bad Request</h1>\n<p>" +
		html.EscapeString(description) + "</p>\n"
}

// CSVSafe is the formula-injection guard of the CSV export: the value starts with = + - @ (after Python's lstrip()
// whitespace) or with a tab, CR or LF.
func CSVSafe(v string) string {
	trimmed := strings.TrimLeftFunc(v, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
	if trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) || strings.HasPrefix(v, "\t") || strings.HasPrefix(v, "\r") || strings.HasPrefix(v, "\n") {
		return "'" + v
	}
	return v
}

// HTMLEscape is markupsafe.escape (what werkzeug puts into error pages).
func HTMLEscape(s string) string { return html.EscapeString(s) }

// Strip is Python's str.strip(): Unicode white space plus the separators U+001C..U+001F.
func Strip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}
