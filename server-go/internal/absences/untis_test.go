package absences

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// fakeUntis is a WebUntis stand-in: school "spengergasse", user "u", password "p".
type fakeUntis struct {
	srv    *httptest.Server
	logins atomic.Int32
	mu     sync.Mutex
	calls  []string
	slow   time.Duration // authenticate takes this long
	hold   chan struct{} // getHolidays (only the absence sync asks it) waits for this when set
}

func newFake(t *testing.T) *fakeUntis {
	f := &fakeUntis{}
	raw := rawMap(nil)
	writeJSON := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux := http.NewServeMux()
	mux.HandleFunc("POST /WebUntis/jsonrpc.do", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("school") != "spengergasse" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			ID     string
			Method string
			Params map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.calls = append(f.calls, req.Method)
		f.mu.Unlock()
		res := func(v any) { writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": v}) }
		if req.Method != "authenticate" && !strings.Contains(r.Header.Get("Cookie"), "JSESSIONID=s1") {
			writeJSON(w, map[string]any{"error": map[string]any{"code": -8520, "message": "not authenticated"}})
			return
		}
		switch req.Method {
		case "authenticate":
			f.logins.Add(1)
			time.Sleep(f.slow)
			if req.Params["password"] != "p" {
				writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -8504, "message": "bad credentials"}})
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "traceId", Value: "t"})
			res(map[string]any{"sessionId": "s1", "personId": 1, "personType": 5, "klasseId": 7})
		case "getCurrentSchoolyear":
			res(raw["schoolyear"])
		case "getHolidays":
			if f.hold != nil {
				<-f.hold
			}
			res(raw["holidays"])
		case "getTimegridUnits":
			res(raw["timegrid"])
		case "getTimetable":
			o := req.Params["options"].(map[string]any)
			var out []any
			for _, l := range raw["lessons"].([]any) {
				d := float64(l.(map[string]any)["date"].(int))
				if d >= o["startDate"].(float64) && d <= o["endDate"].(float64) {
					m := map[string]any{}
					for k, v := range l.(map[string]any) {
						m[k] = v
					}
					m["te"] = []any{map[string]any{"name": "ABC"}}
					m["ro"] = []any{map[string]any{"name": "B4.12"}}
					out = append(out, m)
				}
			}
			res(out)
		case "logout":
			res(nil)
		}
	})
	mux.HandleFunc("GET /WebUntis/api/classreg/absences/students", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"data": map[string]any{"absences": raw["absences"]}})
	})
	mux.HandleFunc("GET /WebUntis/api/classreg/absencetimes/student", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("excludeLateness") == "true" {
			writeJSON(w, map[string]any{"data": map[string]any{"absenceTimes": raw["absenceTimes"]}})
		} else {
			writeJSON(w, map[string]any{"data": map[string]any{"absenceTimes": raw["latenessTimes"]}})
		}
	})
	mux.HandleFunc("GET /WebUntis/api/token/new", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("h." + base64.RawURLEncoding.EncodeToString([]byte(`{"tenant_id":123}`)) + ".s\n"))
	})
	mux.HandleFunc("GET /WebUntis/api/rest/view/v1/app/data", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Tenant-Id") != "123" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer h.") {
			w.WriteHeader(401)
			return
		}
		writeJSON(w, map[string]any{"user": map[string]any{"person": map[string]any{"displayName": "Test Person"}}})
	})
	mux.HandleFunc("GET /WebUntis/api/exams", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("klasseId") != "7" {
			w.WriteHeader(400)
			return
		}
		writeJSON(w, map[string]any{"data": map[string]any{"exams": []any{
			map[string]any{"examDate": 20261012, "startTime": 1000, "endTime": 1050, "examType": "SA", "subject": "D", "name": "D", "teachers": []any{"X"}},
			map[string]any{"examDate": 20261008, "startTime": 800, "endTime": 850, "examType": "TE", "subject": "AM", "name": "Test 1", "grade": ""},
		}}})
	})
	mux.HandleFunc("GET /WebUntis/api/homeworks/lessons", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"data": homeworkData()})
	})
	mux.HandleFunc("POST /search", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Params []map[string]string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, map[string]any{"result": map[string]any{"schools": []any{
			map[string]any{"server": "spengergasse.webuntis.com", "loginName": "spengergasse", "search": req.Params[0]["search"]},
			map[string]any{"server": "other.webuntis.com", "loginName": "other"},
		}}})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func homeworkData() map[string]any {
	return map[string]any{
		"lessons":  []any{map[string]any{"id": 7, "subject": "E1"}},
		"teachers": []any{map[string]any{"id": 3, "name": "XYZ"}},
		"records":  []any{map[string]any{"homeworkId": 1, "teacherId": 3}},
		"homeworks": []any{
			map[string]any{"id": 1, "lessonId": 7, "date": 20261103, "dueDate": 20261117, "text": "Essay", "completed": false},
			map[string]any{"id": 2, "lessonId": 7, "date": 20261103, "dueDate": 20261111, "text": "Read", "completed": true},
		},
	}
}

