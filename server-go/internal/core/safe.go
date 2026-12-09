package core

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
)

// Go runs fn in a goroutine; a panic in fn is logged (with the stack) instead of killing the server.
func Go(name string, log *slog.Logger, fn func()) {
	go func() {
		defer Recover(name, log)
		fn()
	}()
}

// Recover logs a panic; use it as `defer core.Recover(name, log)` in goroutines that need their own cleanup.
func Recover(name string, log *slog.Logger) {
	if r := recover(); r != nil {
		if log == nil {
			log = slog.Default()
		}
		log.Error("background task panicked", "task", name, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
	}
}

// WritePrivate replaces path atomically with data (mode 0600): a temp file in the same directory is written,
// synced and renamed over path, then the directory is synced. A crash leaves the old or the new file, never an
// empty one.
func WritePrivate(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func missingArg(k string) error { return &BadArgs{fmt.Sprintf("missing required argument: '%s'", k)} }

// PyType is Python's type(x).__name__ of a JSON value.
func PyType(v any) string { return pyType(v) }

func pyType(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case string:
		return "str"
	case json.Number:
		if strings.ContainsAny(v.(json.Number).String(), ".eE") {
			return "float"
		}
		return "int"
	case float64:
		return "float"
	case bool:
		return "bool"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	}
	return fmt.Sprintf("%T", v)
}

// MustStr is a required string argument: BadArgs when missing, null or not a string.
func (a Args) MustStr(k string) (string, error) {
	v, ok := a[k]
	if !ok {
		return "", missingArg(k)
	}
	s, isStr := v.(string)
	if !isStr {
		return "", &BadArgs{fmt.Sprintf("%s must be a string, not '%s'", k, pyType(v))}
	}
	return s, nil
}

// OptStr is an optional string argument: def when missing, BadArgs when null or not a string.
func (a Args) OptStr(k, def string) (string, error) {
	if _, ok := a[k]; !ok {
		return def, nil
	}
	return a.MustStr(k)
}

// MustList is a required list argument: BadArgs when missing, null or not a list.
func (a Args) MustList(k string) ([]any, error) {
	v, ok := a[k]
	if !ok {
		return nil, missingArg(k)
	}
	l, isList := v.([]any)
	if !isList {
		return nil, &BadArgs{fmt.Sprintf("%s must be a list, not '%s'", k, pyType(v))}
	}
	return l, nil
}

// OptList is an optional list argument: nil when missing, BadArgs when null or not a list.
func (a Args) OptList(k string) ([]any, error) {
	if _, ok := a[k]; !ok {
		return nil, nil
	}
	return a.MustList(k)
}

// MustStrList is a required list of strings: BadArgs when missing, null, not a list or an item is not a string.
func (a Args) MustStrList(k string) ([]string, error) {
	l, err := a.MustList(k)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(l))
	for i, x := range l {
		s, ok := x.(string)
		if !ok {
			return nil, &BadArgs{fmt.Sprintf("%s[%d] must be a string, not '%s'", k, i, pyType(x))}
		}
		out[i] = s
	}
	return out, nil
}

// PyScalarStr is Python's str(x) for a JSON string, number or boolean; ok is false for null, lists and dicts.
func PyScalarStr(v any) (s string, ok bool) {
	switch v := v.(type) {
	case string:
		return v, true
	case bool:
		if v {
			return "True", true
		}
		return "False", true
	case json.Number:
		t := v.String()
		if !strings.ContainsAny(t, ".eE") { // a JSON integer is a Python int, any size
			if t == "-0" {
				return "0", true
			}
			return t, true
		}
		f, err := v.Float64()
		if err != nil && !math.IsInf(f, 0) {
			return t, true
		}
		return pyFloat(f), true
	}
	return "", false
}

// MustInt is a required integer argument like Python's int(x): BadArgs when missing, null or not a number or
// integer string (strings are trimmed like int(" 5 ")).
func (a Args) MustInt(k string) (int, error) {
	v, ok := a[k]
	if !ok {
		return 0, missingArg(k)
	}
	if v == nil {
		return 0, &BadArgs{"int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"}
	}
	return a.Int(k, 0)
}

// OptInt is an optional integer argument: def when missing, BadArgs when null or not an integer.
func (a Args) OptInt(k string, def int) (int, error) {
	if _, ok := a[k]; !ok {
		return def, nil
	}
	return a.MustInt(k)
}

func atoiPy(s string) (int, error) {
	t := strings.TrimSpace(s)
	digits := strings.TrimLeft(t, "+-") // "-_1" is no int() either
	i, err := strconv.Atoi(strings.ReplaceAll(t, "_", ""))
	if err != nil || digits == "" || len(t)-len(digits) > 1 || strings.HasPrefix(digits, "_") || strings.HasSuffix(digits, "_") || strings.Contains(digits, "__") {
		return 0, &BadArgs{fmt.Sprintf("invalid literal for int() with base 10: '%s'", s)}
	}
	return i, nil
}

// CatchPanic turns a panic into *err; use it as `defer core.CatchPanic(&errs[i])` in request fan-out goroutines.
func CatchPanic(err *error) {
	if r := recover(); r != nil {
		slog.Error("goroutine panicked", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		*err = fmt.Errorf("internal error: %v", r)
	}
}
