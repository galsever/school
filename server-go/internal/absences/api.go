// Package absences is the WebUntis area of the school hub: absences with own reasons, attendance, the
// Entschuldigung PDF, and the timetable, exams and homework tools (port of untis.py, absences.py,
// absences_api.py, letter.py and timetable.py). Storage is the same as Python's: DATA_DIR/absences.db
// and DATA_DIR/untis.json.
package absences

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

const (
	pdfLinkSeconds = 15 * 60
	// newDaysBack: new_open_days only looks this far back, so old unexplained days are not asked about again and again.
	newDaysBack = 14
)

// Absences is the area: routes, tools and the state of the sync and the timetable cache.
type Absences struct {
	d     core.Deps
	db    *sql.DB
	untis webuntis
	now   func() time.Time

	mu       sync.Mutex // snapshot cache
	cached   *Snapshot
	cachedAt string

	syncMu        sync.Mutex // sync run and the login cooldown
	running       *syncRun
	cooldownUntil time.Time

	tt ttState
}

// New opens DATA_DIR/absences.db (created like Python does on first use).
func New(d core.Deps) (*Absences, error) {
	db, err := openDB(d.Cfg.Path("absences.db"))
	if err != nil {
		return nil, err
	}
	return &Absences{d: d, db: db, untis: defaultWebuntis(), now: time.Now, tt: ttState{cache: map[string]ttHit{}, gate: make(chan struct{}, 1)}}, nil
}

// Close closes the database.
func (a *Absences) Close() error { return a.db.Close() }

func (a *Absences) today() string { return a.now().In(vienna).Format("2006-01-02") }

func (a *Absences) viennaNow() Now {
	t := a.now().In(vienna)
	return Now{t.Format("2006-01-02"), t.Hour()*60 + t.Minute()}
}

// Routes registers /api/absences/* (guarded) and the signed PDF link /api/mcp/pdf (public).
func (a *Absences) Routes(mux *http.ServeMux) {
	g := func(pattern string, f func(r *http.Request) (any, error)) {
		mux.Handle(pattern, a.d.Guard(core.JSONH(f)))
	}
	g("GET /api/absences", a.httpDays)
	g("POST /api/absences/sync", a.httpSync)
	g("PUT /api/absences/{day}/reason", a.httpReason)
	mux.Handle("POST /api/absences/letter", a.d.Guard(core.H(a.httpLetter)))
	g("GET /api/absences/attendance", a.httpAttendance)
	g("POST /api/absences/groups", a.httpSaveGroup)
	g("DELETE /api/absences/groups/{name}", a.httpDeleteGroup)
	g("GET /api/absences/login", a.httpLogin)
	g("POST /api/absences/login", a.httpSetLogin)
	mux.Handle("GET /api/mcp/pdf", core.H(a.httpPDFLink))
}

var ok = core.O{{K: "ok", V: true}}

func bad(msg string) error { return core.Errf(400, "bad_request", msg) }

// pyStrOr is Python's str(v or "").
func pyStrOr(v any) string {
	if !truthy(v) {
		return ""
	}
	return pyStr(v)
}

// ---- website ----

func (a *Absences) httpDays(r *http.Request) (any, error) {
	snap, err := a.loadSnapshot()
	if err != nil {
		return nil, err
	}
	out := core.O{{K: "sync", V: a.syncStatus()}, {K: "name", V: ""}, {K: "klasse", V: ""}, {K: "days", V: []DayView{}}}
	if snap != nil {
		days, err := a.dayViews(snap)
		if err != nil {
			return nil, err
		}
		out.Set("name", snap.Name)
		out.Set("klasse", snap.Klasse)
		out.Set("days", days)
	}
	return out, nil
}

func (a *Absences) httpSync(r *http.Request) (any, error) {
	force, err := core.QueryBool(r, "force")
	if err != nil {
		return nil, err
	}
	return a.sync(r.Context(), force)
}

