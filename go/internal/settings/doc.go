package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/d1-m4ss/internet-health/internal/pyfmt"
)

// Doc is a JSON object that keeps the key order of the file, like a Python dict (insertion order, update in place).
type Doc struct {
	Keys []string
	M    map[string]any
}

// NewDoc is an empty object.
func NewDoc() *Doc { return &Doc{M: map[string]any{}} }

// ReadDoc is _read_json: the file as an object, an empty one when it is missing, unreadable, damaged or not an object.
func ReadDoc(path string) *Doc {
	raw, err := os.ReadFile(path)
	if err != nil {
		return NewDoc()
	}
	d := NewDoc()
	if !utf8.Valid(raw) || bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) || !json.Valid(raw) { // Python: read_text() / json.loads fail on these
		return d
	}
	for _, k := range KeyOrder(raw) {
		d.Keys = append(d.Keys, k)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil || m == nil {
		return NewDoc()
	}
	d.M = m
	return d
}

// Set adds or replaces a value (a new key goes last).
func (d *Doc) Set(key string, v any) {
	if _, ok := d.M[key]; !ok {
		d.Keys = append(d.Keys, key)
	}
	d.M[key] = v
}

// Delete removes a key if present.
func (d *Doc) Delete(key string) {
	if _, ok := d.M[key]; !ok {
		return
	}
	delete(d.M, key)
	for i, k := range d.Keys {
		if k == key {
			d.Keys = append(d.Keys[:i], d.Keys[i+1:]...)
			break
		}
	}
}

// Get returns the value.
func (d *Doc) Get(key string) (any, bool) { v, ok := d.M[key]; return v, ok }

// Marshal is json.dump(obj, indent=2) followed by a newline.
func (d *Doc) Marshal() []byte {
	var b strings.Builder
	dump(&b, d, 0)
	b.WriteByte('\n')
	return []byte(b.String())
}

// Write stores the object atomically with mode 0600.
func (d *Doc) Write(path string) error { return WriteFileAtomic(path, d.Marshal(), 0o600) }

func dump(b *strings.Builder, v any, level int) {
	pad := strings.Repeat("  ", level+1)
	end := strings.Repeat("  ", level)
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(map[bool]string{true: "true", false: "false"}[x])
	case string:
		b.WriteString(pyfmt.JSONString(x))
	case json.Number:
		b.WriteString(string(x))
	case int:
		fmt.Fprint(b, x)
	case int64:
		fmt.Fprint(b, x)
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) {
			b.WriteString("null")
		} else {
			b.WriteString(pyfmt.Float(x))
		}
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[\n")
		for i, e := range x {
			b.WriteString(pad)
			dump(b, e, level+1)
			if i < len(x)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString(end + "]")
	case map[string]any:
		d := &Doc{M: x}
		for k := range x {
			d.Keys = append(d.Keys, k)
		}
		sortStrings(d.Keys)
		dump(b, d, level)
	case *Doc:
		if len(x.Keys) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, k := range x.Keys {
			b.WriteString(pad + pyfmt.JSONString(k) + ": ")
			dump(b, x.M[k], level+1)
			if i < len(x.Keys)-1 {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		b.WriteString(end + "}")
	default:
		b.WriteString("null")
	}
}
