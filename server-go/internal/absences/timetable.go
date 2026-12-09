package absences

// WebUntis timetable, exams and homework as MCP tools (port of timetable.py, the former Go untis-mcp).
// Uses the hub's WebUntis login. A rejected login is never retried: it sets the absences' auth_blocked,
// which also stops the absence sync until the login is changed in Settings. Answers are cached a few
// minutes so a burst of tool calls does not log in again and again; one login + logout per fetch.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

const cacheSeconds = 5 * 60

var examTypes = map[string]string{"TE": "Test", "SA": "Schularbeit", "PR": "Prüfung", "MP": "Mündliche Prüfung", "SÜ": "Stundenwiederholung"}

const blockedMsg = "login_blocked: WebUntis rejected the stored login; the owner must change it in the school hub Settings"

type ttHit struct {
	at  time.Time
	val any
}

type ttState struct {
	gate    chan struct{} // one WebUntis login at a time (timetable tools and the absence sync), see untisLogin
	cacheMu sync.Mutex
	cache   map[string]ttHit
}

func (a *Absences) ttCached(key string) (any, bool) {
	a.tt.cacheMu.Lock()
	defer a.tt.cacheMu.Unlock()
	h, ok := a.tt.cache[key]
	if ok && a.now().Sub(h.at) < cacheSeconds*time.Second {
		return h.val, true
	}
	return nil, false
}

var (
	errNoLogin = errors.New("no WebUntis login")
	errBlocked = errors.New("WebUntis rejected the stored login")
)

// untisLogin logs in with the stored login. Only the login and the auth_blocked check are serialised (the
// timetable tools and the absence sync share the login, so a wrong stored password is tried once); the work
// with the session runs without the gate. Waiting for the gate ends with ctx.
func (a *Absences) untisLogin(ctx context.Context) (*session, error) {
	select {
	case a.tt.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-a.tt.gate }()
	login := a.loadLogin()
	if login == nil {
		return nil, errNoLogin
	}
	if b := a.getMeta("auth_blocked"); b != nil && *b == loginHash(login) {
		return nil, errBlocked
	}
	s, err := a.untis.login(ctx, login.Server, login.School, login.User, login.Password)
	var ue *UntisError
	if errors.As(err, &ue) && ue.BadCredentials() {
		_ = a.setMeta("auth_blocked", ptr(loginHash(login)))
		_ = a.setMeta("last_error", ptr("WebUntis rejects the stored login"))
		return nil, errBlocked
	}
	return s, err
}

// fetch runs job with one login + logout, cached per key.
func (a *Absences) fetch(ctx context.Context, key string, job func(*session) (any, error)) (any, error) {
	if v, ok := a.ttCached(key); ok {
		return v, nil
	}
	s, err := a.untisLogin(ctx)
	var ue *UntisError
	switch {
	case errors.Is(err, errNoLogin):
		return nil, &core.Fail{Msg: "WebUntis login not set up: the owner enters it in the school hub Settings"}
	case errors.Is(err, errBlocked):
		return nil, &core.Fail{Msg: blockedMsg}
	case errors.As(err, &ue):
		return nil, &core.Fail{Msg: "WebUntis: " + ue.Error()}
	case err != nil:
		return nil, err
	}
	out, err := job(s)
	s.logout(context.WithoutCancel(ctx))
	if errors.As(err, &ue) {
		return nil, &core.Fail{Msg: "WebUntis: " + ue.Error()}
	}
	if err != nil {
		return nil, err
	}
	a.tt.cacheMu.Lock()
	a.tt.cache[key] = ttHit{a.now(), out}
	a.tt.cacheMu.Unlock()
	return out, nil
}

func (a *Absences) ttRange(from, to string, length int) (time.Time, time.Time, error) {
	bad := &core.BadArgs{Msg: "dates are YYYY-MM-DD"}
	if from == "" {
		from = a.today()
	}
	f, err := parseISO(from)
	if err != nil {
		return f, f, bad
	}
	t := f.AddDate(0, 0, length)
	if to != "" {
		if t, err = parseISO(to); err != nil {
			return f, t, bad
		}
	}
	if t.Before(f) {
		return f, t, &core.BadArgs{Msg: "to is before from"}
	}
	return f, t, nil
}