func (a *Absences) httpReason(r *http.Request) (any, error) {
	day := r.PathValue("day")
	body, err := core.ReadBody(r)
	if err != nil {
		return nil, err
	}
	if !isoRe.MatchString(day) {
		return nil, bad("Bad date")
	}
	if err := a.saveReason(day, core.Clip(pyStrOr(body["reason"]), 2000)); err != nil {
		return nil, err
	}
	return ok, nil
}

// attachment is the Content-Disposition for a download called name. A pure ASCII name goes as is
// (like Python); otherwise filename carries an ASCII fallback (umlauts spelled out) and filename*
// the UTF-8 name (RFC 6266), which the web prefers.
func attachment(name string) string {
	ascii := true
	for i := 0; i < len(name); i++ {
		if c := name[i]; c >= 0x80 || c < 0x20 || c == '"' || c == '\\' {
			ascii = false
			break
		}
	}
	if ascii {
		return `attachment; filename="` + name + `"`
	}
	var fb strings.Builder
	for _, r := range name {
		switch {
		case r == '"' || r == '\\' || r < 0x20 || r == 0x7f:
			fb.WriteByte('_')
		case r < 0x80:
			fb.WriteRune(r)
		default:
			if s, ok := spelled[r]; ok {
				fb.WriteString(s)
			} else {
				fb.WriteByte('_')
			}
		}
	}
	return `attachment; filename="` + fb.String() + `"; filename*=UTF-8''` + extValue(name)
}

// extValue percent-encodes s for an RFC 5987 ext-value (only attr-chars stay).
func extValue(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

var spelled = map[rune]string{'ä': "ae", 'ö': "oe", 'ü': "ue", 'Ä': "Ae", 'Ö': "Oe", 'Ü': "Ue", 'ß': "ss",
	'é': "e", 'è': "e", 'á': "a", 'à': "a", 'í': "i", 'ó': "o", 'ú': "u", 'ç': "c", 'ñ': "n", 'š': "s", 'č': "c", 'ž': "z", 'ć': "c", 'đ': "d"}

func (a *Absences) pdf(w http.ResponseWriter, dates []string) error {
	pdf, name, err := a.buildLetter(dates)
	var le *letterError
	if errors.As(err, &le) {
		return core.Errf(400, "letter", le.msg)
	}
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", attachment(name))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(pdf)))
	_, err = w.Write(pdf)
	return err
}

func (a *Absences) httpLetter(w http.ResponseWriter, r *http.Request) error {
	body, err := core.ReadBody(r)
	if err != nil {
		return err
	}
	list, _ := body["dates"].([]any)
	return a.pdf(w, core.StrList(list))
}

func (a *Absences) httpAttendance(r *http.Request) (any, error) {
	q := r.URL.Query()
	snap, err := a.loadSnapshot()
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return core.O{{K: "range", V: nil}, {K: "semesters", V: []any{}}, {K: "total", V: nil}, {K: "subjects", V: []any{}},
			{K: "groups", V: []any{}}, {K: "allSubjects", V: []any{}}}, nil
	}
	rng := a.pickRange(snap, q.Get("range"), q.Get("from"), q.Get("to"))
	total, subjects := a.attendance(snap, rng)
	if subjects == nil {
		subjects = []*Stats{}
	}
	seen := map[string]bool{}
	all := []string{}
	for _, l := range snap.Lessons {
		if !seen[l.Subject] {
			seen[l.Subject] = true
			all = append(all, l.Subject)
		}
	}
	sort.Strings(all)
	return core.O{{K: "range", V: rng}, {K: "semesters", V: snap.Semesters}, {K: "total", V: total}, {K: "subjects", V: subjects},
		{K: "groups", V: a.loadGroups()}, {K: "allSubjects", V: all}}, nil
}

