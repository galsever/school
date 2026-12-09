package moodle

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/galsever/school/server-go/internal/core"
)

// ---- choices -------------------------------------------------------------------------

func (m *Moodle) findChoice(ctx context.Context, cmid, courseID int64) (map[string]any, error) {
	params := map[string]any{}
	if courseID != 0 {
		params["courseids"] = []any{courseID}
	}
	out, err := m.Cached(ctx, "mod_choice_get_choices_by_courses", params)
	if err != nil {
		return nil, err
	}
	for _, x := range ls(mp(out)["choices"]) {
		if c := mp(x); numEq(c["coursemodule"], cmid) {
			return c, nil
		}
	}
	return nil, &Error{"Choice not found in your courses", "not_found"}
}

type Option struct {
	ID       any      `json:"id"`
	Text     string   `json:"text"`
	Checked  bool     `json:"checked"`
	Disabled bool     `json:"disabled"`
	Count    any      `json:"count"`
	Max      any      `json:"max"`
	People   []string `json:"people"`
}

type Choice struct {
	ID        any      `json:"id"`
	CMID      int64    `json:"cmid"`
	Name      string   `json:"name"`
	Intro     string   `json:"intro"`
	Multiple  bool     `json:"multiple"`
	Answered  bool     `json:"answered"`
	CanAnswer bool     `json:"canAnswer"`
	Note      string   `json:"note"`
	Options   []Option `json:"options"`
	// who has not picked yet (only when the teacher shows it)
	Unanswered []string `json:"unanswered"`
}

// Choice is a choice activity: options with the own pick, how many took each and (when published) who.
func (m *Moodle) Choice(ctx context.Context, cmid, courseID int64) (*Choice, error) {
	c, err := m.findChoice(ctx, cmid, courseID)
	if err != nil {
		return nil, err
	}
	me, err := m.userID(ctx)
	if err != nil {
		return nil, err
	}
	var (
		opts, results any
		e1, e2        error
		wg            sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer core.CatchPanic(&e1)
		opts, e1 = m.Cached(ctx, "mod_choice_get_choice_options", map[string]any{"choiceid": c["id"]})
	}()
	go func() {
		defer wg.Done()
		defer core.CatchPanic(&e2)
		v, err := m.Cached(ctx, "mod_choice_get_choice_results", map[string]any{"choiceid": c["id"]})
		results, e2 = orDefault(v, err, any(map[string]any{}))
	}()
	wg.Wait()
	if err := firstErr([]error{e1, e2}); err != nil {
		return nil, err
	}
	// taken: results by option id, in first-seen order
	var takenIDs []string
	taken := map[string]map[string]any{}
	unanswered := []string{}
	for _, x := range ls(mp(results)["options"]) {
		r := mp(x)
		if truthy(r["id"]) {
			k := str(r["id"])
			if _, ok := taken[k]; !ok {
				takenIDs = append(takenIDs, k)
			}
			taken[k] = r
		} else {
			for _, u := range ls(r["userresponses"]) {
				unanswered = append(unanswered, plain(mp(u)["fullname"]))
			}
		}
	}
	var rows []map[string]any
	for _, x := range ls(mp(opts)["options"]) {
		rows = append(rows, mp(x))
	}
	closed := len(rows) == 0 // closed or not open yet: Moodle gives no options, only the reason
	if closed {
		for _, k := range takenIDs {
			r := taken[k]
			rows = append(rows, map[string]any{"id": r["id"], "text": r["text"], "maxanswers": r["maxanswer"], "disabled": true})
		}
	}
	options := []Option{}
	for _, o := range rows {
		r := taken[str(o["id"])]
		people := []string{}
		mine := truthy(o["checked"])
		for _, u := range ls(r["userresponses"]) {
			um := mp(u)
			people = append(people, plain(um["fullname"]))
			if eqJSON(um["userid"], me) {
				mine = true
			}
		}
		count, ok := o["countanswers"]
		if !ok {
			count = r["numberofuser"]
		}
		var max any
		if truthy(c["limitanswers"]) && truthy(o["maxanswers"]) {
			max = o["maxanswers"]
		}
		options = append(options, Option{ID: o["id"], Text: plain(o["text"]), Checked: mine, Disabled: truthy(o["disabled"]), Count: count, Max: max, People: people})
	}
	answered, open := false, false
	for _, o := range options {
		answered = answered || o.Checked
		open = open || !o.Disabled || o.Checked
	}
	note := ""
	if closed {
		var w []string
		for _, x := range ls(mp(opts)["warnings"]) {
			w = append(w, str(mp(x)["message"]))
		}
		note = strings.Join(w, "; ")
	}
	return &Choice{
		ID: c["id"], CMID: cmid, Name: plain(c["name"]), Intro: localHTML(str(c["intro"])), Multiple: truthy(c["allowmultiple"]),
		Answered: answered,
		// a pick can be made or changed: open, and either nothing picked yet or the teacher allows changing
		CanAnswer: !closed && (!answered || truthy(c["allowupdate"])) && open,
		Note:      note, Options: options, Unanswered: unanswered,
	}, nil
}

