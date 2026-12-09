package moodle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// ---- uploads waiting for a submission ---------------------------------------------------

// take is _take: the finished uploads of ids as sources (BadArgs for an unknown one).
func (m *Moodle) take(ids []string) ([]core.Upload, []source, error) {
	taken, err := m.d.Uploads.Take(ids)
	if err != nil {
		return nil, nil, err
	}
	src := make([]source, len(taken))
	for i, t := range taken {
		src[i] = source{Name: t.Name, Path: t.Path}
	}
	return taken, src, nil
}

// save is moodle_api._save: checks the size limit, saves, drops the uploads.
func (m *Moodle) save(ctx context.Context, a map[string]any, uploadIDs []string, remove map[string]bool, replaceFiles bool, text *string) error {
	taken, src, err := m.take(uploadIDs)
	if err != nil {
		return err
	}
	limit := int64(0)
	if s := config(a, "file", "maxsubmissionsizebytes"); s != "" {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return &core.BadArgs{Msg: fmt.Sprintf("invalid literal for int() with base 10: %s", pyRepr(s))}
		}
		limit = n
	}
	for _, s := range src {
		if limit != 0 && s.size() > limit {
			return &core.BadArgs{Msg: fmt.Sprintf("%s is larger than the %d MB this assignment allows per file", s.Name, limit>>20)}
		}
	}
	if err := m.SaveSubmission(ctx, a, src, remove, replaceFiles, text); err != nil {
		return err
	}
	m.d.Uploads.Drop(taken)
	return nil
}

// ---- website -------------------------------------------------------------------------

func pathInt(r *http.Request, name string) (int64, error) {
	n, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil {
		return 0, core.Errf(400, "bad_request", name+": Input should be a valid integer, unable to parse string as an integer")
	}
	return n, nil
}

// logged logs Moodle errors like main.py's handler (never with a file address).
func (m *Moodle) logged(r *http.Request, err error) error {
	var e *Error
	if errors.As(err, &e) && !e.NotConnected() {
		m.log.Warn(fmt.Sprintf("moodle %s %s: %s", r.URL.Path, e.Code, e.Msg))
	}
	return err
}

func (m *Moodle) jsonRoute(f func(r *http.Request) (any, error)) http.Handler {
	return m.d.Guard(core.JSONH(func(r *http.Request) (any, error) {
		v, err := f(r)
		if err != nil {
			return nil, m.logged(r, err)
		}
		return v, nil
	}))
}

func (m *Moodle) streamRoute(guard bool, f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
	h := core.H(func(w http.ResponseWriter, r *http.Request) error {
		if err := f(w, r); err != nil {
			return m.logged(r, err)
		}
		return nil
	})
	if guard {
		return m.d.Guard(h)
	}
	return h
}

var inline = []string{"application/pdf", "image/png", "image/jpeg", "image/gif", "image/webp", "text/plain", "audio/", "video/"}

// stream is _stream: inline for PDFs, images, text and media unless download.
func stream(w http.ResponseWriter, s *Stream, download bool) {
	defer s.Body.Close()
	disp := "attachment"
	if !download {
		for _, p := range inline {
			if strings.HasPrefix(s.Mime, p) {
				disp = "inline"
				break
			}
		}
	}
	h := w.Header()
	ct := s.Mime
	if strings.HasPrefix(ct, "text/") && !strings.Contains(ct, "charset=") {
		ct += "; charset=utf-8"
	}
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", disp+"; filename*=UTF-8''"+core.Quote(s.Name, "/"))
	h.Set("Cache-Control", "private, max-age=300")
	h.Set("X-Content-Type-Options", "nosniff")
	if s.Size != nil {
		h.Set("Content-Length", strconv.FormatInt(*s.Size, 10))
	}
	w.WriteHeader(200)
	_, _ = io.Copy(w, s.Body)
}