func (a *Absences) httpSaveGroup(r *http.Request) (any, error) {
	body, err := core.ReadBody(r)
	if err != nil {
		return nil, err
	}
	name := core.Clip(strings.TrimSpace(pyStrOr(body["name"])), 40)
	list, _ := body["subjects"].([]any)
	seen := map[string]bool{}
	var subjects []string
	for _, s := range core.StrList(list) {
		if !seen[s] {
			seen[s] = true
			subjects = append(subjects, s)
		}
	}
	if name == "" || len(subjects) < 2 {
		return nil, bad("A group needs a name and two subjects")
	}
	if err := a.saveGroup(name, subjects); err != nil {
		return nil, err
	}
	return ok, nil
}

func (a *Absences) httpDeleteGroup(r *http.Request) (any, error) {
	if err := a.deleteGroup(r.PathValue("name")); err != nil {
		return nil, err
	}
	return ok, nil
}

func (a *Absences) httpLogin(r *http.Request) (any, error) {
	c := a.loadLogin()
	if c == nil {
		c = &Login{}
	}
	return core.O{{K: "configured", V: c.Server != ""}, {K: "server", V: c.Server}, {K: "school", V: c.School},
		{K: "user", V: c.User}, {K: "place", V: c.Place}}, nil
}

func (a *Absences) httpSetLogin(r *http.Request) (any, error) {
	body, err := core.ReadBody(r)
	if err != nil {
		return nil, err
	}
	s := func(k string) string { return pyStrOr(body[k]) }
	err = a.setLogin(r.Context(), s("server"), s("school"), s("user"), s("password"), s("place"))
	var li *loginInput
	if errors.As(err, &li) {
		return nil, core.Errf(400, "untis_login", li.msg)
	}
	if err != nil {
		return nil, err
	}
	return ok, nil
}

// ---- signed PDF link (so a model can fetch the letter with curl) ----

func (a *Absences) httpPDFLink(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	exp, err := core.QueryInt(r, "exp", 0)
	if err != nil {
		return err
	}
	dates := q.Get("dates")
	if !a.d.Signer.Check("pdf|"+dates+"|"+strconv.FormatInt(exp, 10), exp, q.Get("sig")) {
		return core.Errf(403, "forbidden", "Link invalid or expired")
	}
	return a.pdf(w, strings.Split(dates, ","))
}

// ---- MCP tools (JSON text, the shapes of the former excuses MCP) ----

func text(v any) []core.Content { return core.TextResult(core.PyJSON(v)) }

// fresh syncs when the data is older than 30 min (never forces, never retries a rejected login).
func (a *Absences) fresh(ctx context.Context) (*Snapshot, error) {
	if _, err := a.sync(ctx, false); err != nil {
		return nil, err
	}
	snap, err := a.loadSnapshot()
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, &core.Fail{Msg: "No data yet (never synced). The WebUntis login is set in the hub settings."}
	}
	return snap, nil
}

func (a *Absences) syncInfo() core.O {
	s := a.syncStatus()
	return core.O{{K: "last_sync", V: s.LastSync}, {K: "error", V: s.LastError}, {K: "login_blocked", V: s.Blocked}}
}

type dayOut struct {
	o        core.O
	date     string
	excused  bool
	reason   string
	exported bool
	asked    bool
}

