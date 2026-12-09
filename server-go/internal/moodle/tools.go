package moodle

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// ---- MCP tools (JSON text, the shapes of the former moodle-mcp) ------------------------------

func relative(seconds float64) string {
	past, s := seconds < 0, math.Abs(seconds)
	if s < 60 {
		return "now"
	}
	var text string
	switch {
	case s < 3600:
		text = fmt.Sprintf("%dm", int64(s/60))
	case s < 48*3600:
		text = fmt.Sprintf("%dh %dm", int64(s/3600), int64(math.Mod(math.Floor(s/60), 60)))
	default:
		text = fmt.Sprintf("%dd %dh", int64(s/86400), int64(math.Mod(math.Floor(s/3600), 24)))
	}
	if past {
		return text + " ago"
	}
	return "in " + text
}

func local(iso *string) (time.Time, bool) {
	if iso == nil || *iso == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, *iso)
	if err != nil {
		return time.Time{}, false
	}
	return t.In(tz), true
}

func date(iso *string) string {
	if t, ok := local(iso); ok {
		return t.Format("2006-01-02 15:04")
	}
	return ""
}

func when(iso *string) string {
	t, ok := local(iso)
	if !ok {
		return ""
	}
	now := float64(time.Now().UnixNano()) / 1e9
	return t.Format("Mon 2006-01-02 15:04") + " (" + relative(float64(t.Unix())-now) + ")"
}

// lean is Python's _lean (core.Lean).
func lean(o core.O) core.O { return core.Lean(o) }

func fileOut(f File) core.O {
	return lean(core.O{{K: "name", V: f.Name}, {K: "url", V: f.URL}, {K: "mimetype", V: f.Mime}, {K: "size", V: f.Size}, {K: "modified", V: date(f.Modified)}})
}

func filesOut(fs []File) []core.O {
	out := []core.O{}
	for _, f := range fs {
		out = append(out, fileOut(f))
	}
	return out
}

func text(s string) []core.Content { return core.TextResult(s) }

// missing is Python's TypeError for missing positional arguments.
func missing(fn string, a core.Args, names ...string) error {
	var gone []string
	for _, n := range names {
		if !a.Has(n) {
			gone = append(gone, "'"+n+"'")
		}
	}
	switch len(gone) {
	case 0:
		return nil
	case 1:
		return &core.BadArgs{Msg: fmt.Sprintf("%s() missing 1 required positional argument: %s", fn, gone[0])}
	}
	return &core.BadArgs{Msg: fmt.Sprintf("%s() missing %d required positional arguments: %s and %s", fn, len(gone),
		strings.Join(gone[:len(gone)-1], ", "), gone[len(gone)-1])}
}

func (m *Moodle) coursesTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	cs, err := m.Courses(ctx, a.Bool("include_past"))
	if err != nil {
		return nil, err
	}
	out := []core.O{}
	for _, c := range cs {
		out = append(out, lean(core.O{{K: "id", V: c.ID}, {K: "name", V: c.Name}, {K: "short", V: c.Short}, {K: "progress_percent", V: c.Progress},
			{K: "last_access", V: date(c.LastAccess)}, {K: "ended", V: c.Ended}, {K: "favourite", V: c.Favourite}}))
	}
	return text(core.PyJSON(out)), nil
}

func (m *Moodle) deadlinesTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	days := 14
	if a.Bool("days") {
		d, err := a.Int("days", 14)
		if err != nil {
			return nil, err
		}
		if d > 0 {
			days = d
		}
	}
	overdue := 60
	if a.Bool("skip_overdue") {
		overdue = 0
	}
	rows, err := m.Deadlines(ctx, days, overdue)
	if err != nil {
		return nil, err
	}
	out := []core.O{}
	for _, r := range rows {
		out = append(out, lean(core.O{{K: "due", V: when(r.Due)}, {K: "name", V: r.Name}, {K: "course", V: r.Course}, {K: "course_id", V: r.CourseID},
			{K: "type", V: r.Type}, {K: "cmid", V: r.CMID}, {K: "overdue", V: r.Overdue}, {K: "action", V: r.Action}, {K: "url", V: r.URL}}))
	}
	return text(core.PyJSON(out)), nil
}

