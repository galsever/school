package moodle

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// fakeMoodle is a Moodle on httptest (TLS): token login, web service, uploads, files and website pages.
type fakeMoodle struct {
	t        *testing.T
	mu       sync.Mutex
	password string
	token    string
	logins   int
	calls    []call
	uploads  [][3]string // item id, name, data
	answers  map[string]any
	files    map[string][]byte
	slow     time.Duration
	// website: pages by path (with query); sent records every website request
	pages map[string]func(w http.ResponseWriter, r *http.Request)
	sent  []call
	srv   *httptest.Server
}

type call struct {
	Fn   string
	Form map[string]string
}

func newFake(t *testing.T) *fakeMoodle {
	f := &fakeMoodle{t: t, password: "right", token: "tok1", files: map[string][]byte{}, pages: map[string]func(http.ResponseWriter, *http.Request){},
		answers: map[string]any{
			"core_webservice_get_site_info":      map[string]any{"userid": 7, "sitename": "Test"},
			"core_files_get_unused_draft_itemid": map[string]any{"itemid": 900},
			"mod_assign_save_submission":         []any{},
			"mod_assign_submit_for_grading":      []any{},
		}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.handle))
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

func form(r *http.Request) map[string]string {
	_ = r.ParseForm()
	out := map[string]string{}
	for k, v := range r.PostForm {
		out[k] = v[0]
	}
	return out
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeMoodle) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch p := r.URL.Path; {
	case p == "/login/token.php":
		f.logins++
		if form(r)["password"] != f.password {
			writeJSON(w, map[string]any{"error": "Invalid login", "errorcode": "invalidlogin"})
			return
		}
		writeJSON(w, map[string]any{"token": f.token})
	case p == "/webservice/rest/server.php":
		fm := form(r)
		if fm["wstoken"] != f.token {
			writeJSON(w, map[string]any{"exception": "x", "errorcode": "invalidtoken", "message": "Invalid token"})
			return
		}
		fn := fm["wsfunction"]
		delete(fm, "wstoken")
		delete(fm, "wsfunction")
		delete(fm, "moodlewsrestformat")
		f.calls = append(f.calls, call{fn, fm})
		if f.slow > 0 {
			f.mu.Unlock()
			time.Sleep(f.slow)
			f.mu.Lock()
		}
		ans, ok := f.answers[fn]
		if !ok {
			writeJSON(w, map[string]any{"exception": "x", "errorcode": "nofn", "message": "no answer for " + fn})
			return
		}
		writeJSON(w, ans)
	case p == "/webservice/upload.php":
		// PHP needs a Content-Length for $_FILES; Python sends one, so must we (no chunked body).
		if r.ContentLength <= 0 || len(r.TransferEncoding) > 0 {
			f.t.Errorf("upload without Content-Length (%d, %v)", r.ContentLength, r.TransferEncoding)
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			f.t.Errorf("upload: %v", err)
		}
		file, hdr, _ := r.FormFile("file_1")
		data, _ := io.ReadAll(file)
		item := r.FormValue("itemid")
		f.uploads = append(f.uploads, [3]string{item, hdr.Filename, string(data)})
		writeJSON(w, []any{map[string]any{"itemid": json.Number(item), "filename": hdr.Filename}})
	case strings.HasPrefix(p, "/webservice/pluginfile.php/"):
		if r.URL.Query().Get("token") != f.token {
			writeJSON(w, map[string]any{"errorcode": "invalidtoken", "message": "Invalid token"})
			return
		}
		data, ok := f.files[p]
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"errorcode": "filenotfound", "message": "No file"}`))
			return
		}
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `inline; filename="a b.pdf"`)
		_, _ = w.Write(data)
	case p == "/login/index.php":
		if r.Method == "GET" {
			_, _ = w.Write([]byte(`<input type="hidden" name="logintoken" value="LT">`))
			return
		}
		fm := form(r)
		if fm["password"] != f.password || fm["logintoken"] != "LT" {
			http.Redirect(w, r, "/login/index.php", http.StatusSeeOther)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "MoodleSession", Value: "S", Path: "/"})
		http.Redirect(w, r, "/my/", http.StatusSeeOther)
	case p == "/my/":
		_, _ = w.Write([]byte("dashboard"))
	default:
		if c, err := r.Cookie("MoodleSession"); err != nil || c.Value != "S" {
			http.Redirect(w, r, "/login/index.php", http.StatusSeeOther)
			return
		}
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		var fm map[string]string
		if r.Method == "POST" {
			fm = form(r)
		}
		f.sent = append(f.sent, call{r.Method + " " + key, fm})
		h := f.pages[key]
		if h == nil {
			h = f.pages[r.URL.Path]
		}
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

func (f *fakeMoodle) callNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Fn)
	}
	return out
}

func (f *fakeMoodle) lastOf(fn string) call {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].Fn == fn {
			return f.calls[i]
		}
	}
	return call{}
}

// sortedJSON compares error answers without their key order.
func sortedJSON(s string) string {
	var v map[string]any
	_ = json.Unmarshal([]byte(s), &v)
	b, _ := json.Marshal(v)
	return string(b)
}

func (f *fakeMoodle) last() call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

type env struct {
	m    *Moodle
	f    *fakeMoodle
	cfg  *core.Config
	mux  *http.ServeMux
	base string
}

func setup(t *testing.T) *env {
	for _, k := range []string{"MOODLE_USERNAME", "MOODLE_PASSWORD", "MOODLE_URL"} {
		t.Setenv(k, "")
	}
	f := newFake(t)
	cfg := &core.Config{DataDir: t.TempDir(), MCPToken: "mcp-secret"}
	d := core.Deps{Cfg: cfg, Signer: core.NewSigner(cfg.MCPToken), Uploads: &core.Uploads{Dir: cfg.Path("moodle-uploads")},
		Guard: func(h http.Handler) http.Handler { return h }}
	m, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	m.SetTransport(f.srv.Client().Transport)
	e := &env{m: m, f: f, cfg: cfg, mux: http.NewServeMux(), base: f.srv.URL}
	e.writeLogin("right")
	m.Routes(e.mux)
	return e
}

func (e *env) writeLogin(pw string) {
	b, _ := json.Marshal(map[string]string{"url": e.base, "user": "me", "password": pw})
	if err := os.WriteFile(e.cfg.Path("moodle.json"), b, 0o600); err != nil {
		panic(err)
	}
}

var ctx = context.Background()

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
}

func TestLoginOnceAndCache(t *testing.T) {
	e := setup(t)
	a, err := e.m.Cached(ctx, "core_webservice_get_site_info", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := e.m.Cached(ctx, "core_webservice_get_site_info", nil)
	eq(t, core.PyJSON(a), `{"sitename": "Test", "userid": 7}`)
	eq(t, core.PyJSON(b), core.PyJSON(a))
	if e.f.logins != 1 || len(e.f.calls) != 1 {
		t.Fatalf("logins %d calls %d", e.f.logins, len(e.f.calls))
	}
	e.m.DropCache()
	_, _ = e.m.Cached(ctx, "core_webservice_get_site_info", nil)
	if len(e.f.calls) != 2 || e.f.logins != 1 {
		t.Fatalf("logins %d calls %d", e.f.logins, len(e.f.calls))
	}
	// the token file is written like Python's json.dumps
	b2, _ := os.ReadFile(e.cfg.Path("moodle-token.json"))
	if !strings.HasPrefix(string(b2), `{"key": "`) || !strings.HasSuffix(string(b2), `", "token": "tok1"}`) {
		t.Fatalf("state %s", b2)
	}
	if st, _ := os.Stat(e.cfg.Path("moodle-token.json")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

func TestSameCallAtOnceIsSentOnce(t *testing.T) {
	e := setup(t)
	_, _ = e.m.Call(ctx, "core_webservice_get_site_info", nil) // login first
	e.f.calls = nil
	e.f.slow = 100 * time.Millisecond
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.m.Cached(ctx, "core_webservice_get_site_info", nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(e.f.calls) != 1 {
		t.Fatalf("calls %d", len(e.f.calls))
	}
}

func TestRejectedTokenIsRenewed(t *testing.T) {
	e := setup(t)
	if _, err := e.m.Call(ctx, "core_webservice_get_site_info", nil); err != nil {
		t.Fatal(err)
	}
	e.f.token = "tok2"
	v, err := e.m.Call(ctx, "core_webservice_get_site_info", nil)
	if err != nil || str(mp(v)["userid"]) != "7" || e.f.logins != 2 {
		t.Fatalf("%v %v logins %d", v, err, e.f.logins)
	}
}

func TestWrongPasswordIsNeverRetried(t *testing.T) {
	e := setup(t)
	e.writeLogin("typo")
	for range 3 {
		_, err := e.m.Call(ctx, "core_webservice_get_site_info", nil)
		var me *Error
		if !errors.As(err, &me) || !me.NotConnected() {
			t.Fatalf("err %v", err)
		}
	}
	if e.f.logins != 1 || !e.m.Status().Blocked {
		t.Fatalf("logins %d status %+v", e.f.logins, e.m.Status())
	}
	var ba *core.BadArgs
	if err := e.m.SetLogin(ctx, e.base, "me", "typo"); !errors.As(err, &ba) {
		t.Fatalf("err %v", err)
	}
	if e.f.logins != 1 {
		t.Fatal("retried a blocked login")
	}
	if err := e.m.SetLogin(ctx, e.base, "me", "right"); err != nil {
		t.Fatal(err)
	}
	if e.m.Status().Blocked || e.f.logins != 2 {
		t.Fatalf("status %+v logins %d", e.m.Status(), e.f.logins)
	}
	b, _ := os.ReadFile(e.cfg.Path("moodle.json"))
	eq(t, string(b), fmt.Sprintf(`{"url": "%s", "user": "me", "password": "right"}`, e.base))
}

func TestSetLoginChecks(t *testing.T) {
	e := setup(t)
	for _, c := range [][3]string{{"http://x.test", "me", "pw"}, {e.base, " ", "pw"}} {
		var ba *core.BadArgs
		if err := e.m.SetLogin(ctx, c[0], c[1], c[2]); !errors.As(err, &ba) {
			t.Fatalf("%v: %v", c, err)
		}
	}
	if e.f.logins != 0 {
		t.Fatal("logged in")
	}
	// empty password keeps the stored one
	if err := e.m.SetLogin(ctx, "", "me", ""); err != nil {
		t.Fatal(err)
	}
}

func TestNotConnected(t *testing.T) {
	e := setup(t)
	os.Remove(e.cfg.Path("moodle.json"))
	_, err := e.m.Call(ctx, "core_webservice_get_site_info", nil)
	eq(t, code(err), "not_connected")
	st, c, _ := err.(*Error).HTTPStatus()
	eq(t, []any{st, c}, []any{409, "moodle_not_connected"})
}

func TestParamsAreFlattened(t *testing.T) {
	e := setup(t)
	_, err := e.m.Call(ctx, "mod_assign_save_submission", map[string]any{"assignmentid": 3, "plugindata": map[string]any{"files_filemanager": 9,
		"onlinetext_editor": map[string]any{"text": "x", "format": 1}}, "ids": []any{4, 5}, "on": true})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, e.f.last().Form, map[string]string{
		"assignmentid": "3", "plugindata[files_filemanager]": "9", "plugindata[onlinetext_editor][text]": "x",
		"plugindata[onlinetext_editor][format]": "1", "ids[0]": "4", "ids[1]": "5", "on": "1",
	})
}

func TestFileURLStaysOnTheSite(t *testing.T) {
	e := setup(t)
	b := e.base
	ok, err := e.m.fileURL(b+"/pluginfile.php/12/mod_resource/content/1/a.pdf?forcedownload=1", "T")
	eq(t, ok, b+"/webservice/pluginfile.php/12/mod_resource/content/1/a.pdf?token=T")
	eq(t, err, nil)
	ok, _ = e.m.fileURL(b+"/webservice/pluginfile.php/1/x?token=old", "T")
	if !strings.HasSuffix(ok, "/x?token=T") {
		t.Fatal(ok)
	}
	ok, _ = e.m.fileURL(b+"/pluginfile.php/1/a%20b.pdf?x=1&y=a+b", "T")
	eq(t, ok, b+"/webservice/pluginfile.php/1/a%20b.pdf?x=1&y=a+b&token=T")
	plainHost := strings.Replace(b, "https://", "http://", 1)
	for _, bad := range []string{"https://evil.test/pluginfile.php/1/a.pdf", b + "/login/index.php", b + "/pluginfile.php.evil/1", plainHost + "/pluginfile.php/1/a"} {
		if _, err := e.m.fileURL(bad, "T"); code(err) != "bad_url" {
			t.Fatalf("%s: %v", bad, err)
		}
	}
}

func TestDownloadAndErrors(t *testing.T) {
	e := setup(t)
	e.f.files["/webservice/pluginfile.php/1/a.pdf"] = []byte("%PDF-data")
	name, mime, data, err := e.m.Download(ctx, e.base+"/pluginfile.php/1/a.pdf")
	eq(t, []any{name, mime, string(data), err}, []any{"a b.pdf", "application/pdf", "%PDF-data", nil})
	_, _, _, err = e.m.Download(ctx, e.base+"/pluginfile.php/1/missing.pdf")
	eq(t, code(err), "filenotfound")
	// a renewed key is used for files too
	e.f.token = "tok9"
	if _, _, _, err := e.m.Download(ctx, e.base+"/pluginfile.php/1/a.pdf"); err != nil || e.f.logins != 2 {
		t.Fatalf("%v logins %d", err, e.f.logins)
	}
}

func TestHTMLHelpers(t *testing.T) {
	eq(t, plain("A &amp; B "), "A & B")
	eq(t, htmlText("<p>Hello <b>you</b></p><ul><li>one</li><li>two</li></ul><a href='https://x.test/a'>link</a>"), "Hello you\n\n- one\n- two\nlink (https://x.test/a)")
	eq(t, htmlText("plain"), "plain")
	eq(t, htmlText("<table><tr><td>a</td><td>b</td></tr></table><script>x()</script>Line<br/>two &amp; <img alt=\"pic\">"), "| a | b\nLine\ntwo & [image: pic]")
	out := localHTML(`<img src="https://moodle.test/pluginfile.php/5/a.png?x=1&amp;y=2"> <a href="https://other.test/">o</a> <a href='https://m.test/webservice/pluginfile.php/1/b.pdf'>b</a>`)
	for _, want := range []string{`src="/api/moodle/file?url=https%3A%2F%2Fmoodle.test%2Fpluginfile.php%2F5%2Fa.png%3Fx%3D1%26y%3D2"`, `href="https://other.test/"`,
		`href="/api/moodle/file?url=https%3A%2F%2Fm.test%2Fwebservice%2Fpluginfile.php%2F1%2Fb.pdf"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("%s not in %s", want, out)
		}
	}
}