// eqJSON is Python == for two decoded JSON scalars.
func eqJSON(a, b any) bool {
	if fa, ok := numF(a); ok {
		fb, ok := numF(b)
		return ok && fa == fb
	}
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	sa, ok1 := a.(string)
	sb, ok2 := b.(string)
	return ok1 && ok2 && sa == sb
}

// AnswerChoice picks option ids for real.
func (m *Moodle) AnswerChoice(ctx context.Context, cmid, courseID int64, ids []int64) error {
	c, err := m.findChoice(ctx, cmid, courseID)
	if err != nil {
		return err
	}
	if len(ids) == 0 || (len(ids) > 1 && !truthy(c["allowmultiple"])) {
		return &Error{"Pick one option", "bad_request"}
	}
	defer m.DropCache()
	resp := make([]any, len(ids))
	for i, id := range ids {
		resp[i] = id
	}
	out, err := m.Call(ctx, "mod_choice_submit_choice_response", map[string]any{"choiceid": c["id"], "responses": resp})
	if err != nil {
		return err
	}
	return warnings("Choice", mp(out)["warnings"])
}

// ---- assignments ---------------------------------------------------------------------

func config(a map[string]any, plugin, name string) string {
	for _, x := range ls(a["configs"]) {
		c := mp(x)
		if str(c["subtype"]) == "assignsubmission" && str(c["plugin"]) == plugin && str(c["name"]) == name {
			return str(c["value"])
		}
	}
	return ""
}

// FindAssignment is the raw assignment for an assignment id or a cmid (byCMID says which one is tried first).
// The answer is a copy with coursename added.
func (m *Moodle) FindAssignment(ctx context.Context, ref, courseID int64, byCMID bool) (map[string]any, error) {
	params := map[string]any{}
	if courseID != 0 {
		params["courseids"] = []any{courseID}
	}
	out, err := m.Cached(ctx, "mod_assign_get_assignments", params)
	if err != nil {
		return nil, err
	}
	var found []map[string]any
	for _, cx := range ls(mp(out)["courses"]) {
		c := mp(cx)
		for _, ax := range ls(c["assignments"]) {
			a := maps.Clone(mp(ax))
			if a == nil {
				a = map[string]any{}
			}
			a["coursename"] = plain(c["fullname"])
			found = append(found, a)
		}
	}
	keys := []string{"id", "cmid"}
	if byCMID {
		keys = []string{"cmid", "id"}
	}
	for _, k := range keys {
		for _, a := range found {
			if numEq(a[k], ref) {
				return a, nil
			}
		}
	}
	return nil, &Error{"Assignment not found in your courses", "not_found"}
}

// plugins is the status, time and plugins of the user's or the team's submission.
func plugins(status map[string]any) (string, any, []any) {
	last := mp(status["lastattempt"])
	sub := mp(last["teamsubmission"])
	if !truthy(last["teamsubmission"]) {
		sub = mp(last["submission"])
	}
	t := sub["timemodified"]
	if !truthy(t) {
		t = 0
	}
	return str(sub["status"]), t, ls(sub["plugins"])
}

func pluginFiles(plugins []any, kind string) []map[string]any {
	var out []map[string]any
	for _, p := range plugins {
		pm := mp(p)
		if str(pm["type"]) != kind {
			continue
		}
		for _, area := range ls(pm["fileareas"]) {
			for _, f := range ls(mp(area)["files"]) {
				out = append(out, mp(f))
			}
		}
	}
	return out
}

func pluginText(plugins []any, kind string) string {
	for _, p := range plugins {
		pm := mp(p)
		if str(pm["type"]) == kind {
			for _, f := range ls(pm["editorfields"]) {
				if t := str(mp(f)["text"]); t != "" {
					return t
				}
			}
		}
	}
	return ""
}

type Submission struct {
	Status      string  `json:"status"`
	Grading     string  `json:"grading"`
	Modified    *string `json:"modified"`
	CanEdit     bool    `json:"canEdit"`
	NeedsSubmit bool    `json:"needsSubmit"`
	Locked      bool    `json:"locked"`
	Files       []File  `json:"files"`
	Text        string  `json:"text"`
}

