package moodle

import (
	"context"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// Shapes for the website and the MCP tools (field order = Python dict order).

type File struct {
	Name     string  `json:"name"`
	URL      string  `json:"url"`
	View     string  `json:"view"`
	Mime     string  `json:"mime"`
	Size     any     `json:"size"`
	Modified *string `json:"modified"`
}

func fileOf(c map[string]any) File {
	p := strings.Trim(str(c["filepath"]), "/")
	name := str(c["filename"])
	if p != "" {
		name = p + "/" + name
	}
	size := c["filesize"]
	if !truthy(size) {
		size = 0
	}
	return File{Name: name, URL: str(c["fileurl"]), View: viewURL(str(c["fileurl"])), Mime: str(c["mimetype"]), Size: size, Modified: iso(c["timemodified"])}
}

type Course struct {
	ID         any     `json:"id"`
	Name       string  `json:"name"`
	Short      string  `json:"short"`
	Progress   *int64  `json:"progress"`
	LastAccess *string `json:"lastAccess"`
	Ended      bool    `json:"ended"`
	Favourite  bool    `json:"favourite"`
}

type HomeCourse struct {
	Course
	Grade *string `json:"grade"`
}

type Deadline struct {
	CMID     *int64  `json:"cmid"`
	Name     string  `json:"name"`
	Course   string  `json:"course"`
	CourseID any     `json:"courseId"`
	Type     string  `json:"type"`
	Due      *string `json:"due"`
	Overdue  bool    `json:"overdue"`
	Action   *string `json:"action"`
	URL      string  `json:"url"`
}

type Home struct {
	Due     []Deadline   `json:"due"`
	Courses []HomeCourse `json:"courses"`
}

type Date struct {
	ID    any     `json:"id"`
	Label string  `json:"label"`
	Time  *string `json:"time"`
}

type Module struct {
	CMID        any     `json:"cmid"`
	Name        string  `json:"name"`
	Type        string  `json:"type"`
	Instance    any     `json:"instance"`
	URL         string  `json:"url"`
	Description string  `json:"description"`
	Files       []File  `json:"files"`
	Link        any     `json:"link"`
	Done        bool    `json:"done"`
	Restricted  *string `json:"restricted"`
	// assignments only: own submission status (none, draft, submitted, reopened) and grade
	Status *string `json:"status"`
	Grade  *string `json:"grade"`
	// id says which date it is (duedate, timeopen, ...); the label is localized
	Dates []Date `json:"dates"`
}

type Section struct {
	ID      any      `json:"id"`
	Number  any      `json:"number"`
	Name    string   `json:"name"`
	Summary string   `json:"summary"`
	Modules []Module `json:"modules"`
}

type CoursePage struct {
	ID       int64       `json:"id"`
	Name     string      `json:"name"`
	Total    *string     `json:"total"`
	Grades   []GradeItem `json:"grades"`
	Sections []Section   `json:"sections"`
}

type GradeItem struct {
	Name       string  `json:"name"`
	Type       string  `json:"type"`
	Total      bool    `json:"total"`
	CMID       any     `json:"cmid"`
	Grade      string  `json:"grade"`
	Range      string  `json:"range"`
	Percentage string  `json:"percentage"`
	Weight     string  `json:"weight"`
	Feedback   string  `json:"feedback"`
	GradedAt   *string `json:"gradedAt"`
}

func (m *Moodle) coursesRaw(ctx context.Context) ([]any, error) {
	uid, err := m.userID(ctx)
	if err != nil {
		return nil, err
	}
	v, err := m.Cached(ctx, "core_enrol_get_users_courses", map[string]any{"userid": uid})
	return ls(v), err
}

// Courses are the enrolled courses, last used first; ended ones only with includePast.
func (m *Moodle) Courses(ctx context.Context, includePast bool) ([]Course, error) {
	raw, err := m.coursesRaw(ctx)
	if err != nil {
		return nil, err
	}
	now := float64(time.Now().UnixNano()) / 1e9
	out := []Course{}
	for _, x := range raw {
		c := mp(x)
		end, _ := numF(c["enddate"])
		ended := truthy(c["enddate"]) && end < now
		if ended && !includePast {
			continue
		}
		var progress *int64
		if p, ok := numF(c["progress"]); ok {
			progress = ptr(int64(math.RoundToEven(p)))
		}
		out = append(out, Course{ID: c["id"], Name: plain(c["fullname"]), Short: plain(c["shortname"]), Progress: progress,
			LastAccess: iso(c["lastaccess"]), Ended: ended, Favourite: truthy(c["isfavourite"])})
	}
	sort.SliceStable(out, func(i, j int) bool { return deref(out[i].LastAccess) > deref(out[j].LastAccess) })
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Deadlines are the open to-dos of the dashboard timeline. Submitted work no longer shows up here.
func (m *Moodle) Deadlines(ctx context.Context, days, overdueDays int) ([]Deadline, error) {
	hour := time.Now().Unix() / 3600 * 3600 // whole hours, so the cache key stays the same for a while
	days = min(max(days, 1), 180)
	v, err := m.Cached(ctx, "core_calendar_get_action_events_by_timesort", map[string]any{
		"timesortfrom":              hour - int64(overdueDays)*86400,
		"timesortto":                hour + 3600 + int64(days)*86400,
		"limitnum":                  50,
		"limittononsuspendedevents": true,
	})
	if err != nil {
		return nil, err
	}
	rows := []Deadline{}
	for _, x := range ls(mp(v)["events"]) {
		e := mp(x)
		course := mp(e["course"])
		action := mp(e["action"])
		// Moodle 5 puts the cmid, not the activity id, into instance; the view url is the reliable source.
		var cmid *int64
		id := ""
		if u := str(e["url"]); u != "" {
			_, q, _ := strings.Cut(strings.SplitN(u, "#", 2)[0], "?")
			for _, kv := range parseQsl(q) {
				if kv.k == "id" {
					id = kv.v
				}
			}
		}
		if id != "" && strings.Trim(id, "0123456789") == "" {
			if n, err := strconv.ParseInt(id, 10, 64); err == nil {
				cmid = &n
			}
		}
		name := e["activityname"]
		if !truthy(name) {
			name = e["name"]
		}
		var act *string
		if truthy(action["actionable"]) {
			if s, ok := action["name"].(string); ok {
				act = &s
			}
		}
		rows = append(rows, Deadline{CMID: cmid, Name: plain(name), Course: plain(course["fullname"]), CourseID: course["id"],
			Type: str(e["modulename"]), Due: iso(e["timesort"]), Overdue: truthy(e["overdue"]), Action: act, URL: str(e["url"])})
	}
	return rows, nil
}

func (m *Moodle) courseGrades(ctx context.Context) (map[string]string, error) {
	v, err := m.Cached(ctx, "gradereport_overview_get_course_grades", nil)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, x := range ls(mp(v)["grades"]) {
		g := mp(x)
		out[str(g["courseid"])] = str(g["grade"])
	}
	return out, nil
}

// Home is the Moodle tab: what is open (due within half a year, or overdue for a month) and the courses.
func (m *Moodle) Home(ctx context.Context) (*Home, error) {
	var (
		cs     []Course
		grades map[string]string
		due    []Deadline
		errs   [3]error
		wg     sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); defer core.CatchPanic(&errs[0]); cs, errs[0] = m.Courses(ctx, false) }()
	go func() { defer wg.Done(); defer core.CatchPanic(&errs[1]); grades, errs[1] = m.courseGrades(ctx) }()
	go func() { defer wg.Done(); defer core.CatchPanic(&errs[2]); due, errs[2] = m.Deadlines(ctx, 180, 30) }()
	wg.Wait()
	if err := firstErr(errs[:]); err != nil {
		return nil, err
	}
	out := &Home{Due: due, Courses: []HomeCourse{}}
	for _, c := range cs {
		g := strings.TrimSpace(grades[str(c.ID)])
		hc := HomeCourse{Course: c}
		if g != "" && g != "-" {
			hc.Grade = &g
		}
		out.Courses = append(out.Courses, hc)
	}
	return out, nil
}

func firstErr(errs []error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func moduleOf(x map[string]any) *Module {
	visible := true
	if v, ok := x["uservisible"]; ok {
		visible = truthy(v)
	}
	if !visible && !truthy(x["availabilityinfo"]) {
		return nil
	}
	state, _ := numF(mp(x["completiondata"])["state"])
	out := &Module{CMID: x["id"], Name: plain(x["name"]), Type: str(x["modname"]), Instance: x["instance"], URL: str(x["url"]),
		Description: localHTML(str(x["description"])), Files: []File{}, Done: state > 0, Dates: []Date{}}
	if !visible {
		r := htmlText(str(x["availabilityinfo"]))
		if r == "" {
			r = "Not available"
		}
		out.Restricted = &r
	}
	for _, d := range ls(x["dates"]) {
		dm := mp(d)
		id := dm["dataid"]
		if !truthy(id) {
			id = ""
		}
		out.Dates = append(out.Dates, Date{ID: id, Label: strings.TrimRight(plain(dm["label"]), ":"), Time: iso(dm["timestamp"])})
	}
	for _, c := range ls(x["contents"]) {
		cm := mp(c)
		switch {
		case str(cm["type"]) == "url":
			out.Link = cm["fileurl"]
		case str(cm["type"]) == "file" && !truthy(cm["isexternalfile"]):
			out.Files = append(out.Files, fileOf(cm))
		}
	}
	return out
}

// orDefault is _or: the default when Moodle refuses this one read (a missing login still fails).
func orDefault[T any](v T, err error, def T) (T, error) {
	if err == nil {
		return v, nil
	}
	var e *Error
	if errors.As(err, &e) && !e.NotConnected() {
		return def, nil
	}
	return v, err
}

// Course is the course page: sections and activities with files; assignments carry the own status and grade.
// Grades lists the graded items that are not an assignment row, Total the course total when there is one.
func (m *Moodle) Course(ctx context.Context, courseID int64) (*CoursePage, error) {
	var (
		sections any
		cs       []any
		items    []GradeItem
		errs     [3]error
		wg       sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		defer core.CatchPanic(&errs[0])
		sections, errs[0] = m.Cached(ctx, "core_course_get_contents", map[string]any{"courseid": courseID})
	}()
	go func() { defer wg.Done(); defer core.CatchPanic(&errs[1]); cs, errs[1] = m.coursesRaw(ctx) }()
	go func() {
		defer wg.Done()
		defer core.CatchPanic(&errs[2])
		v, err := m.GradeItems(ctx, courseID)
		items, errs[2] = orDefault(v, err, []GradeItem{})
	}()
	wg.Wait()
	if err := firstErr(errs[:]); err != nil {
		return nil, err
	}
	name := ""
	for _, x := range cs {
		if c := mp(x); numEq(c["id"], courseID) {
			name = plain(c["fullname"])
			break
		}
	}
	out := []Section{}
	for _, x := range ls(sections) {
		s := mp(x)
		mods := []Module{}
		for _, mx := range ls(s["modules"]) {
			if mod := moduleOf(mp(mx)); mod != nil {
				mods = append(mods, *mod)
			}
		}
		summary := localHTML(str(s["summary"]))
		if len(mods) == 0 && htmlText(summary) == "" {
			continue
		}
		number, ok := s["section"]
		if !ok {
			number = 0
		}
		out = append(out, Section{ID: s["id"], Number: number, Name: plain(s["name"]), Summary: summary, Modules: mods})
	}

	var graded []GradeItem
	for _, g := range items {
		if g.Grade != "-" {
			graded = append(graded, g)
		}
	}
	byCMID := map[string]string{}
	for _, g := range graded {
		if truthy(g.CMID) {
			byCMID[str(g.CMID)] = g.Grade
		}
	}
	var assigns []*Module
	for i := range out {
		for j := range out[i].Modules {
			md := &out[i].Modules[j]
			if md.Type == "assign" && md.Restricted == nil && truthy(md.Instance) {
				assigns = append(assigns, md)
			}
		}
	}
	states := make([]map[string]any, len(assigns))
	serrs := make([]error, len(assigns))
	for i, md := range assigns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer core.CatchPanic(&serrs[i])
			v, err := m.Cached(ctx, "mod_assign_get_submission_status", map[string]any{"assignid": md.Instance})
			v, err = orDefault(v, err, any(map[string]any{}))
			states[i], serrs[i] = mp(v), err
		}()
	}
	wg.Wait()
	if err := firstErr(serrs); err != nil {
		return nil, err
	}
	shown := map[string]bool{}
	for i, md := range assigns {
		status, _, _ := plugins(states[i])
		if status == "" || status == "new" {
			status = "none"
		}
		md.Status = &status
		if g, ok := byCMID[str(md.CMID)]; ok {
			md.Grade = &g
		}
		shown[str(md.CMID)] = true
	}
	page := &CoursePage{ID: courseID, Name: name, Grades: []GradeItem{}, Sections: out}
	for _, g := range graded {
		if g.Type == "course" {
			page.Total = ptr(g.Grade)
			break
		}
	}
	for _, g := range graded {
		if g.Type != "course" && !(g.CMID != nil && shown[str(g.CMID)]) {
			page.Grades = append(page.Grades, g)
		}
	}
	return page, nil
}