func assign() map[string]any {
	return map[string]any{
		"id": 40, "cmid": 400, "course": 2, "name": "Essay &amp; more", "intro": "<p>Write</p>", "duedate": 1_800_000_000, "submissiondrafts": 1,
		"configs": []any{
			map[string]any{"plugin": "file", "subtype": "assignsubmission", "name": "enabled", "value": "1"},
			map[string]any{"plugin": "file", "subtype": "assignsubmission", "name": "maxfilesubmissions", "value": "3"},
			map[string]any{"plugin": "onlinetext", "subtype": "assignsubmission", "name": "enabled", "value": "1"},
		},
	}
}

// jsonize turns Go test data into decoded JSON (json.Number), like Moodle answers.
func jsonize(v any) map[string]any {
	b, _ := json.Marshal(v)
	var out map[string]any
	_ = decode(b, &out)
	return out
}

func status(base string, files []string, text, state string, canedit bool) map[string]any {
	fl := []any{}
	for _, n := range files {
		fl = append(fl, map[string]any{"filename": n, "fileurl": base + "/pluginfile.php/9/" + n})
	}
	return map[string]any{"lastattempt": map[string]any{
		"submission": map[string]any{"status": state, "timemodified": 1_700_000_000, "plugins": []any{
			map[string]any{"type": "file", "fileareas": []any{map[string]any{"area": "submission_files", "files": fl}}},
			map[string]any{"type": "onlinetext", "editorfields": []any{map[string]any{"name": "onlinetext", "text": text}}},
		}},
		"canedit": canedit, "gradingstatus": "notgraded",
	}}
}

