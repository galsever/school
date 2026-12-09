// Package app wires the areas, the MCP (mcpkit) and the website into one server.
package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/agexs-dev/agexs/mcpkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/galsever/school/server-go/internal/core"
	"github.com/galsever/school/server-go/internal/teams"
)

const version = "0.5.0"

// Instructions are the MCP server instructions (same text as the Python server).
const Instructions = "The user's school hub (HTL Spengergasse). Microsoft account: Teams chats, class teams, channel files, " +
	"assignments and Outlook mail. Reading is free; send_message, send_mail and reply_mail act as the user on the real " +
	"school account, so only send what the user asked for. WebUntis absences: absence days with the user's own reason " +
	"per day, attendance per subject and the Entschuldigung PDF they sign and send to the teacher. Dates are " +
	"YYYY-MM-DD (Europe/Vienna). A day needs a reason before it can go into a PDF. Lateness (only_late) never counts " +
	"against attendance. Moodle (moodle.spengergasse.at, tools moodle_*): start with moodle_deadlines for what is due, " +
	"moodle_courses for course ids, moodle_course_contents to find files, moodle_read_file to read them; " +
	"moodle_choice/moodle_choose for choices (votes), moodle_publication/moodle_publication_change for student file folders. " +
	"WebUntis timetable, exams and homework: tools timetable, exams, homework. Teams assignments: upload_link, then " +
	"add_assignment_file, remove_assignment_file, turn_in, undo_turn_in. School books (digi4school): books_list, " +
	"books_search (full text, printed page numbers), books_read (printed pages or a chapter). Every write (send, submit, turn in, vote, " +
	"upload, remove) changes the real school account: only on the user's word."

// originHeader carries the request origin from the HTTP layer into tool calls (req.Extra.Header).
const originHeader = "X-School-Origin"

// Options let tests point the app at fakes.
type Options struct {
	MS teams.Endpoints
	// Areas builds the other areas (absences, moodle, books) in tool order; nil = the real ones.
	Areas func(d core.Deps) ([]core.Area, error)
}

// Server is the whole app.
type Server struct {
	Handler http.Handler
	Mux     *http.ServeMux
	Kit     *mcpkit.Kit
	Tools   []core.Tool
	Teams   *teams.Area
	Deps    core.Deps
	Areas   []core.Area

	inflight atomic.Int64 // requests running (track)
}

// track counts the requests in flight, so the databases are not closed under one that outlived the
// graceful shutdown's timeout.
func (s *Server) track(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.inflight.Add(1)
		defer s.inflight.Add(-1)
		h.ServeHTTP(w, r)
	})
}

// CloseWhenIdle closes the areas once no request runs, waiting at most wait; with requests still running it
// leaves them open (the process exits anyway) and reports false.
func (s *Server) CloseWhenIdle(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for s.inflight.Load() > 0 {
		if time.Now().After(deadline) {
			s.Deps.Log.Warn("requests still running after the shutdown: databases left open", "requests", s.inflight.Load())
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.Close()
	return true
}

// Close closes the areas that hold resources (the absences and books databases).
func (s *Server) Close() {
	for _, a := range s.Areas {
		if c, ok := a.(io.Closer); ok {
			if err := c.Close(); err != nil {
				s.Deps.Log.Warn("close", "err", err)
			}
		}
	}
}

// Main runs the server on :8000 (PORT overrides); `school healthcheck` only asks /healthz of the running one.
func Main() error {
	addr := ":" + envOr("PORT", "8000")
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		return healthcheck(addr)
	}
	cfg, err := core.LoadConfig()
	if err != nil {
		return err
	}
	s, err := New(cfg, Options{MS: teams.Live})
	if err != nil {
		return err
	}
	err = mcpkit.Serve(addr, s.Handler, slog.Default()) // returns after SIGTERM and a graceful shutdown (10 s)
	s.CloseWhenIdle(10 * time.Second)                   // a request past the shutdown timeout keeps its database
	return err
}

func healthcheck(addr string) error {
	c := &http.Client{Timeout: 5 * time.Second}
	res, err := c.Get("http://127.0.0.1" + addr + "/healthz")
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("healthz: HTTP %d", res.StatusCode)
	}
	return nil
}