func dayOutOf(d DayView, snap *Snapshot) dayOut {
	abs := make([]any, 0, len(d.Absences))
	for _, x := range d.Absences {
		subjects := []string{}
		seen := map[string]bool{}
		for _, l := range snap.Lessons {
			if l.Date == x.Date && !l.Cancelled && min(l.End, x.End) > max(l.Start, x.Start) && !seen[l.Subject] {
				seen[l.Subject] = true
				subjects = append(subjects, l.Subject)
			}
		}
		webuntis := any("offen")
		if x.Excused {
			webuntis = "entschuldigt"
		} else if truthy(x.Status) {
			webuntis = x.Status
		}
		o := core.O{
			{K: "time", V: formatTime(x.Start) + "-" + formatTime(x.End)},
			{K: "lessons", V: formatUnits(x.Units)},
			{K: "subjects", V: subjects},
			{K: "late", V: x.Late},
			{K: "webuntis", V: webuntis},
		}
		if x.LateMinutes != 0 {
			o = append(o, core.KV{K: "late_minutes", V: x.LateMinutes})
		}
		if x.UntisReason != "" {
			o = append(o, core.KV{K: "webuntis_reason", V: x.UntisReason})
		}
		abs = append(abs, o)
	}
	reason := strings.TrimSpace(d.Reason)
	var r any
	if reason != "" {
		r = reason
	}
	return dayOut{
		o: core.O{
			{K: "date", V: d.Date},
			{K: "weekday", V: weekdays[weekday(d.Date)]},
			{K: "absences", V: abs},
			{K: "excused", V: d.Status == "excused"},
			{K: "only_late", V: d.OnlyLate},
			{K: "reason", V: r},
			{K: "exported_at", V: d.ExportedAt},
			{K: "asked_at", V: d.AskedAt},
		},
		date: d.Date, excused: d.Status == "excused", reason: reason,
		exported: d.ExportedAt != nil && *d.ExportedAt != "", asked: d.AskedAt != nil && *d.AskedAt != "",
	}
}

func (d dayOut) open() bool { return !d.excused && d.reason == "" && !d.exported }

func checkISO(values ...string) error {
	for _, v := range values {
		if v != "" && !isoRe.MatchString(v) {
			return &core.BadArgs{Msg: "dates are YYYY-MM-DD"}
		}
	}
	return nil
}

// missing is Python's TypeError for missing positional arguments.
func missing(fn string, args core.Args, names ...string) error {
	var miss []string
	for _, n := range names {
		if !args.Has(n) {
			miss = append(miss, "'"+n+"'")
		}
	}
	switch len(miss) {
	case 0:
		return nil
	case 1:
		return &core.BadArgs{Msg: fmt.Sprintf("%s() missing 1 required positional argument: %s", fn, miss[0])}
	}
	list := strings.Join(miss[:len(miss)-1], ", ") + " and " + miss[len(miss)-1]
	return &core.BadArgs{Msg: fmt.Sprintf("%s() missing %d required positional arguments: %s", fn, len(miss), list)}
}

func (a *Absences) toolAbsenceDays(ctx context.Context, args core.Args) ([]core.Content, error) {
	from, to := args.Str("from"), args.Str("to")
	if err := checkISO(from, to); err != nil {
		return nil, err
	}
	snap, err := a.fresh(ctx)
	if err != nil {
		return nil, err
	}
	views, err := a.dayViews(snap)
	if err != nil {
		return nil, err
	}
	days := []any{}
	for _, v := range views {
		d := dayOutOf(v, snap)
		if (from == "" || d.date >= from) && (to == "" || d.date <= to) && (!args.Bool("open_only") || d.open()) {
			days = append(days, d.o)
		}
	}
	return text(core.O{{K: "sync", V: a.syncInfo()}, {K: "days", V: days}}), nil
}

func (a *Absences) toolNewOpenDays(ctx context.Context, _ core.Args) ([]core.Content, error) {
	snap, err := a.fresh(ctx)
	if err != nil {
		return nil, err
	}
	views, err := a.dayViews(snap)
	if err != nil {
		return nil, err
	}
	since := addDays(a.today(), -newDaysBack)
	days, dates := []any{}, []string{}
	for _, v := range views {
		d := dayOutOf(v, snap)
		if d.date >= since && d.open() && !d.asked {
			days = append(days, d.o)
			dates = append(dates, d.date)
		}
	}
	if len(dates) > 0 {
		if err := a.markAsked(dates); err != nil {
			return nil, err
		}
	}
	return text(core.O{{K: "sync", V: a.syncInfo()}, {K: "days", V: days}}), nil
}