func defStatus(base string) map[string]any {
	return status(base, []string{"old.pdf", "keep.txt"}, "<p>before</p>", "draft", true)
}

func TestFindAndDescribe(t *testing.T) {
	e := setup(t)
	a2 := assign()
	a2["id"], a2["cmid"] = 400, 77
	e.f.answers["mod_assign_get_assignments"] = map[string]any{"courses": []any{map[string]any{"id": 2, "fullname": "Deutsch", "assignments": []any{assign(), a2}}}}
	e.f.answers["mod_assign_get_submission_status"] = defStatus(e.base)
	get := func(ref int64, byCMID bool) map[string]any {
		a, err := e.m.FindAssignment(ctx, ref, 0, byCMID)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	eq(t, str(get(400, true)["id"]), "40")
	eq(t, str(get(400, false)["cmid"]), "77")
	eq(t, str(get(77, false)["id"]), "400")
	if _, err := e.m.FindAssignment(ctx, 1, 0, false); code(err) != "not_found" {
		t.Fatal(err)
	}
	d, err := e.m.DescribeAssignment(ctx, get(40, false))
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "Essay & more" || d.Course != "Deutsch" || *d.MaxFiles != 3 || !d.Files || !d.OnlineText {
		t.Fatalf("%+v", d)
	}
	s := d.Submission
	if s.Status != "draft" || !s.NeedsSubmit || !s.CanEdit || s.Files[0].Name != "old.pdf" || s.Files[1].Name != "keep.txt" {
		t.Fatalf("%+v", s)
	}
	eq(t, d.URL, e.base+"/mod/assign/view.php?id=400")
	out := assignmentOut(d)
	types, _ := out.Get("submission_types")
	eq(t, types, []string{"file (max 3 files)", "online_text"})
	sub, _ := out.Get("submission")
	ot, _ := sub.(core.O).Get("online_text")
	eq(t, ot, "before")
	js := core.PyJSON(out)
	if !strings.HasPrefix(js, `{"assignment_id": 40, "cmid": 400, "course_id": 2, "course": "Deutsch", "name": "Essay & more", "url": "`) ||
		!strings.Contains(js, `"due": "Fri 2027-01-15 09:00 (in `) ||
		!strings.Contains(js, `"has_submit_button": true, "description": "Write", "submission_types": ["file (max 3 files)", "online_text"], "submission": {"status": "draft", "grading_status": "notgraded", "last_modified": "2023-11-14 23:13", "needs_finalize": true, "files": [{"name": "old.pdf", "url": "`) ||
		!strings.HasSuffix(js, `"online_text": "before", "can_edit": true}}`) {
		t.Fatal(js)
	}
}

func TestSaveKeepsWhatIsThere(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_submission_status"] = defStatus(e.base)
	e.f.files["/webservice/pluginfile.php/9/old.pdf"] = []byte("OLD")
	e.f.files["/webservice/pluginfile.php/9/keep.txt"] = []byte("KEEP")
	extra := filepath.Join(t.TempDir(), "x.data")
	_ = os.WriteFile(extra, []byte("EXTRA"), 0o600)
	err := e.m.SaveSubmission(ctx, jsonize(assign()), []source{{Name: "old.pdf", Data: []byte("NEW")}, {Name: "extra.txt", Path: extra}}, map[string]bool{}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	// the kept file is copied into the fresh draft area, the same name is replaced, the online text goes along unchanged
	eq(t, e.f.uploads, [][3]string{{"900", "keep.txt", "KEEP"}, {"900", "old.pdf", "NEW"}, {"900", "extra.txt", "EXTRA"}})
	c := e.f.last()
	eq(t, c.Fn, "mod_assign_save_submission")
	eq(t, []string{c.Form["plugindata[files_filemanager]"], c.Form["plugindata[onlinetext_editor][text]"]}, []string{"900", "<p>before</p>"})
}

func TestSaveRemoveAndReplace(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_submission_status"] = defStatus(e.base)
	e.f.files["/webservice/pluginfile.php/9/keep.txt"] = []byte("KEEP")
	if err := e.m.SaveSubmission(ctx, jsonize(assign()), nil, map[string]bool{"old.pdf": true}, false, ptr("new text")); err != nil {
		t.Fatal(err)
	}
	eq(t, e.f.uploads, [][3]string{{"900", "keep.txt", "KEEP"}})
	eq(t, e.f.last().Form["plugindata[onlinetext_editor][text]"], "new text")
	e.f.uploads = nil
	if err := e.m.SaveSubmission(ctx, jsonize(assign()), []source{{Name: "only.txt", Data: []byte("X")}}, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	eq(t, e.f.uploads, [][3]string{{"900", "only.txt", "X"}})
}

func TestSaveRefusesALockedSubmission(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_submission_status"] = status(e.base, []string{"old.pdf"}, "", "draft", false)
	err := e.m.SaveSubmission(ctx, jsonize(assign()), []source{{Name: "a.txt", Data: []byte("A")}}, nil, false, nil)
	if code(err) != "locked" || len(e.f.uploads) != 0 {
		t.Fatal(err)
	}
}

func TestSaveReportsWarnings(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_submission_status"] = status(e.base, nil, "<p>before</p>", "draft", true)
	e.f.answers["mod_assign_save_submission"] = []any{map[string]any{"warningcode": "couldnotsavesubmission", "message": "Too many files"}}
	err := e.m.SaveSubmission(ctx, jsonize(assign()), []source{{Name: "a.txt", Data: []byte("A")}}, nil, false, nil)
	eq(t, fmt.Sprint(err), "Save: Too many files (couldnotsavesubmission)")
}

func TestSaveRefusesWhatTheAssignmentDoesNotTake(t *testing.T) {
	e := setup(t)
	a := jsonize(map[string]any{"id": 1, "configs": []any{}})
	if err := e.m.SaveSubmission(ctx, a, []source{{Name: "a", Data: []byte("x")}}, nil, false, nil); code(err) != "bad_request" {
		t.Fatal(err)
	}
	if err := e.m.SaveSubmission(ctx, a, nil, nil, false, ptr("t")); code(err) != "bad_request" {
		t.Fatal(err)
	}
}

func TestRemovingTheLastFileRemovesTheSubmission(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_submission_status"] = status(e.base, []string{"old.pdf"}, "", "draft", true)
	e.f.answers["mod_assign_remove_submission"] = map[string]any{"status": true, "warnings": []any{}}
	if err := e.m.SaveSubmission(ctx, jsonize(assign()), nil, map[string]bool{"old.pdf": true}, false, nil); err != nil {
		t.Fatal(err)
	}
	c := e.f.last()
	eq(t, []string{c.Fn, c.Form["userid"], c.Form["assignid"]}, []string{"mod_assign_remove_submission", "7", "40"})
	if len(e.f.uploads) != 0 || contains(e.f.callNames(), "mod_assign_save_submission") {
		t.Fatal("saved")
	}
	// text of only markup and spaces counts as empty too
	e.f.answers["mod_assign_get_submission_status"] = status(e.base, nil, "", "draft", true)
	if err := e.m.SaveSubmission(ctx, jsonize(assign()), nil, nil, false, ptr("<p>&nbsp;  </p>")); err != nil {
		t.Fatal(err)
	}
	eq(t, e.f.last().Fn, "mod_assign_remove_submission")
}

func TestDeadlinesTakeTheCmidFromTheURL(t *testing.T) {
	e := setup(t)
	e.f.answers["core_calendar_get_action_events_by_timesort"] = map[string]any{"events": []any{map[string]any{
		"name": "x is due", "activityname": "Quiz &amp; Co", "modulename": "quiz", "instance": 5, "timesort": 1_800_000_000, "overdue": false,
		"url": e.base + "/mod/quiz/view.php?id=321", "course": map[string]any{"id": 2, "fullname": "Deutsch"},
		"action": map[string]any{"name": "Attempt", "actionable": true}}}}
	rows, err := e.m.Deadlines(ctx, 14, 60)
	if err != nil {
		t.Fatal(err)
	}
	r := rows[0]
	eq(t, []any{*r.CMID, r.Name, *r.Action, *r.Due}, []any{int64(321), "Quiz & Co", "Attempt", "2027-01-15T08:00:00Z"})
	f := e.f.last().Form
	if f["limitnum"] != "50" || f["limittononsuspendedevents"] != "1" {
		t.Fatal(f)
	}
}

func TestCourseShape(t *testing.T) {
	e := setup(t)
	b := e.base
	e.f.answers["core_enrol_get_users_courses"] = []any{map[string]any{"id": 2, "fullname": "Deutsch &amp; Co", "shortname": "D"}}
	e.f.answers["core_course_get_contents"] = []any{
		map[string]any{"id": 1, "section": 0, "name": "General", "summary": "", "modules": []any{
			map[string]any{"id": 10, "name": "Script", "modname": "resource", "uservisible": true, "contents": []any{map[string]any{"type": "file", "filename": "s.pdf", "filepath": "/", "fileurl": b + "/webservice/pluginfile.php/3/s.pdf?forcedownload=1", "filesize": 12, "mimetype": "application/pdf"}}, "completiondata": map[string]any{"state": 1}},
			map[string]any{"id": 11, "name": "Hidden", "modname": "page", "uservisible": false},
			map[string]any{"id": 12, "name": "Later", "modname": "assign", "uservisible": false, "availabilityinfo": "<b>Not yet</b>"},
			map[string]any{"id": 13, "name": "Site", "modname": "url", "uservisible": true, "contents": []any{map[string]any{"type": "url", "fileurl": "https://x.test/"}}},
			map[string]any{"id": 14, "name": "Essay", "modname": "assign", "instance": 40, "uservisible": true},
			map[string]any{"id": 15, "name": "Lab", "modname": "assign", "instance": 41, "uservisible": true},
		}},
		map[string]any{"id": 2, "section": 1, "name": "Empty", "summary": "<p> </p>", "modules": []any{}},
	}
	e.f.answers["gradereport_user_get_grade_items"] = map[string]any{"usergrades": []any{map[string]any{"gradeitems": []any{
		map[string]any{"itemname": "Essay", "itemtype": "mod", "itemmodule": "assign", "cmid": 14, "gradeformatted": "2"},
		map[string]any{"itemname": "Lab", "itemtype": "mod", "itemmodule": "assign", "cmid": 15, "gradeformatted": "-"},
		map[string]any{"itemname": "Test 1", "itemtype": "manual", "gradeformatted": "3", "rangeformatted": "1&ndash;5"},
		map[string]any{"itemname": "Hidden", "itemtype": "manual", "gradeformatted": "5", "gradeishidden": true},
		map[string]any{"itemname": nil, "itemtype": "course", "gradeformatted": "2,5"},
	}}}}
	e.f.answers["mod_assign_get_submission_status"] = status(b, []string{"old.pdf", "keep.txt"}, "<p>before</p>", "submitted", true)
	c, err := e.m.Course(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Deutsch & Co" || len(c.Sections) != 1 {
		t.Fatalf("%+v", c)
	}
	mods := c.Sections[0].Modules
	var ids []string
	for _, md := range mods {
		ids = append(ids, str(md.CMID))
	}
	eq(t, ids, []string{"10", "12", "13", "14", "15"})
	// assignments carry status and grade; a restricted one is not asked about
	eq(t, []any{*mods[3].Status, *mods[3].Grade, *mods[4].Status, mods[4].Grade}, []any{"submitted", "2", "submitted", (*string)(nil)})
	n := 0
	for _, fn := range e.f.callNames() {
		if fn == "mod_assign_get_submission_status" {
			n++
		}
	}
	if mods[1].Status != nil || n != 2 {
		t.Fatalf("status %v calls %d", mods[1].Status, n)
	}
	// the grade list keeps only graded items that are not on an assignment row; the course total stands alone
	eq(t, *c.Total, "2,5")
	if len(c.Grades) != 1 || c.Grades[0].Name != "Test 1" || c.Grades[0].Grade != "3" || c.Grades[0].Range != "1\u20135" {
		t.Fatalf("%+v", c.Grades)
	}
	if !mods[0].Done || mods[0].Files[0].Name != "s.pdf" || !strings.HasPrefix(mods[0].Files[0].View, "/api/moodle/file?url=https%3A") {
		t.Fatalf("%+v", mods[0])
	}
	eq(t, []any{*mods[1].Restricted, mods[2].Link}, []any{"Not yet", any("https://x.test/")})

	// the HTTP answer keeps Python's key order
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle/courses/2", nil))
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), `{"id":2,"name":"Deutsch & Co","total":"2,5","grades":[{"name":"Test 1","type":"manual","total":false,"cmid":null,"grade":"3"`) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	// the tool output: lean rows, section 0 has no number (Python drops 0 like False)
	out, err := e.m.courseContentsTool(ctx, core.Args{"course_id": json.Number("2")})
	if err != nil {
		t.Fatal(err)
	}
	js := out[0].Text
	if !strings.HasPrefix(js, `{"course_id": 2, "course": "Deutsch & Co", "sections": [{"name": "General", "modules": [{"cmid": 10, "name": "Script", "type": "resource", "done": true, "files": [{"name": "s.pdf", "url": "`) ||
		!strings.Contains(js, `{"cmid": 12, "name": "Later", "type": "assign", "restricted": "Not yet"}`) ||
		!strings.Contains(js, `{"cmid": 14, "name": "Essay", "type": "assign", "instance": 40, "submission": "submitted", "grade": "2"}`) {
		t.Fatal(js)
	}
	if _, err := e.m.courseContentsTool(ctx, core.Args{"course_id": json.Number("2"), "section": "nope"}); core.ToolText(err) != "Bad arguments: no section matches 'nope'" {
		t.Fatal(err)
	}
	if _, err := e.m.courseContentsTool(ctx, core.Args{}); core.ToolText(err) != "Bad arguments: course_contents_tool() missing 1 required positional argument: 'course_id'" {
		t.Fatal(err)
	}
}

func TestChoice(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_choice_get_choices_by_courses"] = map[string]any{"choices": []any{map[string]any{"id": 5, "coursemodule": 50, "name": "Termin &amp; Co", "intro": "<p>x</p>", "allowupdate": false, "allowmultiple": false, "limitanswers": true}}}
	e.f.answers["mod_choice_get_choice_options"] = map[string]any{"options": []any{
		map[string]any{"id": 1, "text": "A &amp; B", "maxanswers": 2, "countanswers": 2, "checked": false, "disabled": true},
		map[string]any{"id": 2, "text": "C", "maxanswers": 2, "countanswers": 0, "checked": false, "disabled": false},
	}}
	e.f.answers["mod_choice_get_choice_results"] = map[string]any{"options": []any{map[string]any{"id": 1, "text": "A", "userresponses": []any{map[string]any{"userid": 9, "fullname": "Other One"}}, "numberofuser": 1}, map[string]any{"id": 0, "text": "Not answered yet"}}}
	c, err := e.m.Choice(ctx, 50, 2)
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Termin & Co" || c.Answered || !c.CanAnswer {
		t.Fatalf("%+v", c)
	}
	eq(t, core.PyJSON(c.Options[0]), `{"id": 1, "text": "A & B", "checked": false, "disabled": true, "count": 2, "max": 2, "people": ["Other One"]}`)
	if err := e.m.AnswerChoice(ctx, 50, 2, []int64{1, 2}); code(err) != "bad_request" {
		t.Fatal(err)
	}
	e.f.answers["mod_choice_submit_choice_response"] = map[string]any{"answers": []any{}, "warnings": []any{}}
	if err := e.m.AnswerChoice(ctx, 50, 2, []int64{2}); err != nil {
		t.Fatal(err)
	}
	eq(t, e.f.last(), call{"mod_choice_submit_choice_response", map[string]string{"choiceid": "5", "responses[0]": "2"}})
	// picked and no changing allowed: read only; my pick is also found through the published results
	e.f.answers["mod_choice_get_choice_results"] = map[string]any{"options": []any{map[string]any{"id": 2, "text": "C", "userresponses": []any{map[string]any{"userid": 7, "fullname": "Me"}}, "numberofuser": 1}}}
	c, _ = e.m.Choice(ctx, 50, 2)
	if !c.Answered || c.CanAnswer || !c.Options[1].Checked {
		t.Fatalf("%+v", c)
	}
	// closed: no options from Moodle, the rows come from the results, with the reason
	e.f.answers["mod_choice_get_choice_options"] = map[string]any{"options": []any{}, "warnings": []any{map[string]any{"message": "This activity closed"}}}
	e.m.DropCache()
	c, _ = e.m.Choice(ctx, 50, 2)
	if c.Note != "This activity closed" || c.CanAnswer || len(c.Options) != 1 || str(c.Options[0].ID) != "2" {
		t.Fatalf("%+v", c)
	}
	eq(t, core.PyJSON(c), `{"id": 5, "cmid": 50, "name": "Termin & Co", "intro": "<p>x</p>", "multiple": false, "answered": true, "canAnswer": false, "note": "This activity closed", "options": [{"id": 2, "text": "C", "checked": true, "disabled": true, "count": 1, "max": null, "people": ["Me"]}], "unanswered": []}`)
}