func (m *Moodle) courseContentsTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("course_contents_tool", a, "course_id"); err != nil {
		return nil, err
	}
	id, err := a.MustInt("course_id")
	if err != nil {
		return nil, err
	}
	c, err := m.Course(ctx, int64(id))
	if err != nil {
		return nil, err
	}
	want := ""
	if a.Bool("section") {
		want = strings.ToLower(strings.TrimSpace(a.Str("section")))
	}
	out := []core.O{}
	for _, s := range c.Sections {
		if want != "" && str(s.Number) != want && !strings.Contains(strings.ToLower(s.Name), want) {
			continue
		}
		mods := []core.O{}
		for _, md := range s.Modules {
			label := md.Type == "label"
			u, n := md.URL, 400
			if label {
				u, n = "", 1500
			}
			dates := []string{}
			for _, d := range md.Dates {
				dates = append(dates, d.Label+" "+date(d.Time))
			}
			mods = append(mods, lean(core.O{
				{K: "cmid", V: md.CMID}, {K: "name", V: md.Name}, {K: "type", V: md.Type}, {K: "instance", V: md.Instance}, {K: "url", V: u},
				{K: "description", V: clipDots(htmlText(md.Description), n)}, {K: "dates", V: dates},
				{K: "restricted", V: clipDots(deref(md.Restricted), 300)}, {K: "done", V: md.Done}, {K: "submission", V: md.Status},
				{K: "grade", V: md.Grade}, {K: "link", V: md.Link}, {K: "files", V: filesOut(md.Files)},
			}))
		}
		sec := lean(core.O{{K: "number", V: s.Number}, {K: "name", V: s.Name}, {K: "summary", V: clipDots(htmlText(s.Summary), 600)}})
		out = append(out, append(sec, core.KV{K: "modules", V: mods}))
	}
	if want != "" && len(out) == 0 {
		return nil, &core.BadArgs{Msg: "no section matches " + pyRepr(a["section"])}
	}
	return text(core.PyJSON(core.O{{K: "course_id", V: c.ID}, {K: "course", V: c.Name}, {K: "sections", V: out}})), nil
}

func assignmentOut(d *Assignment) core.O {
	types := []string{}
	if d.Files {
		var extra []string
		if d.MaxFiles != nil && *d.MaxFiles != 0 {
			extra = append(extra, fmt.Sprintf("max %d files", *d.MaxFiles))
		}
		if d.MaxBytes != nil && *d.MaxBytes != 0 {
			extra = append(extra, fmt.Sprintf("max %d MB each", *d.MaxBytes>>20))
		}
		if d.FileTypes != "" {
			extra = append(extra, "types "+d.FileTypes)
		}
		t := "file"
		if len(extra) > 0 {
			t += " (" + strings.Join(extra, ", ") + ")"
		}
		types = append(types, t)
	}
	if d.OnlineText {
		types = append(types, "online_text")
	}
	out := lean(core.O{
		{K: "assignment_id", V: d.ID}, {K: "cmid", V: d.CMID}, {K: "course_id", V: d.CourseID}, {K: "course", V: d.Course},
		{K: "name", V: d.Name}, {K: "url", V: d.URL}, {K: "opens", V: when(d.Opens)}, {K: "due", V: when(d.Due)},
		{K: "cutoff", V: when(d.Cutoff)}, {K: "extension_due", V: when(d.ExtensionDue)}, {K: "attachments", V: filesOut(d.Attachments)},
		{K: "has_submit_button", V: d.SubmitButton}, {K: "team_submission", V: d.Team},
	})
	out = append(out, core.KV{K: "description", V: htmlText(d.Description)}, core.KV{K: "submission_types", V: types})
	if s := d.Submission; s != nil {
		status := s.Status
		if status == "none" {
			status = "nothing submitted"
		}
		sub := lean(core.O{{K: "status", V: status}, {K: "grading_status", V: s.Grading}, {K: "last_modified", V: date(s.Modified)},
			{K: "needs_finalize", V: s.NeedsSubmit}, {K: "locked", V: s.Locked}, {K: "files", V: filesOut(s.Files)}, {K: "online_text", V: htmlText(s.Text)}})
		out = append(out, core.KV{K: "submission", V: append(sub, core.KV{K: "can_edit", V: s.CanEdit})})
	}
	if fb := d.Feedback; fb != nil {
		out = append(out, core.KV{K: "feedback", V: lean(core.O{{K: "grade", V: fb.Grade}, {K: "graded_at", V: date(fb.GradedAt)},
			{K: "comments", V: htmlText(fb.Comments)}, {K: "files", V: filesOut(fb.Files)}})})
	}
	return out
}

