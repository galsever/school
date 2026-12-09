package core

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
)

// Kind tells MCP clients what a tool does (mcpkit Read, Write, Destructive).
type Kind int

const (
	Read Kind = iota
	Write
	Destructive
)

// Content is one MCP content block: a text, or an image (Data base64).
type Content struct {
	Type     string // "text" or "image"
	Text     string
	Data     string
	MimeType string
}

// Tool is one MCP tool, described like the Python TOOLS dicts: Properties is the raw JSON object of the
// input schema's properties in Python's key order, Required the required names. The app builds
// {"type":"object","properties":...,"required":[...]} from them.
type Tool struct {
	Name        string
	Description string
	Properties  string // e.g. `{"from": {"type": "string", "pattern": "^\\d{4}-\\d{2}-\\d{2}$"}}`; "" = {}
	Required    []string
	Kind        Kind
	// Handler gets the arguments (only keys named in Properties) and answers text or content blocks.
	// Errors: core.Fail (shown as is), core.BadArgs ("Bad arguments: ..."), or an area error with ToolText.
	Handler func(ctx context.Context, args Args) ([]Content, error)
}

// TextResult is a one text block answer.
func TextResult(s string) []Content { return []Content{{Type: "text", Text: s}} }

// Args are the tool call arguments, decoded with json.Number for numbers.
type Args map[string]any

// Str is a string argument ("" when missing; other types are formatted like Python's str()).
func (a Args) Str(k string) string {
	switch v := a[k].(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "True"
		}
		return "False"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// Has reports whether k was given (also when null).
func (a Args) Has(k string) bool { _, ok := a[k]; return ok }

// Bool is a boolean argument (Python truthiness for other types).
func (a Args) Bool(k string) bool {
	switch v := a[k].(type) {
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, _ := v.Float64()
		return f != 0
	case []any:
		return len(v) > 0
	case nil:
		return false
	}
	return true
}

// Int is an integer argument like Python's int(x); def when missing or null.
func (a Args) Int(k string, def int) (int, error) {
	switch v := a[k].(type) {
	case nil:
		return def, nil
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), nil
		}
		f, err := v.Float64()
		if err != nil && !math.IsInf(f, 0) {
			return 0, &BadArgs{fmt.Sprintf("invalid literal for int() with base 10: '%s'", v)}
		}
		// 1e300 or a 20 digit integer: no wrapped int64 (Python's int is bigger, no id is)
		if t := math.Trunc(f); math.IsNaN(t) || t < math.MinInt64 || t >= math.MaxInt64 {
			return 0, &BadArgs{"Python int too large to convert to C long"}
		}
		return int(math.Trunc(f)), nil
	case string:
		return atoiPy(v)
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	}
	return 0, &BadArgs{fmt.Sprintf("int() argument must be a string, a bytes-like object or a real number, not '%s'", pyType(a[k]))}
}

// List is a list argument (nil when missing or null).
func (a Args) List(k string) []any {
	v, _ := a[k].([]any)
	return v
}
