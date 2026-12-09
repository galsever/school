package absences

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

func newArea(t *testing.T, now time.Time) *Absences {
	t.Helper()
	cfg := &core.Config{DataDir: t.TempDir(), MCPToken: "test-token"}
	a, err := New(core.Deps{
		Cfg:    cfg,
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Signer: core.NewSigner(cfg.MCPToken),
		Guard:  func(h http.Handler) http.Handler { return h },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.now = func() time.Time { return now }
	a.untis.base = func(string) string { return "http://127.0.0.1:1/WebUntis" } // never the real WebUntis
	a.untis.searchURL = "http://127.0.0.1:1/search"
	return a
}

func vienna12(day string) time.Time {
	t, _ := time.ParseInLocation("2006-01-02 15:04", day+" 12:00", vienna)
	return t
}

func seeded(t *testing.T, now time.Time) *Absences {
	t.Helper()
	a := newArea(t, now)
	if err := a.saveSnapshot(rawMap(nil)); err != nil {
		t.Fatal(err)
	}
	return a
}

func call(t *testing.T, a *Absences, name string, args core.Args) (string, error) {
	t.Helper()
	for _, tool := range a.Tools() {
		if tool.Name == name {
			// arguments arrive as decoded JSON with numbers as json.Number
			b, _ := json.Marshal(args)
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.UseNumber()
			var in core.Args
			_ = dec.Decode(&in)
			out, err := tool.Handler(core.WithOrigin(context.Background(), "https://hub.test"), in)
			if err != nil {
				return core.ToolText(err), err
			}
			return out[0].Text, nil
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

// Expected texts come from the Python tools on the same fixture (absences_api.py).
const (
	pyAbsenceDays = `{"sync": {"last_sync": null, "error": null, "login_blocked": true}, "days": [{"date": "2026-09-29", "weekday": "Di", "absences": [{"time": "09:55-10:07", "lessons": "3. Stunde", "subjects": ["D"], "late": true, "webuntis": "offen", "late_minutes": 12, "webuntis_reason": "Verspätung"}], "excused": false, "only_late": true, "reason": null, "exported_at": null, "asked_at": null}, {"date": "2026-09-28", "weekday": "Mo", "absences": [{"time": "08:00-09:40", "lessons": "1. bis 2. Stunde", "subjects": ["AM"], "late": false, "webuntis": "entschuldigt", "webuntis_reason": "Krankheit"}], "excused": true, "only_late": false, "reason": "Krank (Fieber)", "exported_at": null, "asked_at": null}]}`
	pyOpenOnly    = `{"sync": {"last_sync": null, "error": null, "login_blocked": true}, "days": [{"date": "2026-09-29", "weekday": "Di", "absences": [{"time": "09:55-10:07", "lessons": "3. Stunde", "subjects": ["D"], "late": true, "webuntis": "offen", "late_minutes": 12, "webuntis_reason": "Verspätung"}], "excused": false, "only_late": true, "reason": null, "exported_at": null, "asked_at": null}]}`
	pyYear        = `{"sync": {"last_sync": null, "error": null, "login_blocked": true}, "range": {"from": "2026-09-07", "to": "2027-07-04", "label": "Schuljahr"}, "total": {"subject": "Gesamt", "name": "Alle Fächer", "held": 6, "present": 4, "excused": 2, "unexcused": 0, "present_percent": 66.7}, "subjects": [{"subject": "AM", "name": "AM lang", "held": 2, "present": 0, "excused": 2, "unexcused": 0, "present_percent": 0.0}, {"subject": "D", "name": "D lang", "held": 2, "present": 2, "excused": 0, "unexcused": 0, "present_percent": 100.0}, {"subject": "POS", "name": "POS lang", "held": 2, "present": 2, "excused": 0, "unexcused": 0, "present_percent": 100.0}]}`
	pyCustom      = `{"sync": {"last_sync": null, "error": null, "login_blocked": true}, "range": {"from": "2026-09-29", "to": "2026-09-29", "label": "2026-09-29 bis 2026-09-29"}, "total": {"subject": "Gesamt", "name": "Alle Fächer", "held": 3, "present": 3, "excused": 0, "unexcused": 0, "present_percent": 100.0}, "subjects": [{"subject": "D", "name": "D lang", "held": 1, "present": 1, "excused": 0, "unexcused": 0, "present_percent": 100.0}, {"subject": "POS", "name": "POS lang", "held": 2, "present": 2, "excused": 0, "unexcused": 0, "present_percent": 100.0}]}`
	pyGrouped     = `{"sync": {"last_sync": null, "error": null, "login_blocked": true}, "range": {"from": "2026-09-07", "to": "2027-01-31", "label": "1. Semester"}, "total": {"subject": "Gesamt", "name": "Alle Fächer", "held": 6, "present": 4, "excused": 2, "unexcused": 0, "present_percent": 66.7}, "subjects": [{"subject": "AMD", "name": "AM + D", "held": 4, "present": 2, "excused": 2, "unexcused": 0, "present_percent": 50.0}, {"subject": "POS", "name": "POS lang", "held": 2, "present": 2, "excused": 0, "unexcused": 0, "present_percent": 100.0}]}`
)

func TestToolsMatchPython(t *testing.T) {
	a := seeded(t, vienna12("2026-12-09"))
	if err := a.saveReason("2026-09-28", "  Krank (Fieber)  "); err != nil {
		t.Fatal(err)
	}
	check := func(name string, args core.Args, want string) {
		t.Helper()
		got, err := call(t, a, name, args)
		if err != nil || got != want {
			t.Fatalf("%s %v\n got %s\nwant %s", name, err, got, want)
		}
	}
	check("absence_days", nil, pyAbsenceDays)
	check("absence_days", core.Args{"open_only": true}, pyOpenOnly)
	check("attendance", core.Args{"range": "year"}, pyYear)
	check("attendance", core.Args{"from": "2026-09-29", "to": "2026-09-29"}, pyCustom)
	if err := a.saveGroup("AMD", []string{"AM", "D"}); err != nil {
		t.Fatal(err)
	}
	check("attendance", core.Args{"range": "s1"}, pyGrouped)

	if got, _ := call(t, a, "absence_days", core.Args{"from": "28.09.2026"}); got != "Bad arguments: dates are YYYY-MM-DD" {
		t.Fatal(got)
	}
}

func TestToolList(t *testing.T) {
	a := newArea(t, vienna12("2026-12-09"))
	var names []string
	kinds := map[string]core.Kind{}
	for _, tool := range a.Tools() {
		names = append(names, tool.Name)
		kinds[tool.Name] = tool.Kind
		var v any
		if tool.Properties != "" && json.Unmarshal([]byte(tool.Properties), &v) != nil {
			t.Fatalf("%s: bad properties %s", tool.Name, tool.Properties)
		}
	}
	if strings.Join(names, ",") != "absence_days,new_open_days,set_reason,attendance,excuse_pdf,refresh,timetable,exams,homework" {
		t.Fatal(names)
	}
	if kinds["set_reason"] != core.Write || kinds["new_open_days"] != core.Write || kinds["timetable"] != core.Read || kinds["excuse_pdf"] != core.Read {
		t.Fatal(kinds)
	}
	// same JSON as Python's json.dumps of the properties dict
	want := `{"date": {"type": "string", "pattern": "^\\d{4}-\\d{2}-\\d{2}$"}, "reason": {"type": "string", "maxLength": 2000}}`
	if got := a.Tools()[2].Properties; got != want {
		t.Fatal(got)
	}
	if !strings.Contains(a.Tools()[1].Description, "last 14 days") || !strings.Contains(a.Tools()[4].Description, "valid 15 min") {
		t.Fatal("descriptions")
	}
}

func TestSetReasonNewOpenDaysAndExcusePDF(t *testing.T) {
	a := seeded(t, vienna12("2026-10-06"))
	if got, _ := call(t, a, "set_reason", core.Args{"date": "2026-09-30", "reason": "x"}); got != "There is no absence on 2026-09-30." {
		t.Fatal(got)
	}
	if got, _ := call(t, a, "set_reason", core.Args{}); got != "Bad arguments: set_reason_tool() missing 2 required positional arguments: 'date' and 'reason'" {
		t.Fatal(got)
	}
	// new_open_days: 09-29 is open (09-28 is excused) and is returned only once
	got, err := call(t, a, "new_open_days", nil)
	if err != nil || !strings.Contains(got, `"date": "2026-09-29"`) || strings.Contains(got, "2026-09-28") {
		t.Fatal(got, err)
	}
	if got, _ := call(t, a, "new_open_days", nil); !strings.HasSuffix(got, `"days": []}`) {
		t.Fatal(got)
	}
	// excuse_pdf needs a reason per day
	if got, _ := call(t, a, "excuse_pdf", core.Args{"dates": []any{"2026-09-29"}}); got != "Für jeden Tag braucht es einen Grund (fehlt: 2026-09-29)" {
		t.Fatal(got)
	}
	if got, _ := call(t, a, "excuse_pdf", core.Args{"dates": []any{}}); got != "Bad arguments: dates: 1 to 60 days" {
		t.Fatal(got)
	}
	got, err = call(t, a, "set_reason", core.Args{"date": "2026-09-29", "reason": " Bus kam nicht "})
	if err != nil || got != `{"date": "2026-09-29", "reason": "Bus kam nicht"}` {
		t.Fatal(got, err)
	}
	// M3: null or a number never changes the saved reason
	for _, bad := range []core.Args{{"date": "2026-09-29", "reason": nil}, {"date": "2026-09-29", "reason": json.Number("42")}, {"date": nil, "reason": "x"}} {
		if got, _ := call(t, a, "set_reason", bad); !strings.HasPrefix(got, "Bad arguments: ") || !strings.Contains(got, "must be a string") {
			t.Fatal(bad, got)
		}
	}
	if got, _ := call(t, a, "absence_days", nil); !strings.Contains(got, `"reason": "Bus kam nicht"`) {
		t.Fatal("reason changed", got)
	}
	// M6: dates with null or a number
	for _, bad := range [][]any{{nil}, {"2026-09-29", json.Number("2026")}} {
		if got, _ := call(t, a, "excuse_pdf", core.Args{"dates": bad}); got != "Bad arguments: dates are YYYY-MM-DD" {
			t.Fatal(bad, got)
		}
	}
	got, err = call(t, a, "excuse_pdf", core.Args{"dates": []any{"2026-09-29", "2026-01-01"}})
	if err != nil {
		t.Fatal(got)
	}
	var res struct {
		URL  string
		Days []map[string]string
	}
	if err := json.Unmarshal([]byte(got), &res); err != nil || len(res.Days) != 1 || res.Days[0]["reason"] != "Bus kam nicht" {
		t.Fatal(got)
	}
	exp := vienna12("2026-10-06").Unix() + pdfLinkSeconds
	wantURL := "https://hub.test/api/mcp/pdf?dates=2026-09-29&exp=" + itoa64(exp) + "&sig=" + a.d.Signer.Sign("pdf|2026-09-29|"+itoa64(exp))
	if res.URL != wantURL {
		t.Fatal(res.URL)
	}
}

func itoa64(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestLetterNeedsAReasonAndMarksDaysExported(t *testing.T) {
	a := seeded(t, vienna12("2026-10-06"))
	if _, _, err := a.buildLetter([]string{"2026-09-28"}); err == nil || !strings.Contains(err.Error(), "2026-09-28") {
		t.Fatal("a day without a reason must not make a letter", err)
	}
	if _, _, err := a.buildLetter(nil); err == nil || err.Error() != "Keine Tage ausgewählt" {
		t.Fatal(err)
	}
	if err := a.saveReason("2026-09-28", "Krank (Fieber)"); err != nil {
		t.Fatal(err)
	}
	pdf, name, err := a.buildLetter([]string{"2026-09-28", "2026-01-01"})
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF")) || name != "Entschuldigung_Test_Person_2026-10-06.pdf" {
		t.Fatal(err, name)
	}
	snap, _ := a.loadSnapshot()
	views, _ := a.dayViews(snap)
	for _, d := range views {
		if d.Date == "2026-09-28" && (d.ExportedAt == nil || d.Reason != "Krank (Fieber)" || d.Status != "excused") {
			t.Fatal(d)
		}
	}
}

func do(t *testing.T, mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestAttachmentName(t *testing.T) {
	for in, want := range map[string]string{
		"Entschuldigung_Test_Person_2026-10-06.pdf": `attachment; filename="Entschuldigung_Test_Person_2026-10-06.pdf"`,
		"Entschuldigung_Jörg_Müller-Weiß_2026-10-06.pdf": `attachment; filename="Entschuldigung_Joerg_Mueller-Weiss_2026-10-06.pdf"; ` +
			`filename*=UTF-8''Entschuldigung_J%C3%B6rg_M%C3%BCller-Wei%C3%9F_2026-10-06.pdf`,
		`a"b;c Ł.pdf`: `attachment; filename="a_b;c L.pdf"; filename*=UTF-8''a%22b%3Bc%20%C5%81.pdf`,
		// DEL is escaped, letters NFKD leaves alone are spelled, anything else is _
		"a\x7fb.pdf":          `attachment; filename="a_b.pdf"; filename*=UTF-8''a%7Fb.pdf`,
		"Đorđe_Øre_Ærø_€.pdf": `attachment; filename="Dorde_Ore_AEro__.pdf"; filename*=UTF-8''%C4%90or%C4%91e_%C3%98re_%C3%86r%C3%B8_%E2%82%AC.pdf`,
		"Šćž ő ł.pdf":         `attachment; filename="Scz o l.pdf"; filename*=UTF-8''%C5%A0%C4%87%C5%BE%20%C5%91%20%C5%82.pdf`,
	} {
		if got := attachment(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestRoutes(t *testing.T) {
	a := seeded(t, vienna12("2026-10-06"))
	mux := http.NewServeMux()
	a.Routes(mux)

	w := do(t, mux, "GET", "/api/absences", "")
	var days struct {
		Sync   SyncStatus
		Name   string
		Klasse string
		Days   []DayView
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &days) != nil || days.Name != "Test Person" || len(days.Days) != 2 || !days.Sync.Blocked || days.Sync.Configured {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(t, mux, "PUT", "/api/absences/bad/reason", `{"reason":"x"}`); w.Code != 400 || !strings.Contains(w.Body.String(), `"error":"bad_request"`) {
		t.Fatal(w.Body.String())
	}
	if w := do(t, mux, "POST", "/api/absences/letter", `{"dates":["2026-09-28"]}`); w.Code != 400 || !strings.Contains(w.Body.String(), `"error":"letter"`) {
		t.Fatal(w.Body.String())
	}
	if w := do(t, mux, "PUT", "/api/absences/2026-09-28/reason", `{"reason":"Arzttermin"}`); w.Code != 200 || w.Body.String() != `{"ok":true}` {
		t.Fatal(w.Body.String())
	}
	w = do(t, mux, "POST", "/api/absences/letter", `{"dates":["2026-09-28"]}`)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/pdf" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="Entschuldigung_Test_Person_2026-10-06.pdf"` {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}

	// groups
	if w := do(t, mux, "POST", "/api/absences/groups", `{"name":"X","subjects":["AM","AM"]}`); w.Code != 400 {
		t.Fatal(w.Body.String())
	}
	if w := do(t, mux, "POST", "/api/absences/groups", `{"name":" AMD ","subjects":["AM","D"]}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if g := a.getMeta("subject_groups"); g == nil || *g != `[{"name": "AMD", "subjects": ["AM", "D"]}]` {
		t.Fatal(g)
	}
	w = do(t, mux, "GET", "/api/absences/attendance?range=year", "")
	var att struct {
		Range       Range
		Subjects    []Stats
		Groups      []Group
		AllSubjects []string
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &att) != nil || att.Range.Key != "year" || len(att.Subjects) != 2 ||
		strings.Join(att.AllSubjects, ",") != "AM,D,POS" || att.Groups[0].Name != "AMD" {
		t.Fatal(w.Body.String())
	}
	if w := do(t, mux, "DELETE", "/api/absences/groups/AMD", ""); w.Code != 200 || a.getMeta("subject_groups") != nil {
		t.Fatal(w.Body.String())
	}

	// login without a stored one
	if w := do(t, mux, "GET", "/api/absences/login", ""); w.Body.String() != `{"configured":false,"server":"","school":"","user":"","place":""}` {
		t.Fatal(w.Body.String())
	}
	if w := do(t, mux, "POST", "/api/absences/login", `{"server":"x.webuntis.com"}`); w.Code != 400 || !strings.Contains(w.Body.String(), "untis_login") {
		t.Fatal(w.Body.String())
	}

	// signed link
	if w := do(t, mux, "GET", "/api/mcp/pdf?dates=2026-09-28&exp=1&sig=x", ""); w.Code != 403 {
		t.Fatal(w.Code)
	}
	exp := itoa64(time.Now().Unix() + 60)
	sig := a.d.Signer.Sign("pdf|2026-09-28|" + exp)
	if w := do(t, mux, "GET", "/api/mcp/pdf?dates=2026-09-28&exp="+exp+"&sig="+sig, ""); w.Code != 200 || !bytes.HasPrefix(w.Body.Bytes(), []byte("%PDF")) {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestEmptyAttendanceAndDays(t *testing.T) {
	a := newArea(t, vienna12("2026-10-06"))
	mux := http.NewServeMux()
	a.Routes(mux)
	if w := do(t, mux, "GET", "/api/absences/attendance", ""); w.Body.String() != `{"range":null,"semesters":[],"total":null,"subjects":[],"groups":[],"allSubjects":[]}` {
		t.Fatal(w.Body.String())
	}
	if w := do(t, mux, "GET", "/api/absences", ""); !strings.Contains(w.Body.String(), `"name":"","klasse":"","days":[]`) {
		t.Fatal(w.Body.String())
	}
	if got, _ := call(t, a, "absence_days", nil); got != "No data yet (never synced). The WebUntis login is set in the hub settings." {
		t.Fatal(got)
	}
}