// find is _find: the model often passes the cmid as assignment_id, so both are tried.
func (m *Moodle) find(ctx context.Context, a core.Args, withCMID bool) (map[string]any, error) {
	byID := a.Bool("assignment_id")
	if !byID && !(withCMID && a.Bool("cmid")) {
		return nil, &core.BadArgs{Msg: "give assignment_id or cmid"}
	}
	k := "assignment_id"
	if !byID {
		k = "cmid"
	}
	ref, err := a.Int(k, 0)
	if err != nil {
		return nil, err
	}
	return m.FindAssignment(ctx, int64(ref), 0, !byID)
}

func (m *Moodle) assignmentTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	as, err := m.find(ctx, a, true)
	if err != nil {
		return nil, err
	}
	d, err := m.DescribeAssignment(ctx, as)
	if err != nil {
		return nil, err
	}
	return text(core.PyJSON(assignmentOut(d))), nil
}

func (m *Moodle) gradesTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if !a.Bool("course_id") {
		home, err := m.Home(ctx)
		if err != nil {
			return nil, err
		}
		out := []core.O{}
		for _, c := range home.Courses {
			g := "-"
			if c.Grade != nil && *c.Grade != "" {
				g = *c.Grade
			}
			out = append(out, core.O{{K: "course_id", V: c.ID}, {K: "course", V: c.Name}, {K: "grade", V: g}})
		}
		return text(core.PyJSON(out)), nil
	}
	id, err := a.Int("course_id", 0)
	if err != nil {
		return nil, err
	}
	items, err := m.GradeItems(ctx, int64(id))
	if err != nil {
		return nil, err
	}
	out := []core.O{}
	for _, it := range items {
		o := lean(core.O{{K: "name", V: it.Name}, {K: "type", V: it.Type}, {K: "cmid", V: it.CMID}, {K: "range", V: it.Range},
			{K: "percentage", V: it.Percentage}, {K: "weight", V: it.Weight}, {K: "feedback", V: it.Feedback}, {K: "graded_at", V: date(it.GradedAt)}})
		out = append(out, append(o, core.KV{K: "grade", V: it.Grade}))
	}
	return text(core.PyJSON(core.O{{K: "course_id", V: id}, {K: "items", V: out}})), nil
}

func (m *Moodle) readFileTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("read_file_tool", a, "url"); err != nil {
		return nil, err
	}
	u, err := a.MustStr("url")
	if err != nil {
		return nil, err
	}
	name, mime, data, err := m.Download(ctx, u)
	if err != nil {
		return nil, err
	}
	out := core.O{{K: "name", V: name}, {K: "mimetype", V: mime}, {K: "size", V: len(data)},
		{K: "download_url", V: m.link(core.Origin(ctx), "/api/mcp/moodle-file", "file|"+u, [2]string{"url", u})}}
	if contains(images, mime) && len(data) <= 5*1024*1024 {
		return []core.Content{{Type: "text", Text: core.PyJSON(out)}, {Type: "image", Data: base64.StdEncoding.EncodeToString(data), MimeType: mime}}, nil
	}
	txt, err := ExtractText(name, mime, data)
	if err != nil {
		nt, ok := err.(*NoText)
		if !ok {
			return nil, err
		}
		out = append(out, core.KV{K: "note", V: fmt.Sprintf("%s; fetch it with curl -o <file> '<download_url>' (valid %d min)", nt.Msg, linkSeconds/60)})
		return text(core.PyJSON(out)), nil
	}
	runes := []rune(txt)
	total := len(runes)
	out = append(out, core.KV{K: "total_chars", V: total})
	offset := 0
	if a.Bool("offset") {
		if offset, err = a.Int("offset", 0); err != nil {
			return nil, err
		}
	}
	size := 30000
	if a.Bool("max_chars") {
		n, err := a.Int("max_chars", 30000)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			size = n
		}
	}
	start := min(max(offset, 0), total)
	end := min(start+size, total)
	if end < total {
		out = append(out, core.KV{K: "next_offset", V: end})
	}
	out = append(out, core.KV{K: "text", V: string(runes[start:end])})
	return text(core.PyJSON(out)), nil
}