// Routes registers /api/moodle (app login) and the signed MCP links (no login).
func (m *Moodle) Routes(mux *http.ServeMux) {
	mux.Handle("GET /api/moodle", m.jsonRoute(func(r *http.Request) (any, error) { return m.Home(r.Context()) }))
	mux.Handle("POST /api/moodle/refresh", m.jsonRoute(func(r *http.Request) (any, error) {
		m.DropCache() // the reload button: the next reads ask Moodle again
		return nil, nil
	}))
	mux.Handle("GET /api/moodle/courses/{course_id}", m.jsonRoute(func(r *http.Request) (any, error) {
		id, err := pathInt(r, "course_id")
		if err != nil {
			return nil, err
		}
		return m.Course(r.Context(), id)
	}))
	mux.Handle("GET /api/moodle/courses/{course_id}/grades", m.jsonRoute(func(r *http.Request) (any, error) {
		id, err := pathInt(r, "course_id")
		if err != nil {
			return nil, err
		}
		return m.GradeItems(r.Context(), id)
	}))
	mux.Handle("GET /api/moodle/assignments/{cmid}", m.jsonRoute(func(r *http.Request) (any, error) {
		a, err := m.assignmentOf(r)
		if err != nil {
			return nil, err
		}
		return m.DescribeAssignment(r.Context(), a)
	}))
	mux.Handle("GET /api/moodle/publications/{cmid}", m.jsonRoute(func(r *http.Request) (any, error) {
		cmid, err := pathInt(r, "cmid")
		if err != nil {
			return nil, err
		}
		return m.Publication(r.Context(), cmid)
	}))
	mux.Handle("POST /api/moodle/publications/{cmid}", m.jsonRoute(func(r *http.Request) (any, error) {
		// {add: [upload ids], remove: [file names]} on the own files (visible to everyone)
		cmid, err := pathInt(r, "cmid")
		if err != nil {
			return nil, err
		}
		body, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		taken, src, err := m.take(listArg(body["add"]))
		if err != nil {
			return nil, err
		}
		if err := m.ChangePublication(r.Context(), cmid, src, setOf(listArg(body["remove"]))); err != nil {
			return nil, err
		}
		m.d.Uploads.Drop(taken)
		return m.Publication(r.Context(), cmid)
	}))
	mux.Handle("GET /api/moodle/publications/{cmid}/zip", m.streamRoute(true, func(w http.ResponseWriter, r *http.Request) error {
		cmid, err := pathInt(r, "cmid")
		if err != nil {
			return err
		}
		s, err := m.PublicationZip(r.Context(), cmid)
		if err != nil {
			return err
		}
		stream(w, s, true)
		return nil
	}))
	mux.Handle("GET /api/moodle/publications/{cmid}/files/{file_id}", m.streamRoute(true, func(w http.ResponseWriter, r *http.Request) error {
		cmid, err := pathInt(r, "cmid")
		if err != nil {
			return err
		}
		fid, err := pathInt(r, "file_id")
		if err != nil {
			return err
		}
		download, err := core.QueryBool(r, "download")
		if err != nil {
			return err
		}
		s, err := m.PublicationFile(r.Context(), cmid, fid)
		if err != nil {
			return err
		}
		stream(w, s, download)
		return nil
	}))
	mux.Handle("GET /api/moodle/choices/{cmid}", m.jsonRoute(func(r *http.Request) (any, error) {
		cmid, course, err := cmidCourse(r)
		if err != nil {
			return nil, err
		}
		return m.Choice(r.Context(), cmid, course)
	}))
	mux.Handle("POST /api/moodle/choices/{cmid}", m.jsonRoute(func(r *http.Request) (any, error) {
		// {options: [option ids]}: picks them for real; answers the choice as it is afterwards
		cmid, course, err := cmidCourse(r)
		if err != nil {
			return nil, err
		}
		body, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		var ids []int64
		if truthy(body["options"]) {
			list, ok := body["options"].([]any)
			if !ok {
				return nil, core.Errf(400, "bad_request", "Bad option")
			}
			for _, x := range list {
				n, err := pyInt(x)
				if err != nil {
					return nil, core.Errf(400, "bad_request", "Bad option")
				}
				ids = append(ids, n)
			}
		}
		if err := m.AnswerChoice(r.Context(), cmid, course, ids); err != nil {
			return nil, err
		}
		return m.Choice(r.Context(), cmid, course)
	}))
	mux.Handle("POST /api/moodle/uploads", m.jsonRoute(func(r *http.Request) (any, error) {
		// raw file body, name in the query; the file waits (an hour at most) until a submission takes it
		name, err := core.Query(r, "name")
		if err != nil {
			return nil, err
		}
		id, err := m.d.Uploads.New(name)
		if err != nil {
			var ba *core.BadArgs
			if errors.As(err, &ba) {
				return nil, core.Errf(400, "bad_file", ba.Msg)
			}
			return nil, err
		}
		size, err := m.d.Uploads.Store(id, r)
		if err != nil {
			return nil, err
		}
		return core.O{{K: "id", V: id}, {K: "size", V: size}}, nil
	}))
	mux.Handle("POST /api/moodle/assignments/{cmid}/submission", m.jsonRoute(func(r *http.Request) (any, error) {
		// {add: [upload ids], remove: [file names], text: online text}
		a, err := m.assignmentOf(r)
		if err != nil {
			return nil, err
		}
		body, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		var text *string
		if body["text"] != nil {
			text = ptr(core.Args(body).Str("text"))
		}
		if err := m.save(r.Context(), a, listArg(body["add"]), setOf(listArg(body["remove"])), false, text); err != nil {
			return nil, err
		}
		return m.DescribeAssignment(r.Context(), a)
	}))
	mux.Handle("POST /api/moodle/assignments/{cmid}/submit", m.jsonRoute(func(r *http.Request) (any, error) {
		a, err := m.assignmentOf(r)
		if err != nil {
			return nil, err
		}
		if err := m.SubmitForGrading(r.Context(), a); err != nil {
			return nil, err
		}
		return m.DescribeAssignment(r.Context(), a)
	}))
	mux.Handle("GET /api/moodle/file", m.streamRoute(true, func(w http.ResponseWriter, r *http.Request) error {
		u, err := core.Query(r, "url")
		if err != nil {
			return err
		}
		download, err := core.QueryBool(r, "download")
		if err != nil {
			return err
		}
		s, err := m.OpenFile(r.Context(), u)
		if err != nil {
			return err
		}
		stream(w, s, download)
		return nil
	}))
	mux.Handle("GET /api/moodle/page", m.jsonRoute(func(r *http.Request) (any, error) {
		u, err := core.Query(r, "url")
		if err != nil {
			return nil, err
		}
		h, err := m.pageHTML(r.Context(), u)
		if err != nil {
			return nil, err
		}
		return core.O{{K: "html", V: h}}, nil
	}))
	mux.Handle("GET /api/moodle/login", m.jsonRoute(func(r *http.Request) (any, error) { return m.Status(), nil }))
	mux.Handle("POST /api/moodle/login", m.jsonRoute(func(r *http.Request) (any, error) {
		body, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		v := func(k string) string {
			if !truthy(body[k]) {
				return ""
			}
			return core.Args(body).Str(k)
		}
		if err := m.SetLogin(r.Context(), v("url"), v("user"), v("password")); err != nil {
			var ba *core.BadArgs
			if errors.As(err, &ba) {
				return nil, core.Errf(400, "moodle_login", ba.Msg)
			}
			return nil, err
		}
		return core.O{{K: "ok", V: true}}, nil
	}))

	// signed links of the MCP tools (curl), no app login
	mux.Handle("PUT /api/mcp/moodle-upload/{uid}", m.streamRoute(false, func(w http.ResponseWriter, r *http.Request) error {
		uid := r.PathValue("uid")
		if err := m.checkLink(r, "upload|"+uid); err != nil {
			return err
		}
		size, err := m.d.Uploads.Store(uid, r)
		if err != nil {
			return err
		}
		core.WriteJSON(w, 200, core.O{{K: "upload_id", V: uid}, {K: "size", V: size}})
		return nil
	}))
	mux.Handle("GET /api/mcp/moodle-file", m.streamRoute(false, func(w http.ResponseWriter, r *http.Request) error {
		u := r.URL.Query().Get("url")
		if err := m.checkLink(r, "file|"+u); err != nil {
			return err
		}
		s, err := m.OpenFile(r.Context(), u)
		if err != nil {
			return err
		}
		stream(w, s, true)
		return nil
	}))
}

