package teams

import (
	"encoding/base64"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/galsever/school/server-go/internal/core"
	"github.com/galsever/school/server-go/internal/prefs"
)

// Area is Microsoft: account, chats, teams, files, assignments and mail.
type Area struct {
	C *Client
	d core.Deps
}

func New(d core.Deps, ep Endpoints) *Area {
	s := NewSession(d.Cfg.Path("tokens.json"), ep, d.Log)
	return &Area{C: NewClient(s, prefs.New(d.Cfg.Path("prefs.json")), d.Log), d: d}
}

const maxAssignmentUpload = 250 * 1024 * 1024

// MediaCSP is the sandbox policy of proxied Teams images (like the book pages).
const MediaCSP = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; sandbox"

func badID() error { return core.Errf(400, "bad_id", "Bad id") }

// Disposition is Starlette's header for a file answer.
func Disposition(inline bool, name string) string {
	d := "attachment"
	if inline {
		d = "inline"
	}
	return d + "; filename*=UTF-8''" + core.Quote(name, "/")
}

// MediaType adds Starlette's charset to text types.
func MediaType(t string) string {
	if strings.HasPrefix(t, "text/") && !strings.Contains(t, "charset") {
		return t + "; charset=utf-8"
	}
	return t
}

func (a *Area) Routes(mux *http.ServeMux) {
	c := a.C
	g := func(pattern string, h http.Handler) { mux.Handle(pattern, a.d.Guard(h)) }
	j := core.JSONH

	g("GET /api/ms/status", j(func(r *http.Request) (any, error) {
		if !c.S.Connected() {
			return map[string]any{"connected": false, "device": c.S.Device()}, nil
		}
		me, err := c.Me(r.Context())
		if err != nil {
			return nil, err
		}
		return map[string]any{"connected": true, "me": me}, nil
	}))
	g("POST /api/ms/device", j(func(r *http.Request) (any, error) { return c.S.StartDeviceLogin(r.Context()) }))
	g("GET /api/ms/device", j(func(r *http.Request) (any, error) {
		if d := c.S.Device(); d != nil {
			return d, nil
		}
		return map[string]any{"state": "none"}, nil
	}))
	g("POST /api/ms/logout", j(func(r *http.Request) (any, error) { c.S.Logout(); return nil, nil }))

	// chats
	g("GET /api/chats", j(func(r *http.Request) (any, error) { return c.Chats(r.Context()) }))
	g("GET /api/chats/{conv}/messages", j(func(r *http.Request) (any, error) {
		return c.Messages(r.Context(), r.PathValue("conv"), r.URL.Query().Get("cursor"))
	}))
	g("POST /api/chats/{conv}/messages", j(func(r *http.Request) (any, error) {
		p, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		text := strings.TrimSpace(core.Args(p).Str("text"))
		if text == "" || len([]rune(text)) > 28000 {
			return nil, core.Errf(400, "bad_text", "Empty or too long")
		}
		return c.Send(r.Context(), r.PathValue("conv"), text)
	}))
	g("POST /api/chats/{conv}/read", j(func(r *http.Request) (any, error) {
		p, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		mid := core.Args(p).Str("messageId")
		if !isDigits(mid) {
			return nil, core.Errf(400, "bad_id", "messageId")
		}
		return nil, c.MarkRead(r.Context(), r.PathValue("conv"), mid)
	}))
	g("GET /api/media", core.H(func(w http.ResponseWriter, r *http.Request) error {
		u, err := core.Query(r, "url")
		if err != nil {
			return err
		}
		if !MediaAllowed(u) {
			return core.Errf(400, "bad_url", "Not a Teams media URL")
		}
		body, ct, err := c.Media(r.Context(), u)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=86400")
		// an SVG opened directly must not run scripts on our origin (as <img> it still shows)
		w.Header().Set("Content-Security-Policy", MediaCSP)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
		return nil
	}))

	// teams, files, assignments
	g("GET /api/teams", j(func(r *http.Request) (any, error) { return c.Teams(r.Context()) }))
	g("PUT /api/prefs/{id}", j(func(r *http.Request) (any, error) {
		id := r.PathValue("id")
		p, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		if !prefs.ID.MatchString(id) {
			return nil, badID()
		}
		ch := map[string]any{}
		for _, k := range []string{"name", "hidden"} {
			if v, ok := p[k]; ok {
				ch[k] = v
			}
		}
		return nil, c.Prefs.Update(id, ch)
	}))
	g("GET /api/teams/{team}/channels/{channel}/files", j(func(r *http.Request) (any, error) {
		return c.ChannelFolder(r.Context(), r.PathValue("team"), r.PathValue("channel"))
	}))
	g("GET /api/drives/{drive}/items/{item}/children", j(func(r *http.Request) (any, error) {
		if !DriveID.MatchString(r.PathValue("drive")) || !DriveID.MatchString(r.PathValue("item")) {
			return nil, badID()
		}
		items, err := c.Folder(r.Context(), r.PathValue("drive"), r.PathValue("item"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items}, nil
	}))
	g("GET /api/drives/{drive}/items/{item}/view", core.H(func(w http.ResponseWriter, r *http.Request) error {
		download, err := core.QueryBool(r, "download")
		if err != nil {
			return err
		}
		if !DriveID.MatchString(r.PathValue("drive")) || !DriveID.MatchString(r.PathValue("item")) {
			return badID()
		}
		name, mime, inline, body, err := c.FileStream(r.Context(), r.PathValue("drive"), r.PathValue("item"))
		if err != nil {
			return err
		}
		defer body.Close()
		h := w.Header()
		h.Set("Content-Type", MediaType(mime))
		h.Set("Content-Disposition", Disposition(inline && !download, name))
		h.Set("Cache-Control", "private, max-age=300")
		h.Set("X-Content-Type-Options", "nosniff")
		_, _ = io.Copy(w, body)
		return nil
	}))
	g("GET /api/assignments", j(func(r *http.Request) (any, error) { return c.Assignments(r.Context()) }))
	g("GET /api/assignments/{class}/{aid}", j(func(r *http.Request) (any, error) {
		return c.Assignment(r.Context(), r.PathValue("class"), r.PathValue("aid"))
	}))
	g("POST /api/assignments/{class}/{aid}/files", j(func(r *http.Request) (any, error) {
		name, err := core.Query(r, "name")
		if err != nil {
			return nil, err
		}
		size, _ := strconv.ParseInt(r.Header.Get("Content-Length"), 10, 64)
		name = core.Clip(strings.NewReplacer("/", "_", "\\", "_").Replace(strings.TrimSpace(name)), 200)
		if name == "" || size <= 0 || size > maxAssignmentUpload {
			return nil, core.Errf(400, "bad_file", "Empty, too big or no name")
		}
		return c.Upload(r.Context(), r.PathValue("class"), r.PathValue("aid"), name, size, r.Body)
	}))
	g("DELETE /api/assignments/{class}/{aid}/files/{rid}", j(func(r *http.Request) (any, error) {
		return nil, c.RemoveFile(r.Context(), r.PathValue("class"), r.PathValue("aid"), r.PathValue("rid"))
	}))
	g("POST /api/assignments/{class}/{aid}/turn-in", j(func(r *http.Request) (any, error) {
		return nil, c.TurnIn(r.Context(), r.PathValue("class"), r.PathValue("aid"), false)
	}))
	g("POST /api/assignments/{class}/{aid}/undo-turn-in", j(func(r *http.Request) (any, error) {
		return nil, c.TurnIn(r.Context(), r.PathValue("class"), r.PathValue("aid"), true)
	}))
	g("GET /api/files/open", core.H(func(w http.ResponseWriter, r *http.Request) error {
		u, err := core.Query(r, "url")
		if err != nil {
			return err
		}
		if !strings.HasPrefix(u, c.S.EP.Graph+"/drives/") {
			return core.Errf(400, "bad_url", "Not a drive item")
		}
		to, err := c.FileWebURL(r.Context(), u)
		if err != nil {
			return err
		}
		http.Redirect(w, r, to, http.StatusFound)
		return nil
	}))

	// mail
	g("GET /api/mail", j(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		unread, err := core.QueryBool(r, "unread")
		if err != nil {
			return nil, err
		}
		folder := "inbox"
		if q.Has("folder") {
			folder = q.Get("folder")
		}
		return c.ListMail(r.Context(), folder, q.Get("cursor"), unread, strings.TrimSpace(q.Get("q")))
	}))
	g("GET /api/mail/unread", j(func(r *http.Request) (any, error) {
		n, err := c.UnreadCount(r.Context())
		if err != nil {
			return nil, err
		}
		return map[string]int{"count": n}, nil
	}))
	g("GET /api/mail/people", j(func(r *http.Request) (any, error) {
		q, err := core.Query(r, "q")
		if err != nil {
			return nil, err
		}
		if len([]rune(strings.TrimSpace(q))) < 2 {
			return []Addr{}, nil
		}
		return c.SearchPeople(r.Context(), q)
	}))
	g("POST /api/mail/compose", j(func(r *http.Request) (any, error) {
		p, err := core.ReadBody(r)
		if err != nil {
			return nil, err
		}
		args := core.Args(p)
		mode := "new"
		if core.Args(p).Bool("mode") {
			mode = args.Str("mode")
		}
		mid := ""
		if args.Bool("id") {
			mid = args.Str("id")
			if !ValidMailID(mid) {
				return nil, badID()
			}
		}
		to, cc := core.StrList(args.List("to")), core.StrList(args.List("cc"))
		htmlText := strings.TrimSpace(args.Str("html"))
		files := []OutFile{}
		for _, x := range args.List("files") {
			f, ok := x.(map[string]any)
			if !ok {
				return nil, core.Errf(400, "bad_file", "Bad attachment")
			}
			fa := core.Args(f)
			_, hasName := f["name"]
			ds, isStr := f["data"].(string)
			data, err := base64.StdEncoding.DecodeString(ds)
			if !hasName || !isStr || err != nil {
				return nil, core.Errf(400, "bad_file", "Bad attachment")
			}
			name := core.Clip(fa.Str("name"), 200)
			if name == "" {
				name = "file"
			}
			typ := "application/octet-stream"
			if fa.Bool("type") {
				typ = fa.Str("type")
			}
			files = append(files, OutFile{Name: name, Type: typ, Data: data})
		}
		if len(to) == 0 || (htmlText == "" && len(files) == 0 && mode != "forward") {
			return nil, core.Errf(400, "bad_mail", "Recipient and text needed")
		}
		return nil, c.Compose(r.Context(), mode, mid, to, cc, core.Clip(args.Str("subject"), 300), htmlText, files)
	}))
	g("GET /api/mail/{mid}", j(func(r *http.Request) (any, error) {
		if !ValidMailID(r.PathValue("mid")) {
			return nil, badID()
		}
		return c.GetMail(r.Context(), r.PathValue("mid"), true)
	}))
	g("GET /api/mail/{mid}/thread", j(func(r *http.Request) (any, error) {
		if !ValidMailID(r.PathValue("mid")) {
			return nil, badID()
		}
		return c.Thread(r.Context(), r.PathValue("mid"), true)
	}))
	g("GET /api/mail/{mid}/attachments/{aid}/parts/{n}", core.H(func(w http.ResponseWriter, r *http.Request) error {
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil {
			return core.Errf(400, "bad_request", "n: Input should be a valid integer, unable to parse string as an integer")
		}
		download, err := core.QueryBool(r, "download")
		if err != nil {
			return err
		}
		mid, aid := r.PathValue("mid"), r.PathValue("aid")
		if !ValidMailID(mid) || !ValidMailID(aid) {
			return badID()
		}
		parts, err := c.SignedParts(r.Context(), mid, aid)
		if err != nil {
			return err
		}
		if n < 0 || n >= len(parts) {
			return core.Errf(404, "not_found", "No such part")
		}
		name := parts[n].Name
		if name == "" {
			name = "file"
		}
		mailFile(w, parts[n].Data, parts[n].Type, name, download)
		return nil
	}))
	g("GET /api/mail/{mid}/attachments/{aid}", core.H(func(w http.ResponseWriter, r *http.Request) error {
		download, err := core.QueryBool(r, "download")
		if err != nil {
			return err
		}
		mid, aid := r.PathValue("mid"), r.PathValue("aid")
		if !ValidMailID(mid) || !ValidMailID(aid) {
			return badID()
		}
		data, ct, name, err := c.Attachment(r.Context(), mid, aid)
		if err != nil {
			return err
		}
		mailFile(w, data, ct, name, download)
		return nil
	}))
}

func mailFile(w http.ResponseWriter, data []byte, ct, name string, download bool) {
	inline := (strings.HasPrefix(ct, "image/") || strings.HasPrefix(ct, "application/pdf") || strings.HasPrefix(ct, "text/plain")) && !strings.Contains(ct, "svg") && !download
	h := w.Header()
	h.Set("Content-Type", MediaType(ct))
	h.Set("Content-Disposition", Disposition(inline, name))
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}