// GradeItems is every grade item of a course, graded or not.
func (m *Moodle) GradeItems(ctx context.Context, courseID int64) ([]GradeItem, error) {
	uid, err := m.userID(ctx)
	if err != nil {
		return nil, err
	}
	v, err := m.Cached(ctx, "gradereport_user_get_grade_items", map[string]any{"courseid": courseID, "userid": uid})
	if err != nil {
		return nil, err
	}
	ug := ls(mp(v)["usergrades"])
	var first map[string]any
	if len(ug) > 0 {
		first = mp(ug[0])
	}
	rows := []GradeItem{}
	for _, x := range ls(first["gradeitems"]) {
		it := mp(x)
		if truthy(it["gradeishidden"]) {
			continue
		}
		kind := str(it["itemtype"])
		name := plain(it["itemname"])
		if name == "" {
			name = map[string]string{"course": "Course total", "category": "Category total"}[kind]
			if name == "" {
				name = "(unnamed)"
			}
		}
		typ := str(it["itemmodule"])
		if typ == "" {
			typ = kind
		}
		var cmid any
		if truthy(it["cmid"]) {
			cmid = it["cmid"]
		}
		grade := whole(plain(it["gradeformatted"]))
		if grade == "" {
			grade = "-"
		}
		weight := str(it["weightformatted"])
		if weight == "-" {
			weight = ""
		}
		rows = append(rows, GradeItem{Name: name, Type: typ, Total: kind == "course" || kind == "category", CMID: cmid, Grade: grade,
			Range: plain(it["rangeformatted"]), Percentage: whole(plain(it["percentageformatted"])), Weight: weight,
			Feedback: htmlText(str(it["feedback"])), GradedAt: iso(it["gradedategraded"])})
	}
	return rows, nil
}