type Feedback struct {
	Grade    string  `json:"grade"`
	GradedAt *string `json:"gradedAt"`
	Comments string  `json:"comments"`
	Files    []File  `json:"files"`
}

type Assignment struct {
	ID           any         `json:"id"`
	CMID         any         `json:"cmid"`
	CourseID     any         `json:"courseId"`
	Course       string      `json:"course"`
	Name         string      `json:"name"`
	URL          string      `json:"url"`
	Opens        *string     `json:"opens"`
	Due          *string     `json:"due"`
	Cutoff       *string     `json:"cutoff"`
	ExtensionDue *string     `json:"extensionDue"`
	Description  string      `json:"description"`
	Attachments  []File      `json:"attachments"`
	Files        bool        `json:"files"`
	MaxFiles     *int64      `json:"maxFiles"`
	MaxBytes     *int64      `json:"maxBytes"`
	FileTypes    string      `json:"fileTypes"`
	OnlineText   bool        `json:"onlineText"`
	SubmitButton bool        `json:"submitButton"`
	Team         bool        `json:"team"`
	Submission   *Submission `json:"submission"`
	Feedback     *Feedback   `json:"feedback"`
}

func digits(s string) (int64, bool) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// DescribeAssignment is the assignment with the own submission and the feedback.
func (m *Moodle) DescribeAssignment(ctx context.Context, a map[string]any) (*Assignment, error) {
	sv, err := m.Cached(ctx, "mod_assign_get_submission_status", map[string]any{"assignid": a["id"]})
	if err != nil {
		return nil, err
	}
	status := mp(sv)
	base := ""
	if l := m.loadLogin(); l != nil {
		base = l.URL
	}
	out := &Assignment{
		ID: a["id"], CMID: a["cmid"], CourseID: a["course"], Course: str(a["coursename"]), Name: plain(a["name"]),
		URL:   fmt.Sprintf("%s/mod/assign/view.php?id=%s", base, str(a["cmid"])),
		Opens: iso(a["allowsubmissionsfromdate"]), Due: iso(a["duedate"]), Cutoff: iso(a["cutoffdate"]),
		Description: localHTML(str(a["intro"])), Attachments: []File{},
		Files: config(a, "file", "enabled") == "1", FileTypes: config(a, "file", "filetypeslist"),
		OnlineText: config(a, "onlinetext", "enabled") == "1", SubmitButton: numEq(a["submissiondrafts"], 1), Team: numEq(a["teamsubmission"], 1),
	}
	for _, f := range ls(a["introattachments"]) {
		out.Attachments = append(out.Attachments, fileOf(mp(f)))
	}
	if n, ok := digits(config(a, "file", "maxfilesubmissions")); ok {
		out.MaxFiles = &n
	}
	if n, ok := digits(config(a, "file", "maxsubmissionsizebytes")); ok && n > 0 {
		out.MaxBytes = &n
	}
	if last := mp(status["lastattempt"]); truthy(status["lastattempt"]) {
		state, modified, plugs := plugins(status)
		shown := state
		if shown == "" || shown == "new" {
			shown = "none"
		}
		files := []File{}
		for _, f := range pluginFiles(plugs, "file") {
			files = append(files, fileOf(f))
		}
		out.Submission = &Submission{Status: shown, Grading: str(last["gradingstatus"]), Modified: iso(modified), CanEdit: truthy(last["canedit"]),
			NeedsSubmit: numEq(a["submissiondrafts"], 1) && state == "draft", Locked: truthy(last["locked"]), Files: files, Text: pluginText(plugs, "onlinetext")}
		out.ExtensionDue = iso(last["extensionduedate"])
	}
	if fb := mp(status["feedback"]); truthy(status["feedback"]) {
		var comments []string
		files := []File{}
		for _, p := range ls(fb["plugins"]) {
			for _, f := range ls(mp(p)["editorfields"]) {
				if t := str(mp(f)["text"]); htmlText(t) != "" {
					comments = append(comments, t)
				}
			}
		}
		for _, p := range ls(fb["plugins"]) {
			for _, area := range ls(mp(p)["fileareas"]) {
				for _, f := range ls(mp(area)["files"]) {
					files = append(files, fileOf(mp(f)))
				}
			}
		}
		grade := htmlText(str(fb["gradefordisplay"]))
		if grade != "" || len(comments) > 0 || len(files) > 0 {
			out.Feedback = &Feedback{Grade: grade, GradedAt: iso(fb["gradeddate"]), Comments: localHTML(strings.Join(comments, "<br>")), Files: files}
		}
	}
	return out, nil
}