func (m *Moodle) uploadLinkTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("upload_link_tool", a, "name"); err != nil {
		return nil, err
	}
	name, ok := core.PyScalarStr(a["name"]) // Python: new_upload(str(name))
	if !ok {
		return nil, &core.BadArgs{Msg: fmt.Sprintf("name must be a string, not '%s'", core.PyType(a["name"]))}
	}
	id, err := m.d.Uploads.New(name)
	if err != nil {
		return nil, err
	}
	u := m.link(core.Origin(ctx), "/api/mcp/moodle-upload/"+id, "upload|"+id)
	return text(core.PyJSON(core.O{{K: "upload_id", V: id}, {K: "url", V: u}, {K: "how", V: "curl -sS -T <local file> '" + u + "'"}, {K: "valid_minutes", V: linkSeconds / 60}})), nil
}

// optStrList is an optional list of strings: nil when missing or null (Python's list(x or [])); BadArgs when
// not a list (a string where a list belongs must never turn into "no files" for a write) or an item is not a
// string. pyStr: numbers and booleans in it become Python's str(x) instead.
func optStrList(a core.Args, k string, pyStr bool) ([]string, error) {
	if a[k] == nil {
		return nil, nil
	}
	l, err := a.MustList(k)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(l))
	for i, x := range l {
		s, ok := x.(string)
		if !ok && pyStr {
			s, ok = core.PyScalarStr(x)
		}
		if !ok {
			return nil, &core.BadArgs{Msg: fmt.Sprintf("%s[%d] must be a string, not '%s'", k, i, core.PyType(x))}
		}
		out[i] = s
	}
	return out, nil
}

// optBool is an optional boolean of a write: false when missing or null; BadArgs for anything but true/false
// (Python's truthiness would finalize on "false").
func optBool(a core.Args, k string) (bool, error) {
	switch v := a[k].(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	}
	return false, &core.BadArgs{Msg: fmt.Sprintf("%s must be true or false", k)}
}

func intOr0(a core.Args, k string) (int64, error) {
	if !a.Bool(k) {
		return 0, nil
	}
	n, err := a.Int(k, 0)
	return int64(n), err
}

func (m *Moodle) choiceTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("choice_tool", a, "cmid"); err != nil {
		return nil, err
	}
	cmid, err := a.MustInt("cmid")
	if err != nil {
		return nil, err
	}
	course, err := intOr0(a, "course_id")
	if err != nil {
		return nil, err
	}
	c, err := m.Choice(ctx, int64(cmid), course)
	if err != nil {
		return nil, err
	}
	return text(core.PyJSON(c)), nil
}

func (m *Moodle) chooseTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("choose_tool", a, "cmid", "option_ids"); err != nil {
		return nil, err
	}
	cmid, err := a.MustInt("cmid")
	if err != nil {
		return nil, err
	}
	course, err := intOr0(a, "course_id")
	if err != nil {
		return nil, err
	}
	list, err := a.MustList("option_ids")
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, x := range list {
		n, err := pyInt(x)
		if err != nil {
			return nil, err
		}
		ids = append(ids, n)
	}
	if err := m.AnswerChoice(ctx, int64(cmid), course, ids); err != nil {
		return nil, err
	}
	c, err := m.Choice(ctx, int64(cmid), course)
	if err != nil {
		return nil, err
	}
	return text(core.PyJSON(c)), nil
}

func (m *Moodle) publicationTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("publication_tool", a, "cmid"); err != nil {
		return nil, err
	}
	cmid, err := a.MustInt("cmid")
	if err != nil {
		return nil, err
	}
	p, err := m.Publication(ctx, int64(cmid))
	if err != nil {
		return nil, err
	}
	return text(core.PyJSON(p)), nil
}

func (m *Moodle) publicationChangeTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("publication_change_tool", a, "cmid"); err != nil {
		return nil, err
	}
	uploads, err := optStrList(a, "uploads", false)
	if err != nil {
		return nil, err
	}
	remove, err := optStrList(a, "remove", true) // Python: {str(n) for n in remove or []}
	if err != nil {
		return nil, err
	}
	if len(uploads) == 0 && len(remove) == 0 {
		return nil, &core.BadArgs{Msg: "nothing to do: give uploads or remove"}
	}
	cmid, err := a.MustInt("cmid")
	if err != nil {
		return nil, err
	}
	taken, src, err := m.take(uploads)
	if err != nil {
		return nil, err
	}
	if err := m.ChangePublication(ctx, int64(cmid), src, setOf(remove)); err != nil {
		return nil, err
	}
	m.d.Uploads.Drop(taken)
	p, err := m.Publication(ctx, int64(cmid))
	if err != nil {
		return nil, err
	}
	return text(core.PyJSON(p)), nil
}