const pub = `<div role="main"><h2>Infos &amp; Files</h2>
<input type="submit" value="Edit/upload files">
<div id="id_myfilescontainer"><table class="table table-striped w-100"><tr><th>Own files</th><td>
<a href="https://moodle.test/mod/publication/view.php?id=9&amp;download=11">Mine.pdf<span class="visually-hidden"> PDF</span></a></td></tr></table></div>
<table class="flexible table table-striped table-hover publications"><thead><tr><th>x</th></tr></thead><tbody>
<tr id="r0"><td class="c0"><input></td><td class="c1"><img> <a href="https://moodle.test/mod/publication/view.php?id=9&amp;download=12">Theirs &amp; co.zip<span class="visually-hidden"> ZIP</span></a></td>
<td class="c2"><span>Wednesday, 4 November 2026, 11:21 AM</span></td><td class="c3"><a>MM</a> <a>Max Muster</a></td></tr>
</tbody></table>{more}</div>`

func TestPublication(t *testing.T) {
	e := setup(t)
	page := func(more string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Replace(pub, "{more}", more, 1)))
		}
	}
	e.f.pages["/mod/publication/view.php?id=9&page=0"] = page(`<a href="view.php?id=9&amp;allfilespage=0&amp;page=1">2</a>`)
	e.f.pages["/mod/publication/view.php?id=9&page=1"] = page("")
	p, err := e.m.Publication(ctx, 9)
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, s := range e.f.sent {
		sent = append(sent, s.Fn)
	}
	eq(t, sent, []string{"GET /mod/publication/view.php?id=9&page=0", "GET /mod/publication/view.php?id=9&page=1"})
	if !p.CanUpload || len(p.Files) != 2 {
		t.Fatalf("%+v", p)
	}
	eq(t, p.Own, []OwnFile{{ID: 11, Name: "Mine.pdf"}})
	eq(t, p.Files[0], PubFile{ID: 12, Name: "Theirs & co.zip", Modified: "Wednesday, 4 November 2026, 11:21 AM", By: "Max Muster"})
	if e.f.logins != 0 {
		t.Fatal("token login used")
	}
}