// warnings fails with Moodle's warnings of a step.
func warnings(step string, w any) error {
	list := ls(w)
	if len(list) == 0 {
		return nil
	}
	parts := make([]string, 0, len(list))
	for _, x := range list {
		wm := mp(x)
		var bits []string
		for _, s := range []string{str(wm["message"]), itemStr(wm["item"])} {
			if s != "" {
				bits = append(bits, s)
			}
		}
		p := strings.Join(bits, " ")
		if c := str(wm["warningcode"]); c != "" {
			p += " (" + c + ")"
		}
		parts = append(parts, p)
	}
	return &Error{step + ": " + strings.Join(parts, "; "), "warning"}
}

// itemStr is str(w.get("item") or "").
func itemStr(v any) string {
	if !truthy(v) {
		return ""
	}
	return str(v)
}

var emptyText = regexp.MustCompile(`<[^>]*>|&nbsp;|[\s\x{1c}-\x{1f}\x{85}\p{Z}]`)

// SaveSubmission changes the own submission: adds files, removes files by name, sets the online text (nil keeps it).
//
// mod_assign_save_submission replaces the data of every enabled plugin, so what stays is sent again: the files
// already there are copied into a fresh draft area and the current online text goes along.
func (m *Moodle) SaveSubmission(ctx context.Context, a map[string]any, add []source, remove map[string]bool, replaceFiles bool, text *string) error {
	filesOn := config(a, "file", "enabled") == "1"
	textOn := config(a, "onlinetext", "enabled") == "1"
	if len(add) > 0 && !filesOn {
		return &Error{"This assignment does not take files", "bad_request"}
	}
	if text != nil && !textOn {
		return &Error{"This assignment does not take online text", "bad_request"}
	}
	sv, err := m.Call(ctx, "mod_assign_get_submission_status", map[string]any{"assignid": a["id"]})
	if err != nil {
		return err
	}
	status := mp(sv)
	last := mp(status["lastattempt"])
	if !truthy(status["lastattempt"]) || !truthy(last["canedit"]) {
		return &Error{"This submission cannot be changed (closed, locked or already submitted)", "locked"}
	}
	_, _, plugs := plugins(status)
	gone := map[string]bool{}
	for _, f := range add {
		gone[f.Name] = true
	}
	for n := range remove {
		gone[n] = true
	}
	var kept []map[string]any
	if !replaceFiles && filesOn {
		for _, f := range pluginFiles(plugs, "file") {
			if !gone[str(f["filename"])] {
				kept = append(kept, f)
			}
		}
	}
	newText := ""
	if textOn {
		if text == nil {
			newText = pluginText(plugs, "onlinetext")
		} else {
			newText = *text
		}
	}
	if len(kept) == 0 && len(add) == 0 && emptyText.ReplaceAllString(newText, "") == "" {
		// Moodle refuses to save an empty submission (couldnotsavesubmission), so removing the last file removes it
		defer m.DropCache()
		uid, err := m.userID(ctx)
		if err != nil {
			return err
		}
		out, err := m.Call(ctx, "mod_assign_remove_submission", map[string]any{"userid": uid, "assignid": a["id"]})
		if err != nil {
			return err
		}
		return warnings("Remove", mp(out)["warnings"])
	}
	plugin := map[string]any{}
	if filesOn {
		dv, err := m.Call(ctx, "core_files_get_unused_draft_itemid", nil)
		if err != nil {
			return err
		}
		draftRaw := mp(dv)["itemid"]
		draft, ok := num(draftRaw)
		if !ok {
			return &Error{"core_files_get_unused_draft_itemid: no itemid", "http"}
		}
		for _, f := range kept {
			_, _, data, err := m.Download(ctx, str(f["fileurl"]))
			if err != nil {
				return err
			}
			if _, err := m.upload(ctx, draft, source{Name: str(f["filename"]), Data: data}); err != nil {
				return err
			}
		}
		for _, f := range add {
			if _, err := m.upload(ctx, draft, f); err != nil {
				return err
			}
		}
		plugin["files_filemanager"] = draftRaw
	}
	if textOn {
		plugin["onlinetext_editor"] = map[string]any{"text": newText, "format": 1, "itemid": 0}
	}
	defer m.DropCache()
	out, err := m.Call(ctx, "mod_assign_save_submission", map[string]any{"assignmentid": a["id"], "plugindata": plugin})
	if err != nil {
		return err
	}
	return warnings("Save", out)
}

// SubmitForGrading submits a draft (accepting the submission statement).
func (m *Moodle) SubmitForGrading(ctx context.Context, a map[string]any) error {
	defer m.DropCache()
	out, err := m.Call(ctx, "mod_assign_submit_for_grading", map[string]any{"assignmentid": a["id"], "acceptsubmissionstatement": true})
	if err != nil {
		return err
	}
	return warnings("Submit", out)
}