func withFake(t *testing.T, a *Absences) *fakeUntis {
	f := newFake(t)
	a.untis.base = func(server string) string { return f.srv.URL + "/WebUntis" }
	a.untis.searchURL = f.srv.URL + "/search"
	return f
}

func TestLoginResolvesTheSchoolLoginName(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	if err := a.setLogin(t.Context(), "spengergasse.webuntis.com", "HTL Spengergasse", "u", "p", "Wien"); err != nil {
		t.Fatal(err)
	}
	if l := a.loadLogin(); l == nil || l.School != "spengergasse" || l.Place != "Wien" {
		t.Fatal(l)
	}
	if f.logins.Load() != 1 { // the 404 try never reached a password check
		t.Fatal(f.logins.Load())
	}
	// an empty school field is looked up before the one login check; an empty password keeps the stored one
	if err := a.setLogin(t.Context(), "https://spengergasse.webuntis.com/WebUntis/", "", "u2", "", "Wien"); err != nil {
		t.Fatal(err)
	}
	if l := a.loadLogin(); l.User != "u2" || l.Password != "p" || l.School != "spengergasse" {
		t.Fatal(l)
	}
	// unchanged login: no check at WebUntis
	n := f.logins.Load()
	if err := a.setLogin(t.Context(), "spengergasse.webuntis.com", "spengergasse", "u2", "", "Graz"); err != nil || f.logins.Load() != n || a.loadLogin().Place != "Graz" {
		t.Fatal(err)
	}
}

func TestRejectedLoginCoolsDown(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	err := a.setLogin(t.Context(), "spengergasse.webuntis.com", "spengergasse", "u", "wrong", "")
	if err == nil || err.Error() != "WebUntis rejects the user name or password" || a.loadLogin() != nil {
		t.Fatal(err)
	}
	err = a.setLogin(t.Context(), "spengergasse.webuntis.com", "spengergasse", "u", "wrong2", "")
	if err == nil || err.Error() != "WebUntis just rejected a login, try again in a minute" || f.logins.Load() != 1 {
		t.Fatal(err, f.logins.Load())
	}
	a.now = func() time.Time { return vienna12("2026-10-06").Add(2 * time.Minute) }
	if err := a.setLogin(t.Context(), "nope.webuntis.com", "x", "u", "p", ""); err == nil || !strings.HasPrefix(err.Error(), "School not found on this server") {
		t.Fatal(err)
	}
}

func TestSyncPullsAndStoresTheRawAnswer(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	if err := a.saveLogin(&Login{"spengergasse.webuntis.com", "spengergasse", "u", "p", "Wien"}); err != nil {
		t.Fatal(err)
	}
	st, err := a.sync(t.Context(), false)
	if err != nil || st.LastSync == nil || st.LastError != nil || st.Stale || st.Blocked {
		t.Fatal(st, err)
	}
	snap, err := a.loadSnapshot()
	if err != nil || snap.Name != "Test Person" || snap.Klasse != "5XHIF" || len(snap.Absences) != 2 || len(snap.Lessons) != 6 {
		t.Fatal(snap, err)
	}
	want := buildSnapshot(mustRaw(t, nil))
	want.FetchedAt = snap.FetchedAt
	if !reflect.DeepEqual(snap.Absences, want.Absences) || !reflect.DeepEqual(snap.Parts, want.Parts) {
		t.Fatal(snap.Absences, want.Absences)
	}
	if f.calls[len(f.calls)-1] != "logout" {
		t.Fatal(f.calls)
	}
	// fresh data and the 60 s gap: no new pull
	n := f.logins.Load()
	if _, err := a.sync(t.Context(), true); err != nil || f.logins.Load() != n {
		t.Fatal(err)
	}
}

func TestSyncBlocksARejectedStoredLogin(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	login := &Login{"spengergasse.webuntis.com", "spengergasse", "u", "old", ""}
	_ = a.saveLogin(login)
	st, err := a.sync(t.Context(), true)
	if err != nil || !st.Blocked || st.LastError == nil || *st.LastError != "WebUntis rejects the stored login" {
		t.Fatal(st, err)
	}
	a.now = func() time.Time { return vienna12("2026-10-06").Add(time.Hour) }
	if _, err := a.sync(t.Context(), true); err != nil || f.logins.Load() != 1 {
		t.Fatal(f.logins.Load())
	}
	// timetable tools respect the block too
	if got, _ := call(t, a, "timetable", nil); !strings.HasPrefix(got, "login_blocked") || f.logins.Load() != 1 {
		t.Fatal(got)
	}
}