func TestWebSessionLogsInAgainOnce(t *testing.T) {
	e := setup(t)
	e.f.pages["/x"] = func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }
	r, err := e.m.web(ctx, "/x", nil)
	if err != nil || r.text() != "ok" {
		t.Fatal(err)
	}
	// the session runs out: one fresh login
	e.m.webc.Jar, _ = cookiejar.New(nil)
	if r, err = e.m.web(ctx, "/x", nil); err != nil || r.text() != "ok" {
		t.Fatal(err)
	}
	// a refused website login is an error, never a loop
	e.m.webc = nil
	e.f.password = "changed"
	if _, err := e.m.web(ctx, "/x", nil); code(err) != "web_login" {
		t.Fatal(err)
	}
}

const view = `<form action="x"><input name="id" type="hidden" value="9" /><input name="sesskey" type="hidden" value="SK" />
<input type="submit" class="btn" name="gotoupload" value="Edit/upload files"></form>`

const upload = `<form action="upload.php"><input name="id" type="hidden" value="7" /><input name="cmid" type="hidden" value="9" />
<input name="sesskey" type="hidden" value="SK" /><input name="_qf__mod_publication_upload_form" type="hidden" value="1" />
<input value="555" name="attachment_filemanager" type="hidden" id="id_attachment_filemanager" /></form>
<a href="x?maxbytes=1000&amp;maxfiles=2&amp;ctx=1">
<script>M.form_filemanager.init(Y, {"list":[{"filename":"old.pdf","filepath":"\/","size":"3"}]});</script>`

