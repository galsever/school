package core

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPyJSON(t *testing.T) {
	got := PyJSON(O{{"a", 1}, {"b", PyFloat(100)}, {"c", []any{"ä\"\n", nil, true}}, {"d", O{}}, {"e", 66.7}})
	want := `{"a": 1, "b": 100.0, "c": ["ä\"\n", null, true], "d": {}, "e": 66.7}`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestLeanLikePython(t *testing.T) {
	zero := 0
	got := Lean(O{{"a", 0}, {"b", 0.0}, {"c", ""}, {"d", []string{}}, {"e", false}, {"f", nil}, {"g", O{}}, {"h", 1}, {"i", json.Number("0")}, {"j", &zero}, {"k", "x"}})
	if PyJSON(got) != `{"g": {}, "h": 1, "k": "x"}` {
		t.Fatal(PyJSON(got))
	}
}

func TestErrorKeyOrder(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, httptest.NewRequest("GET", "/", nil), Errf(400, "bad_id", "Bad id"))
	if w.Body.String() != `{"error":"bad_id","detail":"Bad id"}` || w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestQuote(t *testing.T) {
	if Quote("a b/ä?", "/") != "a%20b/%C3%A4%3F" || Quote("a/b", "") != "a%2Fb" {
		t.Fatal(Quote("a b/ä?", "/"))
	}
	if HTMLEscape(`<a href="x">'&`) != "&lt;a href=&quot;x&quot;&gt;&#x27;&amp;" {
		t.Fatal(HTMLEscape(`<a href="x">'&`))
	}
}

func TestReadBodyNeedsJSONType(t *testing.T) {
	for ct, ok := range map[string]bool{"application/json": true, "application/json; charset=utf-8": true, "application/merge-patch+json": true,
		"": false, "text/plain": false, "application/x-www-form-urlencoded": false, "multipart/form-data; boundary=x": false} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(`{"a":1}`))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		_, err := ReadBody(r)
		if (err == nil) != ok {
			t.Error(ct, err)
		}
	}
}

func TestToolTextMasksUnknownErrors(t *testing.T) {
	got := ToolText(errors.New(`Get "https://moodle.example/pluginfile.php?token=abc": dial tcp: refused; key eyJhbGciOiJIUzI1NiJ9abcdefghijklmnop`))
	if strings.Contains(got, "moodle.example") || strings.Contains(got, "token=") || strings.Contains(got, "eyJhbGci") || !strings.Contains(got, "dial tcp") {
		t.Fatal(got)
	}
	if ToolText(&Fail{"https://x.y/z stays"}) != "https://x.y/z stays" {
		t.Fatal("Fail text changed")
	}
}

func TestTakeChecksIDFirst(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret.name"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "secret.data"), []byte("x"), 0o600)
	u := &Uploads{Dir: filepath.Join(dir, "up")}
	if _, err := u.Take([]string{"../secret"}); err == nil {
		t.Fatal("path id accepted")
	}
}