func (m *Moodle) assignmentOf(r *http.Request) (map[string]any, error) {
	cmid, course, err := cmidCourse(r)
	if err != nil {
		return nil, err
	}
	return m.FindAssignment(r.Context(), cmid, course, true)
}

func cmidCourse(r *http.Request) (int64, int64, error) {
	cmid, err := pathInt(r, "cmid")
	if err != nil {
		return 0, 0, err
	}
	course, err := core.QueryInt(r, "course", 0)
	return cmid, course, err
}

// listArg is list(x or []) of strings (str() per item).
func listArg(v any) []string {
	l, _ := v.([]any)
	return core.StrList(l)
}

func setOf(l []string) map[string]bool {
	s := map[string]bool{}
	for _, x := range l {
		s[x] = true
	}
	return s
}

// pyInt is Python's int(x) for a JSON value.
func pyInt(v any) (int64, error) {
	n, err := core.Args{"x": v}.Int("x", 0)
	if v == nil {
		return 0, &core.BadArgs{Msg: "int() argument must be a string, a bytes-like object or a real number, not 'NoneType'"}
	}
	return int64(n), err
}

// ---- signed links ----------------------------------------------------------------------

func (m *Moodle) sign(what string, exp int64) string {
	return m.d.Signer.Sign(fmt.Sprintf("moodle|%s|%d", what, exp))
}

// link is a signed 15 min link on the origin of the MCP request.
func (m *Moodle) link(origin, path, what string, query ...[2]string) string {
	exp := time.Now().Unix() + linkSeconds
	extra := ""
	for _, kv := range query {
		extra += kv[0] + "=" + core.Quote(kv[1], "") + "&"
	}
	return fmt.Sprintf("%s%s?%sexp=%d&sig=%s", origin, path, extra, exp, m.sign(what, exp))
}

func (m *Moodle) checkLink(r *http.Request, what string) error {
	exp, err := core.QueryInt(r, "exp", 0)
	if err != nil {
		return err
	}
	if !m.d.Signer.Check(fmt.Sprintf("moodle|%s|%d", what, exp), exp, r.URL.Query().Get("sig")) {
		return core.Errf(403, "forbidden", "Link invalid or expired")
	}
	return nil
}