func TestChangePublication(t *testing.T) {
	e := setup(t)
	e.f.pages["/mod/publication/view.php?id=9"] = func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(view)) }
	e.f.pages["/mod/publication/view.php"] = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mod/publication/upload.php?id=7", http.StatusSeeOther)
	}
	e.f.pages["/mod/publication/upload.php?id=7"] = func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(upload)) }
	e.f.pages["/repository/draftfiles_ajax.php?action=delete"] = func(w http.ResponseWriter, r *http.Request) { writeJSON(w, true) }
	e.f.pages["/mod/publication/upload.php"] = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/mod/publication/view.php?id=9", http.StatusSeeOther)
	}
	fields, form, err := e.m.uploadFormOf(ctx, 9)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, *form, uploadForm{ItemID: 555, MaxFiles: 2, MaxBytes: 1000, Files: []string{"old.pdf"}})
	eq(t, []string{getPair(fields, "sesskey"), getPair(fields, "attachment_filemanager"), getPair(fields, "cmid")}, []string{"SK", "555", "9"})
	if err := e.m.ChangePublication(ctx, 9, []source{{Name: "a", Data: []byte("1")}, {Name: "b", Data: []byte("2")}}, nil); code(err) != "bad_request" {
		t.Fatal(err) // 1 kept + 2 new > 2
	}
	if err := e.m.ChangePublication(ctx, 9, []source{{Name: "big", Data: bytes.Repeat([]byte("x"), 2000)}}, nil); code(err) != "bad_request" {
		t.Fatal(err)
	}
	e.f.sent = nil
	if err := e.m.ChangePublication(ctx, 9, []source{{Name: "old.pdf", Data: []byte("NEW")}}, nil); err != nil {
		t.Fatal(err)
	}
	// same name: removed from the draft first, uploaded into the same draft, then the form is saved
	var paths []string
	for _, s := range e.f.sent {
		paths = append(paths, s.Fn)
	}
	eq(t, paths, []string{"GET /mod/publication/view.php?id=9", "POST /mod/publication/view.php", "GET /mod/publication/upload.php?id=7",
		"POST /repository/draftfiles_ajax.php?action=delete", "POST /mod/publication/upload.php", "GET /mod/publication/view.php?id=9"})
	eq(t, e.f.sent[1].Form, map[string]string{"id": "9", "sesskey": "SK", "gotoupload": "Edit/upload files"})
	eq(t, e.f.sent[3].Form, map[string]string{"sesskey": "SK", "itemid": "555", "filepath": "/", "filename": "old.pdf"})
	eq(t, []string{e.f.sent[4].Form["submitbutton"], e.f.sent[4].Form["attachment_filemanager"]}, []string{"Save changes", "555"})
	eq(t, e.f.uploads, [][3]string{{"555", "old.pdf", "NEW"}})

	// a page that still shows the form after saving is an error with its message
	e.f.pages["/mod/publication/upload.php"] = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<div class="form-control-feedback invalid-feedback" id="x">Too <b>big</b></div>`))
	}
	if err := e.m.ChangePublication(ctx, 9, nil, map[string]bool{"old.pdf": true}); err == nil || err.Error() != "Too big" || code(err) != "warning" {
		t.Fatal(err)
	}
}

func officeZip(files map[string]string, order ...string) []byte {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, n := range order {
		w, _ := z.Create(n)
		_, _ = w.Write([]byte(files[n]))
	}
	_ = z.Close()
	return buf.Bytes()
}

func TestOfficeText(t *testing.T) {
	docx := officeZip(map[string]string{"word/document.xml": `<w:document xmlns:w="w"><w:body><w:p><w:r><w:t>Hello</w:t><w:tab/><w:t>you</w:t></w:r></w:p><w:p><w:r><w:t>Two</w:t></w:r></w:p></w:body></w:document>`}, "word/document.xml")
	got, err := ExtractText("a.docx", "application/octet-stream", docx)
	eq(t, []any{got, err}, []any{"Hello\tyou\nTwo\n", nil})
	pptx := officeZip(map[string]string{
		"ppt/slides/slide10.xml": `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>Ten</a:t></a:r></a:p></p:sld>`,
		"ppt/slides/slide2.xml":  `<p:sld xmlns:p="p" xmlns:a="a"><a:p><a:r><a:t>Two</a:t></a:r></a:p></p:sld>`,
	}, "ppt/slides/slide10.xml", "ppt/slides/slide2.xml")
	got, _ = ExtractText("a.pptx", "", pptx)
	eq(t, got, "--- slide 2 ---\nTwo\n--- slide 10 ---\nTen\n")
	odt := officeZip(map[string]string{"content.xml": `<o:doc xmlns:o="o" xmlns:text="t"><text:h>Title</text:h><text:p>Hello <text:span>bold</text:span> end</text:p></o:doc>`}, "content.xml")
	got, _ = ExtractText("a.odt", "", odt)
	eq(t, got, "Title\nHello bold end\n")
	got, _ = ExtractText("a.py", "application/octet-stream", []byte("print(1)"))
	eq(t, got, "print(1)")
	got, _ = ExtractText("a.html", "", []byte("<p>Hi <b>there</b></p>"))
	eq(t, got, "Hi there")
	var nt *NoText
	if _, err := ExtractText("a.zip", "application/zip", []byte("PK")); !errors.As(err, &nt) {
		t.Fatal(err)
	}
	if _, err := ExtractText("a.docx", "", []byte("PK")); !errors.As(err, &nt) || nt.Msg != "not a valid office file" {
		t.Fatal(err)
	}
	bad := officeZip(map[string]string{"word/document.xml": "<w:p><w:t>x</w:p>"}, "word/document.xml")
	if _, err := ExtractText("a.docx", "", bad); !errors.As(err, &nt) || nt.Msg != "bad document xml" {
		t.Fatal(err)
	}
	eq(t, []string{suffix("a.TXT"), suffix(".bashrc"), suffix("a."), suffix("dir.x/file")}, []string{".txt", "", "", ""})
}

func TestUploadsAndSignedLinks(t *testing.T) {
	e := setup(t)
	ctx := core.WithOrigin(context.Background(), "https://school.test")
	out, err := e.m.uploadLinkTool(ctx, core.Args{"name": "../evil/na me.txt"})
	if err != nil {
		t.Fatal(err)
	}
	var link struct {
		UploadID     string `json:"upload_id"`
		URL          string `json:"url"`
		How          string `json:"how"`
		ValidMinutes int    `json:"valid_minutes"`
	}
	_ = json.Unmarshal([]byte(out[0].Text), &link)
	if !strings.HasPrefix(out[0].Text, `{"upload_id": "`) || !strings.HasPrefix(link.URL, "https://school.test/api/mcp/moodle-upload/"+link.UploadID+"?exp=") || link.ValidMinutes != 15 {
		t.Fatal(out[0].Text)
	}
	name, _ := os.ReadFile(filepath.Join(e.cfg.Path("moodle-uploads"), link.UploadID+".name"))
	eq(t, string(name), ".._evil_na me.txt")
	if _, _, err := e.m.take([]string{link.UploadID}); err == nil {
		t.Fatal("taken without bytes")
	}
	// name and remove items are Python's str(x): 3 -> "3", true -> "True", 2.50 -> "2.5"
	for arg, want := range map[any]string{json.Number("3"): "3", true: "True"} {
		out, err := e.m.uploadLinkTool(ctx, core.Args{"name": arg})
		var l struct {
			UploadID string `json:"upload_id"`
		}
		if err != nil || json.Unmarshal([]byte(out[0].Text), &l) != nil {
			t.Fatal(arg, err)
		}
		got, _ := os.ReadFile(filepath.Join(e.cfg.Path("moodle-uploads"), l.UploadID+".name"))
		eq(t, string(got), want)
	}
	rm, err := optStrList(core.Args{"remove": []any{json.Number("3"), json.Number("2.50"), true, "x.pdf"}}, "remove", true)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, rm, []string{"3", "2.5", "True", "x.pdf"})
	// PUT the bytes through the signed link
	u, _ := url.Parse(link.URL)
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("PUT", u.RequestURI(), strings.NewReader("DATA")))
	eq(t, rec.Body.String(), fmt.Sprintf(`{"upload_id":"%s","size":4}`, link.UploadID))
	taken, src, err := e.m.take([]string{link.UploadID})
	if err != nil || src[0].Name != ".._evil_na me.txt" || len(taken) != 1 {
		t.Fatal(err)
	}
	if _, _, err := e.m.take([]string{"../../etc/passwd"}); err == nil {
		t.Fatal("bad id taken")
	}
	q := u.Query()
	for _, bad := range []string{
		"/api/mcp/moodle-upload/other?exp=" + q.Get("exp") + "&sig=" + q.Get("sig"),
		u.Path + "?exp=" + fmt.Sprint(atoi(q.Get("exp"))+1) + "&sig=" + q.Get("sig"),
		u.Path + "?exp=1&sig=" + e.m.sign("upload|"+link.UploadID, 1),
	} {
		rec := httptest.NewRecorder()
		e.mux.ServeHTTP(rec, httptest.NewRequest("PUT", bad, strings.NewReader("X")))
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "Link invalid or expired") {
			t.Fatal(bad, rec.Code, rec.Body.String())
		}
	}
	// the website upload route
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/moodle/uploads?name=a.txt", strings.NewReader("abc")))
	if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), `{"id":"`) || !strings.HasSuffix(rec.Body.String(), `","size":3}`) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	for path, want := range map[string]string{
		"/api/moodle/uploads":          `{"error":"bad_request","detail":"name: Field required"}`,
		"/api/moodle/uploads?name=%20": `{"error":"bad_file","detail":"a file name is needed"}`,
	} {
		rec = httptest.NewRecorder()
		e.mux.ServeHTTP(rec, httptest.NewRequest("POST", path, strings.NewReader("abc")))
		eq(t, []any{rec.Code, sortedJSON(rec.Body.String())}, []any{400, sortedJSON(want)})
	}
}

func atoi(s string) int64 {
	var n int64
	fmt.Sscan(s, &n)
	return n
}

