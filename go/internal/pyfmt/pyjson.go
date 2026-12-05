package pyfmt

import (
	"fmt"
	"strings"
	"unicode/utf16"
)

// JSONString is json.dumps(str) with the default ensure_ascii=True.
func JSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || (r >= 0x7f && r < 0x10000) && r > 0x7e:
			fmt.Fprintf(&b, `\u%04x`, r)
		case r >= 0x10000:
			a, c := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, a, c)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// JSONStrings is json.dumps(list of str): ", " between items.
func JSONStrings(list []string) string {
	parts := make([]string, len(list))
	for i, s := range list {
		parts[i] = JSONString(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
