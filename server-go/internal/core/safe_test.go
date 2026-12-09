package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func TestGoRecovers(t *testing.T) {
	buf := &lockedBuf{}
	log := slog.New(slog.NewTextHandler(buf, nil))
	Go("boom", log, func() { panic("kaputt") })
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), "kaputt") {
		if time.Now().After(deadline) {
			t.Fatal("panic not logged")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRecoverLogs(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	func() {
		defer Recover("task", log)
		panic("kaputt")
	}()
	if !strings.Contains(buf.String(), "kaputt") || !strings.Contains(buf.String(), "task=task") {
		t.Fatal(buf.String())
	}
}

func TestWritePrivate(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(p, []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	st, _ := os.Stat(p)
	if string(b) != `{"a":1}` || st.Mode().Perm() != 0o600 {
		t.Fatal(string(b), st.Mode())
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatal("temp file left", ents)
	}
	if err := WritePrivate(filepath.Join(dir, "missing", "x"), nil); err == nil {
		t.Fatal("want error")
	}
}

func args(t *testing.T, s string) Args {
	var a Args
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	if err := d.Decode(&a); err != nil {
		t.Fatal(err)
	}
	return a
}

func isBad(err error) bool { var b *BadArgs; return errors.As(err, &b) }

func TestStrictArgs(t *testing.T) {
	a := args(t, `{"s":"x","n":null,"i":" 42 ","f":3.9,"l":["a"],"num":5,"bad":"4 2","b":true}`)
	if s, err := a.MustStr("s"); s != "x" || err != nil {
		t.Fatal(s, err)
	}
	for _, k := range []string{"n", "num", "l", "missing"} {
		if _, err := a.MustStr(k); !isBad(err) {
			t.Fatal(k, err)
		}
	}
	if _, err := a.MustStr("missing"); err.Error() != "missing required argument: 'missing'" {
		t.Fatal(err)
	}
	if s, err := a.OptStr("missing", "d"); s != "d" || err != nil {
		t.Fatal(s, err)
	}
	if _, err := a.OptStr("n", "d"); !isBad(err) {
		t.Fatal(err)
	}
	if l, err := a.MustList("l"); len(l) != 1 || err != nil {
		t.Fatal(l, err)
	}
	for _, k := range []string{"s", "n", "missing"} {
		if _, err := a.MustList(k); !isBad(err) {
			t.Fatal(k, err)
		}
	}
	if l, err := a.OptList("missing"); l != nil || err != nil {
		t.Fatal(l, err)
	}
	if _, err := a.OptList("n"); !isBad(err) {
		t.Fatal(err)
	}
	if l, err := a.MustStrList("l"); len(l) != 1 || l[0] != "a" || err != nil {
		t.Fatal(l, err)
	}
	for k, want := range map[string]int{"i": 42, "f": 3, "num": 5, "b": 1} {
		if i, err := a.MustInt(k); i != want || err != nil {
			t.Fatal(k, i, err)
		}
	}
	for _, k := range []string{"n", "bad", "s", "l", "missing"} {
		if _, err := a.MustInt(k); !isBad(err) {
			t.Fatal(k, err)
		}
	}
	if i, err := a.OptInt("missing", 7); i != 7 || err != nil {
		t.Fatal(i, err)
	}
	if _, err := a.OptInt("n", 7); !isBad(err) {
		t.Fatal(err)
	}
	if i, err := a.Int("i", 0); i != 42 || err != nil {
		t.Fatal(i, err)
	}
	// no wrapped int64 for 1e300 or 20 digits; "-_1" is no int() literal; "-1_0" is
	b := args(t, `{"e":1e300,"d":99999999999999999999,"neg":-1e300,"u":"-_1","p":"+_1","pp":"--1","ok":" -1_0 ","max":9223372036854775807}`)
	for _, k := range []string{"e", "d", "neg", "u", "p", "pp"} {
		if i, err := b.MustInt(k); !isBad(err) {
			t.Fatal(k, i, err)
		}
	}
	if i, err := b.MustInt("ok"); i != -10 || err != nil {
		t.Fatal(i, err)
	}
	if i, err := b.MustInt("max"); i != math.MaxInt64 || err != nil {
		t.Fatal(i, err)
	}
	for v, want := range map[string]string{`3`: "3", `2.50`: "2.5", `1e20`: "1e+20", `true`: "True", `"x"`: "x", `123456789012345678901234`: "123456789012345678901234"} {
		x := args(t, `{"v":`+v+`}`)
		if got, ok := PyScalarStr(x["v"]); !ok || got != want {
			t.Fatal(v, got, ok)
		}
	}
	if _, ok := PyScalarStr(nil); ok {
		t.Fatal("null")
	}
}

func TestCatchPanic(t *testing.T) {
	var err error
	func() {
		defer CatchPanic(&err)
		panic("kaputt")
	}()
	if err == nil || !strings.Contains(err.Error(), "kaputt") {
		t.Fatal(err)
	}
}