func isoDate(t time.Time) string { return t.Format("2006-01-02") }

func day(n int64) string {
	iso := fromUntisDate(n)
	t, err := parseISO(iso)
	if err != nil {
		return iso
	}
	return iso + " " + t.Weekday().String()[:3]
}

func clock(n int64) string { return fmt.Sprintf("%02d:%02d", n/100, n%100) }

func m(v any) map[string]any { x, _ := v.(map[string]any); return x }

func list(v any) []any { x, _ := v.([]any); return x }

// orStr is Python's (v or "").
func orStr(v any) any {
	if !truthy(v) {
		return ""
	}
	return v
}

func lessonOut(p map[string]any) core.O {
	names := func(es []any) []any {
		out := []any{}
		for _, e := range es {
			n := m(e)["name"]
			if truthy(n) && n != "---" {
				out = append(out, n)
			}
		}
		return out
	}
	orgs := func(es []any) []any {
		out := []any{}
		for _, e := range es {
			if o := m(e)["orgname"]; truthy(o) {
				out = append(out, o)
			}
		}
		return out
	}
	te, ro := list(p["te"]), list(p["ro"])
	activity := p["activityType"]
	if activity == nil || activity == "" || activity == "Unterricht" {
		activity = ""
	}
	o := core.O{
		{K: "day", V: day(numInt(p["date"]))},
		{K: "time", V: clock(numInt(p["startTime"])) + "-" + clock(numInt(p["endTime"]))},
		{K: "subject", V: ""},
		{K: "subject_name", V: ""},
		{K: "teachers", V: names(te)},
		{K: "rooms", V: names(ro)},
		{K: "status", V: ""},
		{K: "was_teachers", V: orgs(te)},
		{K: "was_rooms", V: orgs(ro)},
		{K: "substitution", V: orStr(p["substText"])},
		{K: "topic", V: orStr(p["lstext"])},
		{K: "info", V: orStr(p["info"])},
		{K: "activity", V: activity},
	}
	if su := list(p["su"]); len(su) > 0 {
		first := m(su[0])
		get := func(k string) any {
			if v, ok := first[k]; ok {
				return v
			}
			return ""
		}
		o.Set("subject", get("name"))
		o.Set("subject_name", get("longname"))
	}
	wasT, _ := o.Get("was_teachers")
	wasR, _ := o.Get("was_rooms")
	teachers, _ := o.Get("teachers")
	switch {
	case p["code"] == "cancelled":
		o.Set("status", "cancelled")
	case p["code"] == "irregular" || len(wasT.([]any)) > 0 || len(wasR.([]any)) > 0:
		o.Set("status", "changed")
	}
	// a teacher replaced by "---": the teacher is away and nobody substitutes
	if status, _ := o.Get("status"); len(teachers.([]any)) == 0 && len(wasT.([]any)) > 0 && status == "changed" {
		o.Set("status", "changed (no teacher)")
	}
	return core.Lean(o)
}

