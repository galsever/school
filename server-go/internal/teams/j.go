package teams

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
)

// M is decoded upstream JSON.
type M = map[string]any

// obj is m[k] as an object (empty when missing or another type).
func obj(m M, k string) M {
	if v, ok := m[k].(M); ok {
		return v
	}
	return M{}
}

// arr is m[k] as a list.
func arr(m M, k string) []any {
	v, _ := m[k].([]any)
	return v
}

// str is m[k] as a string ("" when missing or not a string).
func str(m M, k string) string {
	s, _ := m[k].(string)
	return s
}

// orNil is m[k] when it is present and not empty-ish for JSON null, else nil (Python's d.get(k)).
func orNil(m M, k string) any { return m[k] }

// pyStr is Python's str() for a JSON value.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// truthy is Python truthiness of a JSON value.
func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case M:
		return len(x) > 0
	}
	return true
}

// strOr is m[k] if it is a non-empty string, else the next key, ... (Python's a.get(x) or b.get(y)).
func firstStr(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return ""
}

func decode(b []byte) (M, error) {
	var m M
	if err := unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("bad JSON from upstream")
	}
	return m, nil
}

// unmarshal is json.Unmarshal with numbers kept as json.Number, so a float like 10.0 prints as Python does.
func unmarshal(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("trailing data")
	}
	return nil
}