// D8: the absence sync and the timetable tools share one WebUntis login lock, so a wrong stored password is
// tried once even when both run at the same time.
func TestSyncAndTimetableTryAWrongPasswordOnce(t *testing.T) {
	a := newArea(t, vienna12("2026-11-10"))
	f := withFake(t, a)
	f.slow = 50 * time.Millisecond
	_ = a.saveLogin(&Login{"spengergasse.webuntis.com", "spengergasse", "u", "bad", ""})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				_, _ = a.sync(t.Context(), true)
			} else {
				_, _ = call(t, a, "timetable", core.Args{"from": "2026-11-10", "to": "2026-11-10"})
			}
		}()
	}
	wg.Wait()
	if f.logins.Load() != 1 {
		t.Fatal("logins", f.logins.Load())
	}
}

func TestRejectedLoginBlocksTimetableAndIsNeverRetried(t *testing.T) {
	a := newArea(t, vienna12("2026-11-10"))
	f := withFake(t, a)
	login := &Login{"spengergasse.webuntis.com", "spengergasse", "u", "bad", ""}
	_ = a.saveLogin(login)
	for range 2 {
		if got, _ := call(t, a, "timetable", core.Args{"from": "2026-11-10", "to": "2026-11-10"}); !strings.HasPrefix(got, "login_blocked") {
			t.Fatal(got)
		}
	}
	if f.logins.Load() != 1 {
		t.Fatal(f.logins.Load())
	}
	if b := a.getMeta("auth_blocked"); b == nil || *b != loginHash(login) {
		t.Fatal(b)
	}
}

func TestTimetableExamsHomeworkTools(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	_ = a.saveLogin(&Login{"spengergasse.webuntis.com", "spengergasse", "u", "p", ""})

	got, err := call(t, a, "timetable", core.Args{"from": "2026-09-28", "to": "2026-09-28"})
	want := `[{"day": "2026-09-28 Mon", "time": "08:00-08:50", "subject": "AM", "subject_name": "AM lang", "teachers": ["ABC"], "rooms": ["B4.12"]}, ` +
		`{"day": "2026-09-28 Mon", "time": "08:50-09:40", "subject": "AM", "subject_name": "AM lang", "teachers": ["ABC"], "rooms": ["B4.12"]}, ` +
		`{"day": "2026-09-28 Mon", "time": "09:55-10:45", "subject": "D", "subject_name": "D lang", "teachers": ["ABC"], "rooms": ["B4.12"]}, ` +
		`{"day": "2026-09-28 Mon", "time": "10:45-11:35", "subject": "D", "subject_name": "D lang", "teachers": ["ABC"], "rooms": ["B4.12"], "status": "cancelled"}]`
	if err != nil || got != want {
		t.Fatalf("%v\n%s", err, got)
	}
	// cached: no second login
	n := f.logins.Load()
	if _, err := call(t, a, "timetable", core.Args{"from": "2026-09-28", "to": "2026-09-28"}); err != nil || f.logins.Load() != n {
		t.Fatal(err)
	}
	if got, _ := call(t, a, "timetable", core.Args{"from": "2026-09-01", "to": "2026-10-28"}); got != "Bad arguments: at most 31 days at once" {
		t.Fatal(got)
	}
	if got, _ := call(t, a, "exams", core.Args{"from": "2026-10-10", "to": "2026-10-01"}); got != "Bad arguments: to is before from" {
		t.Fatal(got)
	}

	got, err = call(t, a, "exams", nil)
	want = `[{"day": "2026-10-08 Thu", "time": "08:00-08:50", "type": "Test", "subject": "AM", "name": "Test 1", "in": "in 2 days"}, ` +
		`{"day": "2026-10-12 Mon", "time": "10:00-10:50", "type": "Schularbeit", "subject": "D", "teachers": ["X"], "in": "in 6 days"}]`
	if err != nil || got != want {
		t.Fatalf("%v\n%s", err, got)
	}
	got, err = call(t, a, "homework", core.Args{"all": true})
	if err != nil || !strings.HasPrefix(got, `[{"due": "2026-11-11 Wed", "subject": "E1", "text": "Read", "assigned": "2026-11-03 Tue", "completed": true}`) {
		t.Fatal(got)
	}
}

func TestLessonStatusAndOriginalTeacher(t *testing.T) {
	p := map[string]any{
		"date": json.Number("20261110"), "startTime": json.Number("800"), "endTime": json.Number("850"), "code": "irregular", "lstext": "Kapitel 3",
		"su": []any{map[string]any{"name": "AM", "longname": "Mathematik"}}, "te": []any{map[string]any{"name": "---", "orgname": "ABC"}},
		"ro": []any{map[string]any{"name": "B4.12"}}, "activityType": "Unterricht",
	}
	want := `{"day": "2026-11-10 Tue", "time": "08:00-08:50", "subject": "AM", "subject_name": "Mathematik", "rooms": ["B4.12"], "status": "changed (no teacher)", "was_teachers": ["ABC"], "topic": "Kapitel 3"}`
	if got := core.PyJSON(lessonOut(p)); got != want {
		t.Fatal(got)
	}
	p["code"] = "cancelled"
	p["te"] = []any{map[string]any{"name": "ABC"}}
	if s, _ := lessonOut(p).Get("status"); s != "cancelled" {
		t.Fatal(s)
	}
}

