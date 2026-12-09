package moodle

import (
	"encoding/json"
	"html"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Python-like access to decoded JSON (json.Number numbers).

func mp(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func ls(v any) []any {
	l, _ := v.([]any)
	return l
}

// str is Python's `x or ""` for strings; numbers as written, other types "".
func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return ""
}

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
	case int:
		return x != 0
	case int64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// firstStr is `a or b or default` over string values.
func firstStr(v ...any) string {
	for _, x := range v {
		if s := str(x); s != "" && truthy(x) {
			return s
		}
	}
	return ""
}

// num is the integer value of a JSON number (bools count like Python).
func num(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil && f == math.Trunc(f) {
			return int64(f), true
		}
	case int:
		return int64(x), true
	case int64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func numEq(v any, n int64) bool {
	i, ok := num(v)
	return ok && i == n
}

func numF(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// plain: Moodle names carry HTML entities (&amp;).
func plain(v any) string {
	return strings.TrimSpace(html.UnescapeString(str(v)))
}

// iso is a unix time as ISO UTC, nil for none.
func iso(v any) *string {
	f, ok := numF(v)
	if !ok || f <= 0 {
		return nil
	}
	s := time.Unix(int64(f), 0).UTC().Format("2006-01-02T15:04:05Z")
	return &s
}

func ptr[T any](v T) *T { return &v }

// pySlice is Python's s[i:j] on bytes with negative indices (find() = -1 gives the last byte).
func pySlice(s string, i, j int) string {
	n := len(s)
	fix := func(x int) int {
		if x < 0 {
			x += n
			if x < 0 {
				x = 0
			}
		}
		if x > n {
			x = n
		}
		return x
	}
	i, j = fix(i), fix(j)
	if i >= j {
		return ""
	}
	return s[i:j]
}

// rfind is Python's s.rfind(sub, 0, end).
func rfind(s, sub string, end int) int {
	if end > len(s) {
		end = len(s)
	}
	if end < 0 {
		return -1
	}
	return strings.LastIndex(s[:end], sub)
}

// find is Python's s.find(sub, start).
func find(s, sub string, start int) int {
	if start > len(s) {
		return -1
	}
	i := strings.Index(s[start:], sub)
	if i < 0 {
		return -1
	}
	return start + i
}

// unquote is urllib.parse.unquote (bad escapes stay, bytes decoded as UTF-8 with replacement).
func unquote(s string, plus bool) string {
	if plus {
		s = strings.ReplaceAll(s, "+", " ")
	}
	if !strings.Contains(s, "%") {
		return s
	}
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s)+0 && isHex(s[i+1]) && isHex(s[i+2]) {
			x, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			b = append(b, byte(x))
			i += 2
			continue
		}
		b = append(b, s[i])
	}
	return decodeReplace(b)
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// decodeReplace is bytes.decode("utf-8", "replace"): each bad byte becomes U+FFFD.
func decodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			sb.WriteRune(utf8.RuneError)
		} else {
			sb.Write(b[:size])
		}
		b = b[size:]
	}
	return sb.String()
}

type qpair struct{ k, v string }

// parseQsl is urllib.parse.parse_qsl (blank values dropped).
func parseQsl(q string) []qpair {
	var out []qpair
	for _, part := range strings.Split(q, "&") {
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || v == "" {
			continue
		}
		out = append(out, qpair{unquote(k, true), unquote(v, true)})
	}
	return out
}

// urlencode is urllib.parse.urlencode in pair order.
func urlencode(q []qpair) string {
	parts := make([]string, len(q))
	for i, p := range q {
		parts[i] = url.QueryEscape(p.k) + "=" + url.QueryEscape(p.v)
	}
	return strings.Join(parts, "&")
}

// clipDots is _clip: s cut to n characters plus "...".
func clipDots(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "..."
}

// pyRepr is repr() of a tool argument (a string in quotes).
func pyRepr(v any) string {
	s, ok := v.(string)
	if !ok {
		if v == nil {
			return "None"
		}
		return str(v)
	}
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	var b strings.Builder
	b.WriteString(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case string(r) == q:
			b.WriteString(`\` + q)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + strconv.FormatUint(uint64(r)|0x100, 16)[1:])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteString(q)
	return b.String()
}

var wholeRe = regexp.MustCompile(`(\d)[.,]00\b`)

// whole: 100.00 -> 100 (Moodle pads whole numbers).
func whole(s string) string { return wholeRe.ReplaceAllString(s, "${1}") }