func envOr(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

// New builds the app on cfg.
func New(cfg *core.Config, opt Options) (*Server, error) {
	log := slog.Default()
	au := &auth{cfg: cfg}
	d := core.Deps{
		Cfg: cfg, Log: log, Signer: core.NewSigner(cfg.MCPToken),
		Uploads: &core.Uploads{Dir: cfg.Path("moodle-uploads")}, Guard: au.guard,
	}
	t := teams.New(d, opt.MS)
	areas := []core.Area{t}
	build := opt.Areas
	if build == nil {
		build = realAreas
	}
	more, err := build(d)
	if err != nil {
		return nil, err
	}
	areas = append(areas, more...)

	kit, err := newKit(cfg)
	if err != nil {
		return nil, err
	}
	var tools []core.Tool
	for _, a := range areas {
		tools = append(tools, a.Tools()...)
	}
	order := map[string]int{}
	for i, tl := range tools {
		addTool(kit, tl, log)
		order[tl.Name] = i
	}
	kit.Server.AddReceivingMiddleware(toolOrder(order))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		core.WriteJSON(w, 200, map[string]bool{"ok": true})
	})
	au.routes(mux)
	for _, a := range areas {
		a.Routes(mux)
	}
	inner := http.NewServeMux()
	kit.Mount(inner)
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return kit.Server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	mux.Handle("/api/mcp", mcpEndpoint(kit, sdk, order))
	mux.Handle("/.well-known/oauth-protected-resource/", inner)
	mux.Handle("/.well-known/oauth-protected-resource", inner)
	mux.Handle("/", spa(cfg.WebDir))

	s := &Server{Mux: mux, Kit: kit, Tools: tools, Teams: t, Deps: d, Areas: areas}
	s.Handler = s.track(canonical(cfg, mux))
	return s, nil
}

// newKit is mcpkit on /api/mcp: Pocket ID tokens for this resource, plus the old MCP token (calbot) as legacy token.
func newKit(cfg *core.Config) (*mcpkit.Kit, error) {
	kc := mcpkit.FromEnv("school", version)
	if _, ok := os.LookupEnv("MCPKIT_RESOURCE"); !ok {
		kc.Resource = "https://school.galsever.com/api/mcp"
	}
	if _, ok := os.LookupEnv("MCPKIT_ISSUER"); !ok {
		kc.Issuer = "https://auth.srino.net"
	}
	if g, ok := os.LookupEnv("MCPKIT_GROUPS"); !ok {
		kc.Groups = []string{"personal"}
	} else if len(kc.Groups) == 0 {
		// set but naming no group ("" or ","): refused instead of letting every signed-in user in
		return nil, fmt.Errorf("MCPKIT_GROUPS is set but names no group: %q", g)
	}
	kc.LegacyTokens["mcp-token"] = cfg.MCPToken
	kc.Instructions = Instructions
	kc.Stateless = true
	kc.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return mcpkit.New(kc)
}

// annotations are only readOnlyHint, like Python: a tool that writes stays destructive by the MCP default.
// (go-sdk also always sends idempotentHint false, which is the default too.)
func annotations(k core.Kind) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: k == core.Read}
}

// Schema is the input schema of a tool as the Python server sent it.
func Schema(tl core.Tool) json.RawMessage {
	props := tl.Properties
	if props == "" {
		props = "{}"
	}
	req, _ := json.Marshal(tl.Required)
	if tl.Required == nil {
		req = []byte("[]")
	}
	return json.RawMessage(`{"type": "object", "properties": ` + props + `, "required": ` + string(req) + `}`)
}

func addTool(kit *mcpkit.Kit, tl core.Tool, log *slog.Logger) {
	var props map[string]json.RawMessage
	if err := json.Unmarshal(Schema(tl), &struct {
		P *map[string]json.RawMessage `json:"properties"`
	}{&props}); err != nil {
		panic(fmt.Sprintf("tool %s: bad properties: %v", tl.Name, err))
	}
	kit.Server.AddTool(&mcp.Tool{Name: tl.Name, Description: tl.Description, InputSchema: Schema(tl), Annotations: annotations(tl.Kind)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if req.Extra != nil && req.Extra.Header != nil {
				ctx = core.WithOrigin(ctx, req.Extra.Header.Get(originHeader))
			}
			out, err := Call(ctx, tl, props, req.Params.Arguments)
			if err != nil {
				var te core.ToolError
				if !asTool(err, &te) {
					log.Warn("tool failed", "tool", tl.Name, "err", err)
				}
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: core.ToolText(err)}}}, nil
			}
			res := &mcp.CallToolResult{Content: []mcp.Content{}}
			for _, c := range out {
				if c.Type == "image" {
					data, _ := base64.StdEncoding.DecodeString(c.Data)
					res.Content = append(res.Content, &mcp.ImageContent{Data: data, MIMEType: c.MimeType})
				} else {
					res.Content = append(res.Content, &mcp.TextContent{Text: c.Text})
				}
			}
			return res, nil
		})
}

