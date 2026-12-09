package absences

// Storage (DATA_DIR/absences.db, DATA_DIR/untis.json), the WebUntis login and the sync (port of absences.py).

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/core"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS snapshot (id INTEGER PRIMARY KEY CHECK (id = 1), raw TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS day_notes (
  date TEXT PRIMARY KEY,
  reason TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL,
  exported_at TEXT,
  asked_at TEXT
);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// pyDumps is Python's json.dumps(v) (ensure_ascii, ", " and ": "), for values Python reads back.
func pyDumps(v any) string {
	s := core.PyJSON(v)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case r > 0xFFFF:
			r -= 0x10000
			b.WriteString(`\u` + hex4(0xD800+(r>>10)) + `\u` + hex4(0xDC00+(r&0x3FF)))
		default:
			b.WriteString(`\u` + hex4(r))
		}
	}
	return b.String()
}

func hex4(r rune) string {
	const h = "0123456789abcdef"
	return string([]byte{h[r>>12&15], h[r>>8&15], h[r>>4&15], h[r&15]})
}

// loadSnapshot is the model of the last pull (cached until the pull changes); nil when never synced.
func (a *Absences) loadSnapshot() (*Snapshot, error) {
	var raw, updated string
	err := a.db.QueryRow("SELECT raw, updated_at FROM snapshot WHERE id = 1").Scan(&raw, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cached == nil || a.cachedAt != updated {
		r, err := parseRaw([]byte(raw))
		if err != nil {
			return nil, err
		}
		a.cached, a.cachedAt = buildSnapshot(r), updated
	}
	return a.cached, nil
}

func (a *Absences) saveSnapshot(raw any) error {
	_, err := a.db.Exec("INSERT INTO snapshot (id, raw, updated_at) VALUES (1, ?, ?) "+
		"ON CONFLICT(id) DO UPDATE SET raw = excluded.raw, updated_at = excluded.updated_at", pyDumps(raw), utcISO(a.now()))
	return err
}

type note struct {
	Reason     string
	ExportedAt *string
	AskedAt    *string
}

func (a *Absences) loadNotes() (map[string]note, error) {
	rows, err := a.db.Query("SELECT date, reason, exported_at, asked_at FROM day_notes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]note{}
	for rows.Next() {
		var d string
		var n note
		var ex, as sql.NullString
		if err := rows.Scan(&d, &n.Reason, &ex, &as); err != nil {
			return nil, err
		}
		if ex.Valid {
			n.ExportedAt = &ex.String
		}
		if as.Valid {
			n.AskedAt = &as.String
		}
		out[d] = n
	}
	return out, rows.Err()
}

func (a *Absences) saveReason(day, reason string) error {
	_, err := a.db.Exec("INSERT INTO day_notes (date, reason, updated_at) VALUES (?, ?, ?) "+
		"ON CONFLICT(date) DO UPDATE SET reason = excluded.reason, updated_at = excluded.updated_at", day, reason, utcISO(a.now()))
	return err
}

func (a *Absences) mark(column string, days []string) error {
	now := utcISO(a.now())
	for _, d := range days {
		if _, err := a.db.Exec("INSERT INTO day_notes (date, reason, updated_at, "+column+") VALUES (?, '', ?, ?) "+
			"ON CONFLICT(date) DO UPDATE SET "+column+" = excluded."+column, d, now, now); err != nil {
			return err
		}
	}
	return nil
}

func (a *Absences) markExported(days []string) error { return a.mark("exported_at", days) }

// markAsked: asked_at is when the assistant (MCP new_open_days) last asked for this day's reason.
func (a *Absences) markAsked(days []string) error { return a.mark("asked_at", days) }

func (a *Absences) getMeta(key string) *string {
	var v string
	if err := a.db.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&v); err != nil {
		return nil
	}
	return &v
}

func (a *Absences) setMeta(key string, value *string) error {
	var err error
	if value == nil {
		_, err = a.db.Exec("DELETE FROM meta WHERE key = ?", key)
	} else {
		_, err = a.db.Exec("INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, *value)
	}
	return err
}

func ptr(s string) *string { return &s }

func (a *Absences) loadGroups() []Group {
	v := a.getMeta("subject_groups")
	if v == nil {
		return []Group{}
	}
	var g []Group
	if err := json.Unmarshal([]byte(*v), &g); err != nil || g == nil {
		return []Group{}
	}
	return g
}

func groupsJSON(groups []Group) string {
	list := make([]any, len(groups))
	for i, g := range groups {
		list[i] = core.O{{K: "name", V: g.Name}, {K: "subjects", V: g.Subjects}}
	}
	return pyDumps(list)
}

// saveGroup creates or replaces a subject group; its subjects leave any other group.
func (a *Absences) saveGroup(name string, subjects []string) error {
	in := map[string]bool{}
	for _, s := range subjects {
		in[s] = true
	}
	groups := []Group{}
	for _, g := range a.loadGroups() {
		if g.Name == name {
			continue
		}
		rest := []string{}
		for _, s := range g.Subjects {
			if !in[s] {
				rest = append(rest, s)
			}
		}
		if len(rest) >= 2 {
			groups = append(groups, Group{g.Name, rest})
		}
	}
	groups = append(groups, Group{name, subjects})
	return a.setMeta("subject_groups", ptr(groupsJSON(groups)))
}

func (a *Absences) deleteGroup(name string) error {
	groups := []Group{}
	for _, g := range a.loadGroups() {
		if g.Name != name {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		return a.setMeta("subject_groups", nil)
	}
	return a.setMeta("subject_groups", ptr(groupsJSON(groups)))
}

// ---- WebUntis login (DATA_DIR/untis.json, 0600, next to the Microsoft token) ----

type Login struct{ Server, School, User, Password, Place string }

// loadLogin is {server, school, user, password, place}; place is the town printed on the letter.
func (a *Absences) loadLogin() *Login {
	b, err := os.ReadFile(a.d.Cfg.Path("untis.json"))
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	str := func(k string) string { s, _ := m[k].(string); return s }
	c := &Login{str("server"), str("school"), str("user"), str("password"), str("place")}
	if c.Server == "" || c.School == "" || c.User == "" || c.Password == "" {
		return nil
	}
	return c
}

// saveLogin replaces untis.json atomically (0600 temp + rename): a crash never leaves an empty file.
func (a *Absences) saveLogin(c *Login) error {
	return core.WritePrivate(a.d.Cfg.Path("untis.json"), []byte(pyDumps(core.O{{K: "server", V: c.Server}, {K: "school", V: c.School},
		{K: "user", V: c.User}, {K: "password", V: c.Password}, {K: "place", V: c.Place}})))
}

// loginHash changes whenever the stored login changes, which lifts a login block.
func loginHash(c *Login) string {
	h := sha256.Sum256([]byte(strings.Join([]string{c.Server, c.School, c.User, c.Password}, "\x00")))
	return hex.EncodeToString(h[:])[:16]
}

var schemeRe = regexp.MustCompile(`(?i)^https?://`)

// parseServer accepts a host or a pasted WebUntis URL; returns the host and the ?school= value if the URL had one.
func parseServer(text string) (string, string) {
	raw := strings.TrimSpace(text)
	if !schemeRe.MatchString(raw) {
		raw = "https://" + raw
	}
	// urlsplit: scheme://netloc/path?query#fragment
	rest := raw[strings.Index(raw, "://")+3:]
	rest, fragment, _ := strings.Cut(rest, "#")
	rest, query, _ := strings.Cut(rest, "?")
	netloc := rest
	if i := strings.Index(rest, "/"); i >= 0 {
		netloc = rest[:i]
	}
	host := strings.ToLower(netloc)
	school := qsFirst(query, "school")
	if !qsHas(query, "school") && strings.Contains(fragment, "?") {
		_, fq, _ := strings.Cut(fragment, "?")
		school = qsFirst(fq, "school")
	}
	return host, school
}

// qsFirst is parse_qs(q).get(k)[0]: blank values are dropped like parse_qs does.
func qsFirst(q, k string) string {
	v, _ := url.ParseQuery(q)
	for _, x := range v[k] {
		if x != "" {
			return x
		}
	}
	return ""
}

func qsHas(q, k string) bool { return qsFirst(q, k) != "" }

// loginInput is a ValueError of set_login: its text reaches the owner.
type loginInput struct{ msg string }

func (e *loginInput) Error() string { return e.msg }

// setLogin stores the login after one check at WebUntis (only when it changed).
func (a *Absences) setLogin(ctx context.Context, server, school, user, password, place string) error {
	old := a.loadLogin()
	host, urlSchool := parseServer(server)
	n := &Login{Server: host, School: strings.TrimSpace(school), User: strings.TrimSpace(user), Password: password, Place: strings.TrimSpace(place)}
	if n.School == "" {
		n.School = urlSchool
	}
	if n.Password == "" && old != nil {
		n.Password = old.Password
	}
	if n.Server != "" && n.School == "" {
		n.School = a.untis.findSchool(ctx, n.Server)
	}
	if n.Server == "" || n.School == "" || n.User == "" || n.Password == "" {
		return &loginInput{"Fill in all fields"}
	}
	changed := old == nil || old.Server != n.Server || old.School != n.School || old.User != n.User || old.Password != n.Password
	if changed {
		// After WebUntis rejected a login, wait before the next try: schools lock accounts after a few.
		a.syncMu.Lock()
		cool := a.now().Before(a.cooldownUntil)
		a.syncMu.Unlock()
		if cool {
			return &loginInput{"WebUntis just rejected a login, try again in a minute"}
		}
		err := a.untis.checkLogin(ctx, n.Server, n.School, n.User, n.Password)
		var ue *UntisError
		if errors.As(err, &ue) && ue.UnknownSchool() {
			// WebUntis wants the school's login name ("spengergasse"), people type its real name: look it up.
			// The first try ended before any password check, so this is not a second login attempt.
			if found := a.untis.findSchool(ctx, n.Server); found != "" && found != n.School {
				n.School = found
				err = a.untis.checkLogin(ctx, n.Server, n.School, n.User, n.Password)
			}
		}
		if err != nil {
			if !errors.As(err, &ue) {
				return err
			}
			switch {
			case ue.BadCredentials():
				a.syncMu.Lock()
				a.cooldownUntil = a.now().Add(60 * time.Second)
				a.syncMu.Unlock()
				return &loginInput{"WebUntis rejects the user name or password"}
			case ue.UnknownSchool():
				return &loginInput{"School not found on this server: use its WebUntis login name (school= in the login URL)"}
			}
			return &loginInput{"WebUntis not reachable: " + ue.Error()}
		}
	}
	if err := a.saveLogin(n); err != nil {
		return err
	}
	if changed {
		for _, k := range []string{"auth_blocked", "last_error", "last_sync", "last_attempt"} {
			if err := a.setMeta(k, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- sync: one at a time, never retries a rejected login ----

const (
	staleAfter = 30 * 60
	minGap     = 60
)

func (a *Absences) age(iso *string) float64 {
	if iso == nil || *iso == "" {
		return math.Inf(1)
	}
	t, err := time.Parse(time.RFC3339Nano, *iso)
	if err != nil {
		return math.Inf(1)
	}
	return a.now().Sub(t).Seconds()
}

type SyncStatus struct {
	Configured bool    `json:"configured"`
	LastSync   *string `json:"lastSync"`
	LastError  *string `json:"lastError"`
	Blocked    bool    `json:"blocked"`
	Stale      bool    `json:"stale"`
}

func (a *Absences) syncStatus() SyncStatus {
	last := a.getMeta("last_sync")
	login := a.loadLogin()
	blocked := login == nil // not set up counts as blocked: there is nothing to log in with
	if login != nil {
		if b := a.getMeta("auth_blocked"); b != nil && *b == loginHash(login) {
			blocked = true
		}
	}
	return SyncStatus{login != nil, last, a.getMeta("last_error"), blocked, a.age(last) > staleAfter}
}

type syncRun struct {
	done chan struct{}
	res  SyncStatus
	err  error
}

func (a *Absences) pull() (SyncStatus, error) {
	if err := a.setMeta("last_attempt", ptr(utcISO(a.now()))); err != nil {
		return SyncStatus{}, err
	}
	// the timetable tools log in with the same login: one at a time, and the block is checked inside the
	// lock, so a wrong stored password is tried once
	a.tt.lock.Lock()
	defer a.tt.lock.Unlock()
	login := a.loadLogin()
	if login == nil {
		return a.syncStatus(), nil
	}
	if b := a.getMeta("auth_blocked"); b != nil && *b == loginHash(login) {
		return a.syncStatus(), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	raw, err := a.untis.fetchSnapshot(ctx, login.Server, login.School, login.User, login.Password, a.today(), a.now())
	var ue *UntisError
	switch {
	case err == nil:
		if err := a.saveSnapshot(raw); err != nil {
			return SyncStatus{}, err
		}
		at, _ := raw.Get("fetchedAt")
		_ = a.setMeta("last_sync", ptr(at.(string)))
		_ = a.setMeta("last_error", nil)
	case errors.As(err, &ue) && ue.BadCredentials():
		_ = a.setMeta("auth_blocked", ptr(loginHash(login)))
		_ = a.setMeta("last_error", ptr("WebUntis rejects the stored login"))
	case errors.As(err, &ue):
		_ = a.setMeta("last_error", ptr(ue.Error()))
	default:
		return SyncStatus{}, err
	}
	return a.syncStatus(), nil
}

// sync pulls WebUntis when the data is older than 30 min (force: now, at most once a minute).
// A second caller waits for the running pull; the pull itself is not cancelled with the request.
func (a *Absences) sync(ctx context.Context, force bool) (SyncStatus, error) {
	a.syncMu.Lock()
	r := a.running
	if r == nil {
		st := a.syncStatus()
		if st.Blocked || (!force && !st.Stale) || a.age(a.getMeta("last_attempt")) < minGap {
			a.syncMu.Unlock()
			return st, nil
		}
		r = &syncRun{done: make(chan struct{})}
		a.running = r
		core.Go("absences sync", a.d.Log, func() {
			var res SyncStatus
			var err error
			func() {
				defer core.CatchPanic(&err) // waiters get an error, the next sync can run
				res, err = a.pull()
			}()
			a.syncMu.Lock()
			r.res, r.err = res, err
			a.running = nil
			a.syncMu.Unlock()
			close(r.done)
		})
	}
	a.syncMu.Unlock()
	select {
	case <-r.done:
		return r.res, r.err
	case <-ctx.Done():
		return SyncStatus{}, ctx.Err()
	}
}

// ---- views shared by the website and the MCP tools ----

type DayView struct {
	Date       string    `json:"date"`
	Status     string    `json:"status"`
	OnlyLate   bool      `json:"onlyLate"`
	Reason     string    `json:"reason"`
	ExportedAt *string   `json:"exportedAt"`
	AskedAt    *string   `json:"askedAt"`
	Absences   []Absence `json:"absences"`
}

func (a *Absences) dayViews(snap *Snapshot) ([]DayView, error) {
	notes, err := a.loadNotes()
	if err != nil {
		return nil, err
	}
	out := []DayView{}
	for _, d := range groupDays(snap.Absences) {
		n := notes[d.Date]
		excused, onlyLate := 0, true
		for _, x := range d.Absences {
			if x.Excused {
				excused++
			}
			onlyLate = onlyLate && x.Late
		}
		status := "open"
		if excused == len(d.Absences) {
			status = "excused"
		} else if excused > 0 {
			status = "partial"
		}
		out = append(out, DayView{d.Date, status, onlyLate, n.Reason, n.ExportedAt, n.AskedAt, d.Absences})
	}
	return out, nil
}

type Range struct {
	Key     string `json:"key"`
	Start   string `json:"start"`
	End     string `json:"end"`
	Label   string `json:"label"`
	Current string `json:"current"`
}

// pickRange: semester (the current one, default), s1, s2, year, or custom with start and end.
func (a *Absences) pickRange(snap *Snapshot, which, start, end string) Range {
	s1, s2 := snap.Semesters[0], snap.Semesters[1]
	current := "s1"
	if a.today() >= s2.Start {
		current = "s2"
	}
	if start != "" && end != "" && isoRe.MatchString(start) && isoRe.MatchString(end) {
		return Range{"custom", start, end, start + " bis " + end, current}
	}
	key := current
	if which == "s1" || which == "s2" || which == "year" {
		key = which
	}
	switch key {
	case "s1":
		return Range{key, s1.Start, s1.End, s1.Name, current}
	case "s2":
		return Range{key, s2.Start, s2.End, s2.Name, current}
	}
	return Range{"year", snap.Schoolyear.Start, snap.Schoolyear.End, "Schuljahr", current}
}

func (a *Absences) attendance(snap *Snapshot, rng Range) (*Stats, []*Stats) {
	stats := subjectStats(snap.Lessons, snap.Parts, snap.Units, rng.Start, rng.End, a.viennaNow())
	stats = groupStats(stats, a.loadGroups())
	return totalStats(stats), stats
}

type letterCheck struct {
	Name, Klasse string
	Days         []DayView
}

// letterError is a ValueError of check_letter (German: it reaches the owner).
type letterError struct{ msg string }

func (e *letterError) Error() string { return e.msg }

// checkLetter checks that every date has absences and a reason.
func (a *Absences) checkLetter(dates []string) (*letterCheck, error) {
	snap, err := a.loadSnapshot()
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, d := range dates {
		if isoRe.MatchString(d) {
			wanted[d] = true
		}
	}
	if snap == nil || len(wanted) == 0 {
		return nil, &letterError{"Keine Tage ausgewählt"}
	}
	views, err := a.dayViews(snap)
	if err != nil {
		return nil, err
	}
	var days []DayView
	for _, d := range views {
		if wanted[d.Date] {
			days = append(days, d)
		}
	}
	sort.SliceStable(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	if len(days) == 0 {
		return nil, &letterError{"Keine Abwesenheiten an diesen Tagen"}
	}
	var missing []string
	for _, d := range days {
		if strings.TrimSpace(d.Reason) == "" {
			missing = append(missing, d.Date)
		}
	}
	if len(missing) > 0 {
		return nil, &letterError{"Für jeden Tag braucht es einen Grund (fehlt: " + strings.Join(missing, ", ") + ")"}
	}
	return &letterCheck{snap.Name, snap.Klasse, days}, nil
}