func (a *Absences) toolTimetable(ctx context.Context, args core.Args) ([]core.Content, error) {
	f, t, err := a.ttRange(args.Str("from"), args.Str("to"), 0)
	if err != nil {
		return nil, err
	}
	if t.Sub(f) > 31*24*time.Hour {
		return nil, &core.BadArgs{Msg: "at most 31 days at once"}
	}
	key := "tt|" + isoDate(f) + "|" + isoDate(t)
	v, err := a.fetch(ctx, key, func(s *session) (any, error) {
		pt := s.personType
		if pt == 0 {
			pt = 5
		}
		return s.rpc(ctx, "getTimetable", core.O{{K: "options", V: core.O{
			{K: "element", V: core.O{{K: "id", V: s.personID}, {K: "type", V: pt}}},
			{K: "startDate", V: toUntisDate(isoDate(f))},
			{K: "endDate", V: toUntisDate(isoDate(t))},
			{K: "showInfo", V: true},
			{K: "showSubstText", V: true},
			{K: "showLsText", V: true},
			{K: "klasseFields", V: []string{"name"}},
			{K: "roomFields", V: []string{"name", "longname"}},
			{K: "subjectFields", V: []string{"name", "longname"}},
			{K: "teacherFields", V: []string{"name"}},
		}}})
	})
	if err != nil {
		return nil, err
	}
	periods := append([]any(nil), list(v)...)
	sort.SliceStable(periods, func(i, j int) bool {
		a, b := m(periods[i]), m(periods[j])
		if x, y := numInt(a["date"]), numInt(b["date"]); x != y {
			return x < y
		}
		return numInt(a["startTime"]) < numInt(b["startTime"])
	})
	out := make([]any, 0, len(periods))
	for _, p := range periods {
		out = append(out, lessonOut(m(p)))
	}
	return text(out), nil
}

func examOut(e map[string]any, today time.Time) core.O {
	ed, _ := parseISO(fromUntisDate(numInt(e["examDate"])))
	days := int(ed.Sub(today).Hours() / 24)
	var when string
	switch {
	case days == 0:
		when = "today"
	case days == 1:
		when = "tomorrow"
	case days < 0:
		when = fmt.Sprintf("%d days ago", -days)
	default:
		when = fmt.Sprintf("in %d days", days)
	}
	et := pyStrOr(e["examType"])
	typ, ok := examTypes[et]
	if !ok {
		typ = et
	}
	var name any = ""
	if e["name"] != e["subject"] {
		name = e["name"]
	}
	teachers, rooms := e["teachers"], e["rooms"]
	if !truthy(teachers) {
		teachers = []any{}
	}
	if !truthy(rooms) {
		rooms = []any{}
	}
	return core.Lean(core.O{
		{K: "day", V: day(numInt(e["examDate"]))},
		{K: "time", V: clock(numInt(e["startTime"])) + "-" + clock(numInt(e["endTime"]))},
		{K: "type", V: typ},
		{K: "subject", V: orStr(e["subject"])},
		{K: "name", V: name},
		{K: "text", V: orStr(e["text"])},
		{K: "teachers", V: teachers},
		{K: "rooms", V: rooms},
		{K: "grade", V: orStr(e["grade"])},
		{K: "in", V: when},
	})
}

func (a *Absences) toolExams(ctx context.Context, args core.Args) ([]core.Content, error) {
	f, t, err := a.ttRange(args.Str("from"), args.Str("to"), 120)
	if err != nil {
		return nil, err
	}
	v, err := a.fetch(ctx, "ex|"+isoDate(f)+"|"+isoDate(t), func(s *session) (any, error) {
		path := fmt.Sprintf("/api/exams?studentId=%s&klasseId=%s&startDate=%d&endDate=%d&withGrades=true",
			pyStr(s.personID), pyStr(s.klasseID), toUntisDate(isoDate(f)), toUntisDate(isoDate(t)))
		r, err := s.rest(ctx, path, nil)
		if err != nil {
			return nil, err
		}
		if x := dig(r, "data", "exams"); truthy(x) {
			return x, nil
		}
		return []any{}, nil
	})
	if err != nil {
		return nil, err
	}
	items := append([]any(nil), list(v)...)
	sort.SliceStable(items, func(i, j int) bool {
		a, b := m(items[i]), m(items[j])
		if x, y := numInt(a["examDate"]), numInt(b["examDate"]); x != y {
			return x < y
		}
		return numInt(a["startTime"]) < numInt(b["startTime"])
	})
	today, _ := parseISO(a.today())
	out := make([]any, 0, len(items))
	for _, e := range items {
		out = append(out, examOut(m(e), today))
	}
	return text(out), nil
}

// idKey makes JSON ids usable as map keys (Python dict keys).
func idKey(v any) string {
	if v == nil {
		return "\x00none"
	}
	return pyStr(v)
}