func TestFileRoutes(t *testing.T) {
	e := setup(t)
	e.f.files["/webservice/pluginfile.php/1/a.pdf"] = []byte("%PDF-data")
	fileURL := e.base + "/pluginfile.php/1/a.pdf"
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle/file?url="+url.QueryEscape(fileURL), nil))
	eq(t, []string{rec.Body.String(), rec.Header().Get("Content-Disposition"), rec.Header().Get("Content-Type"), rec.Header().Get("Content-Length")},
		[]string{"%PDF-data", "inline; filename*=UTF-8''a%20b.pdf", "application/pdf", "9"})
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle/file?download=1&url="+url.QueryEscape(fileURL), nil))
	eq(t, rec.Header().Get("Content-Disposition"), "attachment; filename*=UTF-8''a%20b.pdf")
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle/file?url=https%3A%2F%2Fevil.test%2Fpluginfile.php%2F1", nil))
	eq(t, rec.Code, 400)
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle/courses/x", nil))
	eq(t, sortedJSON(rec.Body.String()), sortedJSON(`{"error":"bad_request","detail":"course_id: Input should be a valid integer, unable to parse string as an integer"}`))

	// moodle_read_file: text of a PDF comes from the PDF reader, here a file that is no PDF gets the note
	ctx := core.WithOrigin(context.Background(), "https://school.test")
	out, err := e.m.readFileTool(ctx, core.Args{"url": fileURL})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out[0].Text, `{"name": "a b.pdf", "mimetype": "application/pdf", "size": 9, "download_url": "https://school.test/api/mcp/moodle-file?url=`+core.Quote(fileURL, "")+"&exp=") ||
		!strings.Contains(out[0].Text, `"note": "could not read the pdf: `) {
		t.Fatal(out[0].Text)
	}
	// the signed download link works without the app login and only for its address
	var dl struct {
		URL string `json:"download_url"`
	}
	_ = json.Unmarshal([]byte(out[0].Text), &dl)
	u, _ := url.Parse(dl.URL)
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", u.RequestURI(), nil))
	eq(t, []any{rec.Code, rec.Body.String()}, []any{200, "%PDF-data"})
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", strings.Replace(u.RequestURI(), "a.pdf", "b.pdf", 1), nil))
	eq(t, rec.Code, 403)
}

func TestReadFilePaging(t *testing.T) {
	e := setup(t)
	e.f.files["/webservice/pluginfile.php/1/a.pdf"] = []byte("x")
	// a text file: the fake always answers application/pdf, so the name decides via a text mime here
	e.f.pages = nil
	txt := strings.Repeat("ä", 10)
	srv := e.f
	srv.files["/webservice/pluginfile.php/1/t.txt"] = []byte(txt)
	old := srv.srv.Config.Handler
	srv.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "t.txt") && r.URL.Query().Get("token") == srv.token {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(txt))
			return
		}
		old.ServeHTTP(w, r)
	})
	out, err := e.m.readFileTool(ctx, core.Args{"url": e.base + "/pluginfile.php/1/t.txt", "offset": json.Number("3"), "max_chars": json.Number("4")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out[0].Text, `"total_chars": 10, "next_offset": 7, "text": "ääää"}`) {
		t.Fatal(out[0].Text)
	}
}

func TestToolsOrderAndKinds(t *testing.T) {
	e := setup(t)
	var names []string
	for _, tl := range e.m.Tools() {
		names = append(names, tl.Name)
		var v any
		if err := json.Unmarshal([]byte(tl.Properties), &v); err != nil {
			t.Fatalf("%s: %v", tl.Name, err)
		}
	}
	eq(t, names, []string{"moodle_deadlines", "moodle_courses", "moodle_course_contents", "moodle_assignment", "moodle_grades", "moodle_read_file",
		"moodle_upload_link", "upload_link", "moodle_choice", "moodle_choose", "moodle_publication", "moodle_publication_change", "moodle_submit_assignment"})
	kinds := map[string]core.Kind{}
	for _, tl := range e.m.Tools() {
		kinds[tl.Name] = tl.Kind
	}
	eq(t, []core.Kind{kinds["moodle_choose"], kinds["moodle_submit_assignment"], kinds["moodle_publication_change"], kinds["upload_link"], kinds["moodle_courses"]},
		[]core.Kind{core.Destructive, core.Destructive, core.Destructive, core.Write, core.Read})
}

func TestSubmitTool(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_assignments"] = map[string]any{"courses": []any{map[string]any{"id": 2, "fullname": "Deutsch", "assignments": []any{assign()}}}}
	e.f.answers["mod_assign_get_submission_status"] = status(e.base, nil, "", "new", true)
	if _, err := e.m.submitAssignmentTool(ctx, core.Args{"assignment_id": json.Number("40")}); core.ToolText(err) != "Bad arguments: nothing to do: give uploads, online_text, replace_files or finalize" {
		t.Fatal(err)
	}
	if _, err := e.m.submitAssignmentTool(ctx, core.Args{"assignment_id": json.Number("0"), "finalize": true}); core.ToolText(err) != "Bad arguments: give assignment_id or cmid" {
		t.Fatal(err)
	}
	if _, err := e.m.submitAssignmentTool(ctx, core.Args{"assignment_id": json.Number("40"), "uploads": []any{"nope-nope-nope-nope"}}); core.ToolText(err) != "Bad arguments: upload nope-nope-nope-nope is unknown, expired or has no file yet" {
		t.Fatal(err)
	}
	// the cmid passed as assignment_id is found too
	out, err := e.m.submitAssignmentTool(ctx, core.Args{"assignment_id": json.Number("400"), "online_text": "Hi"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out[0].Text, `{"saved": true, "finalized": false, "note": "saved as draft: not submitted for grading until finalize=true", "assignment": {"assignment_id": 40,`) {
		t.Fatal(out[0].Text)
	}
	eq(t, e.f.lastOf("mod_assign_save_submission").Form["plugindata[onlinetext_editor][text]"], "Hi")
	out, err = e.m.submitAssignmentTool(ctx, core.Args{"assignment_id": json.Number("40"), "finalize": true})
	if err != nil || !strings.HasPrefix(out[0].Text, `{"saved": false, "finalized": true, "assignment": `) {
		t.Fatal(err, out)
	}
	eq(t, e.f.last().Fn, "mod_assign_get_submission_status")
	if !contains(e.f.callNames(), "mod_assign_submit_for_grading") {
		t.Fatal("not submitted")
	}
}

func TestHomeAndToolShapes(t *testing.T) {
	e := setup(t)
	e.f.answers["core_enrol_get_users_courses"] = []any{
		map[string]any{"id": 2, "fullname": "A", "shortname": "a", "lastaccess": 100, "progress": 0},
		map[string]any{"id": 3, "fullname": "B", "shortname": "b", "lastaccess": 200, "progress": 66.5, "isfavourite": true},
		map[string]any{"id": 4, "fullname": "Old", "shortname": "o", "enddate": 1000},
	}
	e.f.answers["gradereport_overview_get_course_grades"] = map[string]any{"grades": []any{map[string]any{"courseid": 2, "grade": " 1,5 "}, map[string]any{"courseid": 3, "grade": "-"}}}
	e.f.answers["core_calendar_get_action_events_by_timesort"] = map[string]any{"events": []any{}}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle", nil))
	eq(t, strings.TrimSpace(rec.Body.String()), `{"due":[],"courses":[{"id":3,"name":"B","short":"b","progress":66,"lastAccess":"1970-01-01T00:03:20Z","ended":false,"favourite":true,"grade":null},{"id":2,"name":"A","short":"a","progress":0,"lastAccess":"1970-01-01T00:01:40Z","ended":false,"favourite":false,"grade":"1,5"}]}`)
	out, _ := e.m.coursesTool(ctx, core.Args{"include_past": true})
	eq(t, out[0].Text, `[{"id": 3, "name": "B", "short": "b", "progress_percent": 66, "last_access": "1970-01-01 01:03", "favourite": true}, {"id": 2, "name": "A", "short": "a", "last_access": "1970-01-01 01:01"}, {"id": 4, "name": "Old", "short": "o", "ended": true}]`)
	out, _ = e.m.gradesTool(ctx, core.Args{})
	eq(t, out[0].Text, `[{"course_id": 3, "course": "B", "grade": "-"}, {"course_id": 2, "course": "A", "grade": "1,5"}]`)
	rec = httptest.NewRecorder()
	e.mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/moodle/login", nil))
	eq(t, strings.TrimSpace(rec.Body.String()), fmt.Sprintf(`{"configured":true,"url":"%s","user":"me","blocked":false}`, e.base))
}

func TestRelative(t *testing.T) {
	eq(t, []string{relative(30), relative(-120), relative(3*3600 + 61), relative(-(3*86400 + 5*3600))}, []string{"now", "2m ago", "in 3h 1m", "3d 5h ago"})
	eq(t, date(ptr("2027-01-15T08:00:00Z")), "2027-01-15 09:00")
}

// D5: the website session gives up when Moodle stalls (Python: httpx timeout=60), but a slow stream that keeps
// sending is not cut.
func TestWebSessionTimeout(t *testing.T) {
	e := setup(t)
	e.m.webTimeout = 100 * time.Millisecond
	e.f.pages["/stall"] = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}
	e.f.pages["/trickle"] = func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i < 5; i++ {
			_, _ = w.Write([]byte("ab"))
			w.(http.Flusher).Flush()
			time.Sleep(40 * time.Millisecond)
		}
	}
	start := time.Now()
	if _, err := e.m.web(ctx, "/stall", nil); code(err) != "network" || time.Since(start) > time.Second {
		t.Fatal(err, time.Since(start))
	}
	r, err := e.m.web(ctx, "/trickle", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.text(); got != "ababababab" {
		t.Fatal(got)
	}
}

