package codingagents

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// orderedEntry is a key/value pair inside an orderedObject.
type orderedEntry struct {
	key   string
	value any
}

// orderedObject serializes as a JSON object preserving insertion order,
// matching Vert.x JsonObject.encode() (no HTML escaping of <, >, &).
// It is used wherever rendered JSON is interpolated into CLI flags, scripts,
// or launch records whose key order is part of the contract.
type orderedObject struct {
	entries []orderedEntry
}

func newOrderedObject() *orderedObject {
	return &orderedObject{}
}

func (o *orderedObject) set(key string, value any) *orderedObject {
	for i := range o.entries {
		if o.entries[i].key == key {
			o.entries[i].value = value
			return o
		}
	}
	o.entries = append(o.entries, orderedEntry{key: key, value: value})
	return o
}

func (o *orderedObject) get(key string) (any, bool) {
	if o == nil {
		return nil, false
	}
	for _, e := range o.entries {
		if e.key == key {
			return e.value, true
		}
	}
	return nil, false
}

func (o *orderedObject) has(key string) bool {
	_, ok := o.get(key)
	return ok
}

func (o *orderedObject) keys() []string {
	if o == nil {
		return nil
	}
	out := make([]string, len(o.entries))
	for i, e := range o.entries {
		out[i] = e.key
	}
	return out
}

func (o *orderedObject) clone() *orderedObject {
	if o == nil {
		return nil
	}
	cp := &orderedObject{entries: make([]orderedEntry, len(o.entries))}
	for i, e := range o.entries {
		if child, ok := e.value.(*orderedObject); ok {
			cp.entries[i] = orderedEntry{key: e.key, value: child.clone()}
		} else {
			cp.entries[i] = e
		}
	}
	return cp
}

func (o *orderedObject) len() int {
	if o == nil {
		return 0
	}
	return len(o.entries)
}

func (o *orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, e := range o.entries {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := marshalNoEscape(e.key)
		if err != nil {
			return nil, err
		}
		vb, err := marshalNoEscape(e.value)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func (o *orderedObject) encode() string {
	b, err := marshalNoEscape(o)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// sortedStringMapObject encodes map[string]string with keys sorted alphabetically.
func sortedStringMapObject(m map[string]string) *orderedObject {
	obj := newOrderedObject()
	for _, k := range slices.Sorted(maps.Keys(m)) {
		obj.set(k, m[k])
	}
	return obj
}

// shellQuote performs POSIX single-quoting safe for any content.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// urlEncodeRFC3986 percent-encodes value for a URL's userinfo component.
// Unreserved characters (A-Za-z0-9-_.~) stay literal; everything else becomes %XX.
func urlEncodeRFC3986(value string) string {
	var sb strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if (b >= 'A' && b <= 'Z') ||
			(b >= 'a' && b <= 'z') ||
			(b >= '0' && b <= '9') ||
			b == '-' || b == '_' || b == '.' || b == '~' {
			sb.WriteByte(b)
		} else {
			fmt.Fprintf(&sb, "%%%02X", b)
		}
	}
	return sb.String()
}

// decodeJSONObjectOrdered decodes a JSON object into a map[string]any and ordered keys.
// Used when preserving key order of external JSON objects (e.g. settings.json).
func decodeJSONObjectOrdered(raw string) (*orderedObject, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	return readOrderedObject(dec)
}

func readOrderedObject(dec *json.Decoder) (*orderedObject, error) {
	obj := newOrderedObject()
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("expected object key string")
		}
		val, err := readOrderedValue(dec)
		if err != nil {
			return nil, err
		}
		obj.set(key, val)
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return obj, nil
}

func readOrderedValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		return readOrderedObject(dec)
	case '[':
		var arr []any
		for dec.More() {
			elem, err := readOrderedValue(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return arr, nil
	default:
		return nil, fmt.Errorf("unexpected delimiter: %v", delim)
	}
}