func getOr(mm map[string]any, k string, def any) any {
	if v, ok := mm[k]; ok {
		return v
	}
	return def
}

func homeworkOut(data map[string]any, all bool) []any {
	subjects := map[string]any{}
	for _, l := range list(data["lessons"]) {
		subjects[idKey(m(l)["id"])] = getOr(m(l), "subject", "")
	}
	teacherNames := map[string]any{}
	for _, t := range list(data["teachers"]) {
		teacherNames[idKey(m(t)["id"])] = getOr(m(t), "name", "")
	}
	teachers := map[string]any{}
	for _, r := range list(data["records"]) {
		n, ok := teacherNames[idKey(m(r)["teacherId"])]
		if !ok {
			n = ""
		}
		teachers[idKey(m(r)["homeworkId"])] = n
	}
	hws := append([]any(nil), list(data["homeworks"])...)
	sort.SliceStable(hws, func(i, j int) bool { return numInt(m(hws[i])["dueDate"]) < numInt(m(hws[j])["dueDate"]) })
	out := []any{}
	for _, x := range hws {
		h := m(x)
		if truthy(h["completed"]) && !all {
			continue
		}
		subject, ok := subjects[idKey(h["lessonId"])]
		if !ok {
			subject = ""
		}
		teacher, ok := teachers[idKey(h["id"])]
		if !ok {
			teacher = ""
		}
		out = append(out, core.Lean(core.O{
			{K: "due", V: day(numInt(h["dueDate"]))},
			{K: "subject", V: subject},
			{K: "text", V: orStr(h["text"])},
			{K: "remark", V: orStr(h["remark"])},
			{K: "assigned", V: day(numInt(h["date"]))},
			{K: "teacher", V: teacher},
			{K: "completed", V: truthy(h["completed"])},
		}))
	}
	return out
}

func (a *Absences) toolHomework(ctx context.Context, args core.Args) ([]core.Content, error) {
	f, t, err := a.ttRange(args.Str("from"), args.Str("to"), 120)
	if err != nil {
		return nil, err
	}
	v, err := a.fetch(ctx, "hw|"+isoDate(f)+"|"+isoDate(t), func(s *session) (any, error) {
		path := fmt.Sprintf("/api/homeworks/lessons?startDate=%d&endDate=%d", toUntisDate(isoDate(f)), toUntisDate(isoDate(t)))
		r, err := s.rest(ctx, path, nil)
		if err != nil {
			return nil, err
		}
		if d := m(r["data"]); d != nil {
			return d, nil
		}
		return map[string]any{}, nil
	})
	if err != nil {
		return nil, err
	}
	return text(homeworkOut(m(v), args.Bool("all"))), nil
}

func (a *Absences) timetableTools() []core.Tool {
	return []core.Tool{
		{
			Name: "timetable",
			Description: "WebUntis: your lessons between two dates (max 31 days): time, subject, teacher, room, topic, and changes: status cancelled " +
				"or changed (substitution, room or teacher change) with the original teacher/room and the substitution text. Default: today.",
			Properties: props(core.O{{K: "from", V: dateProp}, {K: "to", V: dateProp}}),
			Kind:       core.Read,
			Handler:    a.toolTimetable,
		},
		{
			Name: "exams",
			Description: "WebUntis: your exams (Test, Schularbeit, Prüfung, ...) with date, time, subject, teacher, room, topic text and grade if " +
				"entered. Default: from today 120 days ahead.",
			Properties: props(core.O{{K: "from", V: dateProp}, {K: "to", V: dateProp}}),
			Kind:       core.Read,
			Handler:    a.toolExams,
		},
		{
			Name: "homework",
			Description: "WebUntis: homework from the class register: subject, text, assigned and due date, teacher, completed. Default: not " +
				"completed, due from today up to 120 days ahead. all: also completed.",
			Properties: props(core.O{{K: "from", V: dateProp}, {K: "to", V: dateProp}, {K: "all", V: core.O{{K: "type", V: "boolean"}}}}),
			Kind:       core.Read,
			Handler:    a.toolHomework,
		},
	}
}