// M1, M2, M6: wrong argument types of the write tools and null for required ids are errors, never a write
// without the file or with id 0.
func TestToolArgsStrict(t *testing.T) {
	e := setup(t)
	e.f.answers["mod_assign_get_assignments"] = map[string]any{"courses": []any{map[string]any{"id": 2, "fullname": "Deutsch", "assignments": []any{assign()}}}}
	e.f.answers["mod_assign_get_submission_status"] = status(e.base, nil, "", "new", true)
	n40 := json.Number("40")
	for _, c := range []struct {
		tool func(context.Context, core.Args) ([]core.Content, error)
		args core.Args
		want string
	}{
		// M1: uploads as a string must not submit without the file
		{e.m.submitAssignmentTool, core.Args{"assignment_id": n40, "uploads": "abc"}, "uploads must be a list, not 'str'"},
		// null is Python's list(None or []): no uploads (not an error), a string stays one
		{e.m.submitAssignmentTool, core.Args{"assignment_id": n40, "uploads": nil}, "nothing to do: give uploads, online_text, replace_files or finalize"},
		{e.m.publicationChangeTool, core.Args{"cmid": json.Number("9"), "uploads": nil, "remove": nil}, "nothing to do: give uploads or remove"},
		{e.m.publicationChangeTool, core.Args{"cmid": json.Number("9"), "remove": []any{nil}}, "remove[0] must be a string, not 'NoneType'"},
		{e.m.publicationChangeTool, core.Args{"cmid": json.Number("9"), "remove": []any{[]any{}}}, "remove[0] must be a string, not 'list'"},
		{e.m.submitAssignmentTool, core.Args{"assignment_id": n40, "uploads": []any{json.Number("5")}}, "uploads[0] must be a string, not 'int'"},
		{e.m.submitAssignmentTool, core.Args{"assignment_id": n40, "online_text": json.Number("42")}, "online_text must be a string, not 'int'"},
		{e.m.submitAssignmentTool, core.Args{"assignment_id": n40, "finalize": "false"}, "finalize must be true or false"},
		{e.m.submitAssignmentTool, core.Args{"assignment_id": n40, "replace_files": json.Number("1")}, "replace_files must be true or false"},
		// M2: uploads or remove as a string must not report success
		{e.m.publicationChangeTool, core.Args{"cmid": json.Number("9"), "uploads": "abc"}, "uploads must be a list, not 'str'"},
		{e.m.publicationChangeTool, core.Args{"cmid": json.Number("9"), "remove": "old.pdf"}, "remove must be a list, not 'str'"},
		// M6: null for a required int is no 0
		{e.m.publicationChangeTool, core.Args{"cmid": nil, "remove": []any{"a"}}, "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"},
		{e.m.choiceTool, core.Args{"cmid": nil}, "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"},
		{e.m.chooseTool, core.Args{"cmid": nil, "option_ids": []any{json.Number("1")}}, "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"},
		{e.m.chooseTool, core.Args{"cmid": json.Number("9"), "option_ids": json.Number("1")}, "option_ids must be a list, not 'int'"},
		{e.m.chooseTool, core.Args{"cmid": json.Number("9"), "option_ids": nil}, "option_ids must be a list, not 'NoneType'"},
		{e.m.publicationTool, core.Args{"cmid": nil}, "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"},
		{e.m.courseContentsTool, core.Args{"course_id": nil}, "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"},
		{e.m.readFileTool, core.Args{"url": nil}, "url must be a string, not 'NoneType'"},
		{e.m.uploadLinkTool, core.Args{"name": nil}, "name must be a string, not 'NoneType'"},
		{e.m.uploadLinkTool, core.Args{"name": []any{"a"}}, "name must be a string, not 'list'"},
		// the Python text for a missing argument stays
		{e.m.choiceTool, core.Args{}, "choice_tool() missing 1 required positional argument: 'cmid'"},
	} {
		if _, err := c.tool(ctx, c.args); core.ToolText(err) != "Bad arguments: "+c.want {
			t.Errorf("%v: %v", c.args, core.ToolText(err))
		}
	}
	for _, fn := range e.f.callNames() {
		if fn == "mod_assign_save_submission" || fn == "mod_assign_submit_for_grading" || fn == "mod_choice_submit_choice_response" {
			t.Fatal("wrote with bad arguments:", fn)
		}
	}
	if len(e.f.sent) != 0 {
		t.Fatal("website touched with bad arguments", e.f.sent)
	}
	// integer strings with spaces work like Python's int()
	if _, err := e.m.submitAssignmentTool(ctx, core.Args{"assignment_id": " 40 ", "online_text": "Hi"}); err != nil {
		t.Fatal(err)
	}
}

// D3: moodle.json and moodle-token.json are replaced (temp file + rename), never rewritten in place.
func TestSecretFilesReplaced(t *testing.T) {
	e := setup(t)
	if _, err := e.m.Call(ctx, "core_webservice_get_site_info", nil); err != nil { // logs in: writes the token file
		t.Fatal(err)
	}
	paths := []string{e.cfg.Path("moodle.json"), e.cfg.Path("moodle-token.json")}
	for _, p := range paths {
		if err := os.Link(p, p+".old"); err != nil {
			t.Fatal(err)
		}
	}
	e.f.mu.Lock()
	e.f.token = "tok2"
	e.f.mu.Unlock()
	if err := e.m.SetLogin(ctx, e.base, "me2", "right"); err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		old, _ := os.ReadFile(p + ".old")
		now, _ := os.ReadFile(p)
		want := [][2]string{{`"me"`, `"me2"`}, {`"tok1"`, `"tok2"`}}[i]
		if !strings.Contains(string(old), want[0]) || !strings.Contains(string(now), want[1]) {
			t.Fatal(p, "rewritten in place")
		}
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Fatal(p, fi.Mode())
		}
	}
	if left, _ := filepath.Glob(filepath.Join(e.cfg.DataDir, ".*.tmp*")); len(left) != 0 {
		t.Fatal(left)
	}
}

type panicRT struct{ next http.RoundTripper }

func (p panicRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/webservice/rest/server.php" {
		panic("boom")
	}
	return p.next.RoundTrip(r)
}

// D2: a panic in the shared cached call is an error for every waiter (and the server lives on); the next call
// runs again.
func TestCachedPanicIsAnError(t *testing.T) {
	e := setup(t)
	if _, err := e.m.Call(ctx, "core_webservice_get_site_info", nil); err != nil { // token first
		t.Fatal(err)
	}
	e.m.SetTransport(panicRT{e.f.srv.Client().Transport})
	if _, err := e.m.Cached(ctx, "core_webservice_get_site_info", nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
	e.m.SetTransport(e.f.srv.Client().Transport)
	if _, err := e.m.Cached(ctx, "core_webservice_get_site_info", nil); err != nil {
		t.Fatal(err)
	}
	// fan-out: a panic in one branch of the course page is an error, not a crash
	e.m.SetTransport(panicRT{e.f.srv.Client().Transport})
	e.m.DropCache()
	if _, err := e.m.Home(ctx); err == nil {
		t.Fatal("no error")
	}
}