// Call runs a tool like the Python dispatcher: only known keys are passed on, a missing required one is a bad argument.
func Call(ctx context.Context, tl core.Tool, props map[string]json.RawMessage, raw json.RawMessage) ([]core.Content, error) {
	args := core.Args{}
	if len(raw) > 0 && string(raw) != "null" {
		var all map[string]any
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		if err := dec.Decode(&all); err != nil {
			return nil, &core.BadArgs{Msg: "arguments must be an object"}
		}
		for k, v := range all {
			if _, ok := props[k]; ok {
				args[k] = v
			}
		}
	}
	var gone []string
	for _, r := range tl.Required {
		if _, ok := args[r]; !ok {
			gone = append(gone, "'"+r+"'")
		}
	}
	if len(gone) > 0 {
		return nil, &core.BadArgs{Msg: missingText(tl.Name, gone)}
	}
	return tl.Handler(ctx, args)
}

// pyFuncs are the Python function names behind tools whose name differs (for the TypeError text).
var pyFuncs = map[string]string{
	"set_reason": "set_reason_tool", "moodle_course_contents": "course_contents_tool", "moodle_read_file": "read_file_tool",
	"moodle_upload_link": "upload_link_tool", "upload_link": "upload_link_tool", "moodle_choice": "choice_tool",
	"moodle_choose": "choose_tool", "moodle_publication": "publication_tool", "moodle_publication_change": "publication_change_tool",
	"moodle_submit_assignment": "submit_assignment_tool", "books_search": "search_tool", "books_read": "read_tool",
}

// missingText is Python's TypeError for missing positional arguments, e.g.
// "send_mail() missing 2 required positional arguments: 'subject' and 'text'".
func missingText(tool string, gone []string) string {
	fn := tool
	if f, ok := pyFuncs[tool]; ok {
		fn = f
	}
	var list string
	switch len(gone) {
	case 1:
		return fmt.Sprintf("%s() missing 1 required positional argument: %s", fn, gone[0])
	case 2:
		list = gone[0] + " and " + gone[1]
	default:
		list = strings.Join(gone[:len(gone)-1], ", ") + ", and " + gone[len(gone)-1]
	}
	return fmt.Sprintf("%s() missing %d required positional arguments: %s", fn, len(gone), list)
}

func asTool(err error, te *core.ToolError) bool {
	for e := err; e != nil; {
		if t, ok := e.(core.ToolError); ok {
			*te = t
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

// canonical sends pages opened on an old host name to CANONICAL_HOST; API and MCP calls are answered on any name.
func canonical(cfg *core.Config, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Header.Get("X-Forwarded-Host")
		if host == "" {
			host = r.Host
		}
		host, _, _ = strings.Cut(host, ":")
		p := r.URL.EscapedPath()
		if cfg.CanonicalHost != "" && strings.HasSuffix(host, ".galsever.com") && host != cfg.CanonicalHost && r.Method == "GET" &&
			!strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/oauth2/") && p != "/healthz" {
			q := ""
			if r.URL.RawQuery != "" {
				q = "?" + r.URL.RawQuery
			}
			w.Header().Set("Location", "https://"+cfg.CanonicalHost+p+q)
			w.WriteHeader(http.StatusPermanentRedirect)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// spa serves web/dist: files as they are (assets cached for good), every other page path gets index.html.
func spa(dir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if r.Method != "GET" && r.Method != "HEAD" {
			// the Python catch-all page route only takes GET
			w.Header().Set("Allow", "GET")
			core.WriteJSON(w, 405, map[string]string{"detail": "Method Not Allowed"})
			return
		}
		if strings.HasPrefix(p, "api/") {
			core.WriteJSON(w, 404, core.O{{K: "error", V: "not_found"}, {K: "detail", V: "Not found"}})
			return
		}
		root, _ := filepath.Abs(dir)
		if p != "" {
			target := filepath.Join(root, filepath.FromSlash(p))
			if st, err := os.Stat(target); err == nil && st.Mode().IsRegular() && strings.HasPrefix(target, root+string(filepath.Separator)) {
				cc := "no-cache"
				if strings.HasPrefix(p, "assets/") {
					cc = "public, max-age=31536000, immutable"
				}
				serveFile(w, r, target, cc)
				return
			}
		}
		index := filepath.Join(root, "index.html")
		if _, err := os.Stat(index); err != nil {
			core.WriteJSON(w, 503, core.O{{K: "error", V: "no_frontend"}, {K: "detail", V: "Website not built"}})
			return
		}
		serveFile(w, r, index, "no-cache")
	})
}

func serveFile(w http.ResponseWriter, r *http.Request, path, cacheControl string) {
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, filepath.Base(path), st.ModTime(), f)
}