func (a *Absences) toolSetReason(ctx context.Context, args core.Args) ([]core.Content, error) {
	if err := missing("set_reason_tool", args, "date", "reason"); err != nil {
		return nil, err
	}
	// strict: a null reason must not wipe the saved one, a number is no reason
	date, err := args.MustStr("date")
	if err != nil {
		return nil, err
	}
	reasonArg, err := args.MustStr("reason")
	if err != nil {
		return nil, err
	}
	if err := checkISO(date); err != nil {
		return nil, err
	}
	snap, err := a.loadSnapshot()
	if err != nil {
		return nil, err
	}
	found := false
	if snap != nil {
		for _, x := range snap.Absences {
			found = found || x.Date == date
		}
	}
	if !found {
		return nil, &core.Fail{Msg: "There is no absence on " + date + "."}
	}
	reason := core.Clip(strings.TrimSpace(reasonArg), 2000)
	if err := a.saveReason(date, reason); err != nil {
		return nil, err
	}
	var r any
	if reason != "" {
		r = reason
	}
	return text(core.O{{K: "date", V: date}, {K: "reason", V: r}}), nil
}

// round1 is Python's round(x, 1).
func round1(x float64) core.PyFloat {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 1, 64), 64)
	if math.IsInf(x, 0) || math.IsNaN(x) {
		f = x
	}
	return core.PyFloat(f)
}

func statRow(s *Stats) core.O {
	var pct any
	if s.Percent != nil {
		pct = round1(*s.Percent)
	}
	return core.O{
		{K: "subject", V: s.Subject},
		{K: "name", V: s.SubjectLong},
		{K: "held", V: s.Held},
		{K: "present", V: s.Present},
		{K: "excused", V: s.Excused},
		{K: "unexcused", V: s.Unexcused},
		{K: "present_percent", V: pct},
	}
}

func (a *Absences) toolAttendance(ctx context.Context, args core.Args) ([]core.Content, error) {
	from, to := args.Str("from"), args.Str("to")
	if err := checkISO(from, to); err != nil {
		return nil, err
	}
	snap, err := a.fresh(ctx)
	if err != nil {
		return nil, err
	}
	rng := a.pickRange(snap, args.Str("range"), from, to)
	total, subjects := a.attendance(snap, rng)
	rows := make([]any, 0, len(subjects))
	for _, s := range subjects {
		rows = append(rows, statRow(s))
	}
	return text(core.O{
		{K: "sync", V: a.syncInfo()},
		{K: "range", V: core.O{{K: "from", V: rng.Start}, {K: "to", V: rng.End}, {K: "label", V: rng.Label}}},
		{K: "total", V: statRow(total)},
		{K: "subjects", V: rows},
	}), nil
}

func (a *Absences) toolExcusePDF(ctx context.Context, args core.Args) ([]core.Content, error) {
	if err := missing("excuse_pdf", args, "dates"); err != nil {
		return nil, err
	}
	list, isList := args["dates"].([]any)
	if !isList || len(list) < 1 || len(list) > 60 {
		return nil, &core.BadArgs{Msg: "dates: 1 to 60 days"}
	}
	dates := make([]string, len(list))
	for i, x := range list {
		d, ok := x.(string)
		if !ok { // Python: str(None) etc. never is YYYY-MM-DD
			return nil, &core.BadArgs{Msg: "dates are YYYY-MM-DD"}
		}
		dates[i] = d
	}
	if err := checkISO(dates...); err != nil {
		return nil, err
	}
	c, err := a.checkLetter(dates)
	var le *letterError
	if errors.As(err, &le) {
		return nil, &core.Fail{Msg: le.msg}
	}
	if err != nil {
		return nil, err
	}
	ds := make([]string, len(c.Days))
	out := make([]any, len(c.Days))
	for i, d := range c.Days {
		ds[i] = d.Date
		out[i] = core.O{{K: "date", V: d.Date}, {K: "reason", V: strings.TrimSpace(d.Reason)}}
	}
	days := strings.Join(ds, ",")
	exp := strconv.FormatInt(a.now().Unix()+pdfLinkSeconds, 10)
	sig := a.d.Signer.Sign("pdf|" + days + "|" + exp)
	return text(core.O{
		{K: "url", V: core.Origin(ctx) + "/api/mcp/pdf?dates=" + days + "&exp=" + exp + "&sig=" + sig},
		{K: "days", V: out},
	}), nil
}