func TestExamInDays(t *testing.T) {
	e := map[string]any{"examDate": json.Number("20261112"), "startTime": json.Number("1000"), "endTime": json.Number("1050"), "examType": "SA", "subject": "D", "name": "D", "teachers": []any{"X"}}
	day := func(s string) time.Time { d, _ := parseISO(s); return d }
	o := examOut(e, day("2026-11-10"))
	typ, _ := o.Get("type")
	in, _ := o.Get("in")
	if _, has := o.Get("name"); typ != "Schularbeit" || in != "in 2 days" || has {
		t.Fatal(o)
	}
	if in, _ := examOut(e, day("2026-11-11")).Get("in"); in != "tomorrow" {
		t.Fatal(in)
	}
	if in, _ := examOut(e, day("2026-11-14")).Get("in"); in != "2 days ago" {
		t.Fatal(in)
	}
}

func TestHomeworkSubjectTeacherAndCompleted(t *testing.T) {
	b, _ := json.Marshal(homeworkData())
	v, _ := decodeJSON(b)
	want := `[{"due": "2026-11-17 Tue", "subject": "E1", "text": "Essay", "assigned": "2026-11-03 Tue", "teacher": "XYZ"}]`
	if got := core.PyJSON(homeworkOut(v.(map[string]any), false)); got != want {
		t.Fatal(got)
	}
	all := homeworkOut(v.(map[string]any), true)
	if t0, _ := all[0].(core.O).Get("text"); len(all) != 2 || t0 != "Read" {
		t.Fatal(all)
	}
}

// D3: untis.json is replaced (temp file + rename), never rewritten in place: a hard link to the old file keeps
// the old login, the new file is 0600 and no temp file stays.
func TestSaveLoginReplacesTheFile(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	p := a.d.Cfg.Path("untis.json")
	_ = a.saveLogin(&Login{"s", "spengergasse", "u", "one", ""})
	if err := os.Link(p, p+".old"); err != nil {
		t.Fatal(err)
	}
	if err := a.saveLogin(&Login{"s", "spengergasse", "u", "two", ""}); err != nil {
		t.Fatal(err)
	}
	old, _ := os.ReadFile(p + ".old")
	if !strings.Contains(string(old), `"one"`) || a.loadLogin().Password != "two" {
		t.Fatal("rewritten in place", string(old))
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".untis.json.tmp*")); len(left) != 0 {
		t.Fatal(left)
	}
}

// D2: a panic in the background sync is an error for the waiters, not a dead server, and the next sync can run.
func TestSyncPanicIsAnError(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	_ = a.saveLogin(&Login{"spengergasse.webuntis.com", "spengergasse", "u", "p", ""})
	a.untis.base = func(string) string { panic("boom") }
	if _, err := a.sync(t.Context(), true); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatal(err)
	}
	a.untis.base = func(string) string { return f.srv.URL + "/WebUntis" }
	a.now = func() time.Time { return vienna12("2026-10-06").Add(time.Hour) }
	if st, err := a.sync(t.Context(), true); err != nil || st.LastSync == nil {
		t.Fatal(st, err)
	}
	// the lock shared with the timetable tools was released
	if _, err := call(t, a, "timetable", core.Args{"from": "2026-10-06", "to": "2026-10-06"}); err != nil {
		t.Fatal(err)
	}
}

// D8: the shared WebUntis gate covers the login only: a timetable tool runs while a long sync pulls, and
// waiting for the gate ends with the request.
func TestTimetableRunsDuringASyncAndGateWaitIsCancellable(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	f := withFake(t, a)
	_ = a.saveLogin(&Login{"spengergasse.webuntis.com", "spengergasse", "u", "p", ""})
	f.hold = make(chan struct{})
	done := make(chan error, 1)
	go func() { _, err := a.sync(context.Background(), true); done <- err }()
	for f.logins.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	got := make(chan error, 1)
	go func() {
		_, err := call(t, a, "timetable", core.Args{"from": "2026-10-06", "to": "2026-10-06"})
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the timetable waits for the whole sync")
	}
	close(f.hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	a.tt.gate <- struct{}{} // a login in progress
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := a.fetch(ctx, "other", func(*session) (any, error) { return nil, nil })
	<-a.tt.gate
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatal(err, time.Since(start))
	}
}