func (m *Moodle) submitAssignmentTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	if err := missing("submit_assignment_tool", a, "assignment_id"); err != nil {
		return nil, err
	}
	// arguments first: a wrong type must fail before anything is looked up or saved
	uploads, err := optStrList(a, "uploads", false)
	if err != nil {
		return nil, err
	}
	var onlineText *string
	if a["online_text"] != nil { // null is Python's None: no text change
		t, err := a.MustStr("online_text")
		if err != nil {
			return nil, err
		}
		onlineText = &t
	}
	as, err := m.find(ctx, a, false)
	if err != nil {
		return nil, err
	}
	replace, err := optBool(a, "replace_files")
	if err != nil {
		return nil, err
	}
	finalize, err := optBool(a, "finalize")
	if err != nil {
		return nil, err
	}
	change := len(uploads) > 0 || onlineText != nil || replace
	if !change && !finalize {
		return nil, &core.BadArgs{Msg: "nothing to do: give uploads, online_text, replace_files or finalize"}
	}
	out := core.O{{K: "saved", V: false}, {K: "finalized", V: false}}
	if change {
		if err := m.saveTool(ctx, as, uploads, replace, onlineText); err != nil {
			return nil, err
		}
		out.Set("saved", true)
	}
	drafts := numEq(as["submissiondrafts"], 1)
	if finalize {
		if !drafts {
			out.Set("note", "this assignment has no submit button: the saved submission already counts as submitted")
		} else {
			if err := m.SubmitForGrading(ctx, as); err != nil {
				return nil, err
			}
			out.Set("finalized", true)
		}
	} else if drafts {
		out.Set("note", "saved as draft: not submitted for grading until finalize=true")
	}
	d, err := m.DescribeAssignment(ctx, as)
	if err != nil {
		return nil, err
	}
	out.Set("assignment", assignmentOut(d))
	return text(core.PyJSON(out)), nil
}

// saveTool is _save outside an HTTP request.
func (m *Moodle) saveTool(ctx context.Context, a map[string]any, ids []string, replace bool, text *string) error {
	return m.save(ctx, a, ids, nil, replace, text)
}