func (a *Absences) toolRefresh(ctx context.Context, _ core.Args) ([]core.Content, error) {
	if _, err := a.sync(ctx, true); err != nil {
		return nil, err
	}
	return text(a.syncInfo()), nil
}

// dateProp is Python's _DATE.
var dateProp = core.O{{K: "type", V: "string"}, {K: "pattern", V: `^\d{4}-\d{2}-\d{2}$`}}

func props(o core.O) string { return core.PyJSON(o) }

// Tools are the absences tools then the timetable tools, in the Python TOOLS order.
func (a *Absences) Tools() []core.Tool {
	return append([]core.Tool{
		{
			Name: "absence_days",
			Description: "School absence days from WebUntis (newest first) with times, lesson numbers, missed subjects, lateness, WebUntis status, " +
				"the owner's own reason, exported_at (already in a PDF). Default range: the current school year. open_only: only days " +
				"without a reason that are neither excused nor exported.",
			Properties: props(core.O{{K: "from", V: dateProp}, {K: "to", V: dateProp}, {K: "open_only", V: core.O{{K: "type", V: "boolean"}}}}),
			Kind:       core.Read,
			Handler:    a.toolAbsenceDays,
		},
		{
			Name: "new_open_days",
			Description: fmt.Sprintf("Absence days of the last %d days that still need a reason and were not returned by this tool before; it marks "+
				"them as asked. For the morning check: ask the owner for a reason for each (suggest one from their calendar if an event "+
				"explains it), then save the answer with set_reason.", newDaysBack),
			Properties: props(core.O{}),
			Kind:       core.Write,
			Handler:    a.toolNewOpenDays,
		},
		{
			Name: "set_reason",
			Description: "Save the owner's own reason for one absence day (what goes into the Entschuldigung PDF), e.g. \"Arzttermin\" or " +
				"\"Krank (Fieber)\". An empty reason clears it. Only on the owner's word.",
			Properties: props(core.O{{K: "date", V: dateProp}, {K: "reason", V: core.O{{K: "type", V: "string"}, {K: "maxLength", V: 2000}}}}),
			Required:   []string{"date", "reason"},
			Kind:       core.Write,
			Handler:    a.toolSetReason,
		},
		{
			Name: "attendance",
			Description: "Attendance per subject in lessons (held, present, excused, unexcused, present percent; below 50 % is critical, 50 to 70 % " +
				"a warning) plus the total. range: semester (current, default), s1, s2, year; or from+to. Lateness never counts as absent.",
			Properties: props(core.O{
				{K: "range", V: core.O{{K: "type", V: "string"}, {K: "enum", V: []string{"semester", "s1", "s2", "year"}}}},
				{K: "from", V: dateProp}, {K: "to", V: dateProp},
			}),
			Kind:    core.Read,
			Handler: a.toolAttendance,
		},
		{
			Name: "excuse_pdf",
			Description: fmt.Sprintf("Make the Entschuldigung PDF for some absence days (each needs a reason). Returns a download link valid "+
				"%d min; download it with curl -o <file>. Downloading marks the days as exported.", pdfLinkSeconds/60),
			Properties: props(core.O{{K: "dates", V: core.O{{K: "type", V: "array"}, {K: "items", V: dateProp}, {K: "minItems", V: 1}, {K: "maxItems", V: 60}}}}),
			Required:   []string{"dates"},
			Kind:       core.Read,
			Handler:    a.toolExcusePDF,
		},
		{
			Name: "refresh",
			Description: "Pull WebUntis absences now (at most once a minute). Normally not needed: the other absence tools refresh data older than " +
				"30 min themselves.",
			Properties: props(core.O{}),
			Kind:       core.Read,
			Handler:    a.toolRefresh,
		},
	}, a.timetableTools()...)
}
