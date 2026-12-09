package core

import (
	"encoding/json"
	"net/http/httptest"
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