// Tools are the moodle_* MCP tools in the Python TOOLS order.
func (m *Moodle) Tools() []core.Tool {
	const intT, boolT, strT = `{"type": "integer"}`, `{"type": "boolean"}`, `{"type": "string"}`
	return []core.Tool{
		{Name: "moodle_deadlines", Kind: core.Read, Handler: m.deadlinesTool,
			Description: "Moodle: open to-dos across all courses (dashboard timeline): assignments, quizzes and other activities that are due, with " +
				"course, due time and whether they are overdue. Submitted work no longer shows up here. days: how far ahead (default 14, " +
				"max 180); overdue items of the last 60 days are included unless skip_overdue.",
			Properties: `{"days": ` + intT + `, "skip_overdue": ` + boolT + `}`, Required: []string{}},
		{Name: "moodle_courses", Kind: core.Read, Handler: m.coursesTool,
			Description: "Moodle: enrolled courses with id, name, progress and last access. Ended courses only with include_past.",
			Properties:  `{"include_past": ` + boolT + `}`, Required: []string{}},
		{Name: "moodle_course_contents", Kind: core.Read, Handler: m.courseContentsTool,
			Description: "Moodle: sections and activities of one course with their files (name, url, type, size) and dates. section: only sections " +
				"whose number equals it or whose name contains it. Read a file with moodle_read_file and its url.",
			Properties: `{"course_id": ` + intT + `, "section": ` + strT + `}`, Required: []string{"course_id"}},
		{Name: "moodle_assignment", Kind: core.Read, Handler: m.assignmentTool,
			Description: "Moodle: one assignment in full: task description, attachments, due and cutoff dates, allowed submission types, the own " +
				"submission (status, files, text) and the teacher's feedback and grade. Give assignment_id (instance from " +
				"moodle_course_contents) or cmid (from moodle_deadlines or moodle_course_contents).",
			Properties: `{"assignment_id": ` + intT + `, "cmid": ` + intT + `}`, Required: []string{}},
		{Name: "moodle_grades", Kind: core.Read, Handler: m.gradesTool,
			Description: "Moodle: without course_id the overall grade per course; with course_id every grade item of that course with grade, range, " +
				"percentage, weight and feedback.",
			Properties: `{"course_id": ` + intT + `}`, Required: []string{}},
		{Name: "moodle_read_file", Kind: core.Read, Handler: m.readFileTool,
			Description: "Moodle: read a file (url from moodle_course_contents or moodle_assignment): PDF, Word, PowerPoint, OpenDocument, HTML and " +
				"plain text or code come back as text, images as images. Long text is paged with offset (next_offset of the call before). " +
				"download_url fetches the file itself with curl.",
			Properties: `{"url": ` + strT + `, "offset": ` + intT + `, "max_chars": ` + intT + `}`, Required: []string{"url"}},
		{Name: "moodle_upload_link", Kind: core.Write, Handler: m.uploadLinkTool,
			Description: "Moodle: step one of handing in a local file. Returns an upload_id and a link; send the file there with " +
				"curl -T <file> '<url>', then pass the upload_id to moodle_submit_assignment. The upload waits an hour at most.",
			Properties: `{"name": ` + strT + `}`, Required: []string{"name"}},
		{Name: "upload_link", Kind: core.Write, Handler: m.uploadLinkTool,
			Description: "Step one of handing in a local file anywhere (Teams add_assignment_file, moodle_submit_assignment, " +
				"moodle_publication_change). Returns an upload_id and a link; send the file with curl -T <file> '<url>'. The upload waits " +
				"an hour at most.",
			Properties: `{"name": ` + strT + `}`, Required: []string{"name"}},
		{Name: "moodle_choice", Kind: core.Read, Handler: m.choiceTool,
			Description: "Moodle choice (vote) activity by cmid: options with ids, own pick (checked), counts, limits, who picked what when shown, " +
				"whether it can be answered.",
			Properties: `{"cmid": ` + intT + `, "course_id": ` + intT + `}`, Required: []string{"cmid"}},
		{Name: "moodle_choose", Kind: core.Destructive, Handler: m.chooseTool,
			Description: "Moodle choice: vote for option ids (one unless the choice allows several) for real. Only when the user said which option.",
			Properties:  `{"cmid": ` + intT + `, "option_ids": {"type": "array", "items": ` + intT + `, "minItems": 1}, "course_id": ` + intT + `}`,
			Required:    []string{"cmid", "option_ids"}},
		{Name: "moodle_publication", Kind: core.Read, Handler: m.publicationTool,
			Description: "Moodle publication (student files folder) by cmid: own files with approval state, everybody's published files, canUpload.",
			Properties:  `{"cmid": ` + intT + `}`, Required: []string{"cmid"}},
		{Name: "moodle_publication_change", Kind: core.Destructive, Handler: m.publicationChangeTool,
			Description: "Moodle publication: add uploaded files (upload ids from upload_link; same name replaces) and/or remove own files by name. " +
				"Visible to the whole course: only when the user asked for it.",
			Properties: `{"cmid": ` + intT + `, "uploads": {"type": "array", "items": ` + strT + `}, "remove": {"type": "array", "items": ` + strT + `}}`,
			Required:   []string{"cmid"}},
		{Name: "moodle_submit_assignment", Kind: core.Destructive, Handler: m.submitAssignmentTool,
			Description: "Moodle: change the own submission of an assignment: add uploaded files (upload ids from moodle_upload_link) and/or set " +
				"the online text. Files already submitted are kept unless replace_files is set (a new file with the same name replaces " +
				"the old one). In assignments with a submit button the result stays a draft until finalize=true, which submits for " +
				"grading (accepting the submission statement) and usually cannot be undone. Only call this when the user clearly asked " +
				"to submit or upload.",
			Properties: `{"assignment_id": {"type": "integer", "description": "assignment id or cmid"}, "uploads": {"type": "array", "items": ` + strT +
				`}, "online_text": ` + strT + `, "replace_files": ` + boolT + `, "finalize": ` + boolT + `}`,
			Required: []string{"assignment_id"}},
	}
}
