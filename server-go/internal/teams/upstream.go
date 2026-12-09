// Package teams is the Microsoft side of the hub: device login and tokens (ms.go), the chat service, Graph and
// Assignments calls mapped to the API shapes (upstream.go), school mail (mail.go), their routes and MCP tools.
package teams

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
	"github.com/galsever/school/server-go/internal/prefs"
)

// Upstream is an error Microsoft answered (400/404 are passed on, the rest is 502).
type Upstream struct {
	Status int
	Detail string
}

func (e *Upstream) Error() string { return e.Detail }
func (e *Upstream) HTTPStatus() (int, string, string) {
	st := 502
	if e.Status == 400 || e.Status == 404 {
		st = e.Status
	}
	return st, "upstream", core.Clip(e.Detail, 300)
}
func (e *Upstream) ToolText() string {
	return fmt.Sprintf("Microsoft error %d: %s", e.Status, e.Detail)
}

// Client is the Microsoft account: chat service, Graph, Assignments.
type Client struct {
	S      *Session
	Prefs  *prefs.Store
	Log    *slog.Logger
	stream *http.Client // downloads without a total timeout

	mu    sync.Mutex
	names map[string]string
	me    *Me
	teams *teamsCache

	signedMu sync.Mutex
	signed   map[[2]string]signedEntry
	skipMu   sync.Mutex
	skip     []string
}

type teamsCache struct {
	at   time.Time
	list []rawTeam
}

func NewClient(s *Session, p *prefs.Store, log *slog.Logger) *Client {
	return &Client{S: s, Prefs: p, Log: log, stream: &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 120 * time.Second, Proxy: http.ProxyFromEnvironment}},
		names: map[string]string{}, signed: map[[2]string]signedEntry{}}
}

// check turns an error answer into Upstream (Graph's error shape: the message, not the JSON).
func check(res *http.Response, body []byte) error {
	if res.StatusCode < 400 {
		return nil
	}
	detail := core.Clip(string(body), 300)
	var e struct {
		Error struct {
			Message any `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Message != nil {
		detail = core.Clip(pyStr(e.Error.Message), 300)
	}
	return &Upstream{Status: res.StatusCode, Detail: detail}
}

// do sends a request and reads the whole answer; an error answer is an Upstream.
func (c *Client) do(req *http.Request) ([]byte, *http.Response, error) {
	res, err := c.S.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, nil, err
	}
	return body, res, check(res, body)
}

// newReq builds a request; a URL that does not parse (a cursor with a control character) is a 400 Upstream.
func newReq(ctx context.Context, method, u string, payload any) (*http.Request, error) {
	var rd io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	// httpx encodes spaces; Graph answers 400 to a raw one
	req, err := http.NewRequestWithContext(ctx, method, strings.ReplaceAll(u, " ", "%20"), rd)
	if err != nil {
		return nil, &Upstream{400, "bad url"}
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// sameBase reports whether u lies on base: same scheme, host and port, and a path under base's path.
func sameBase(u, base string) bool {
	pu, err := url.Parse(u)
	if err != nil {
		return false
	}
	pb, err := url.Parse(base)
	if err != nil {
		return false
	}
	if pu.User != nil || !strings.EqualFold(pu.Scheme, pb.Scheme) || !strings.EqualFold(pu.Host, pb.Host) {
		return false
	}
	bp := strings.TrimSuffix(pb.EscapedPath(), "/")
	up := pu.EscapedPath()
	if up != bp && !strings.HasPrefix(up, bp+"/") {
		return false
	}
	// no dot segments that could climb out of base's path
	for _, seg := range strings.Split(up, "/") {
		if s, _ := url.PathUnescape(seg); s == ".." || s == "." {
			return false
		}
	}
	return true
}

// chat calls the chat service (path relative to its regional base, or a full URL on it).
func (c *Client) chat(ctx context.Context, method, path string, payload any) (M, error) {
	tok, base, err := c.S.Skype(ctx)
	if err != nil {
		return nil, err
	}
	u := path
	if !strings.HasPrefix(path, "https://") {
		u = base + path
	}
	if !sameBase(u, base) {
		return nil, &Upstream{400, "foreign url"}
	}
	req, err := newReq(ctx, method, u, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authentication", "skypetoken="+tok)
	body, _, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return M{}, nil
	}
	m, err := decode(body)
	if err != nil {
		return M{}, nil
	}
	return m, nil
}

// graph GETs a Graph (or Assignments) path.
func (c *Client) graph(ctx context.Context, path, base string) (M, error) {
	if base == "" {
		base = c.S.EP.Graph
	}
	tok, err := c.S.Token(ctx, Graph)
	if err != nil {
		return nil, err
	}
	req, err := newReq(ctx, "GET", base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	body, _, err := c.do(req)
	if err != nil {
		return nil, err
	}
	return decode(body)
}

// edu calls the Assignments backend.
func (c *Client) edu(ctx context.Context, method, path string, payload any) (M, error) {
	tok, err := c.S.Token(ctx, Graph)
	if err != nil {
		return nil, err
	}
	req, err := newReq(ctx, method, c.S.EP.Edu+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	body, _, err := c.do(req)
	if err != nil {
		return nil, err
	}
	m, _ := decode(body)
	if m == nil {
		m = M{}
	}
	return m, nil
}

// oid: '8:orgid:<uuid>' or a contact URL ending in it -> '<uuid>'.
func oid(mri string) string {
	if i := strings.LastIndex(mri, "8:orgid:"); i >= 0 {
		return mri[i+len("8:orgid:"):]
	}
	return ""
}

var tagRe = regexp.MustCompile(`<[^>]+>`)

// TextOf is the first line of a message's text, 200 characters at most.
func TextOf(content string) string {
	t := html.UnescapeString(tagRe.ReplaceAllString(content, " "))
	t, _, _ = strings.Cut(t, "\n")
	return core.Clip(strings.TrimSpace(t), 200)
}

// ---- media ----

// MediaAllowed: only Teams' own media hosts (pasted images, stickers) go through the proxy.
func MediaAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && (strings.HasSuffix(h, ".asyncgw.teams.microsoft.com") || strings.HasSuffix(h, ".asm.skype.com"))
}

func (c *Client) Media(ctx context.Context, u string) ([]byte, string, error) {
	tok, _, err := c.S.Skype(ctx)
	if err != nil {
		return nil, "", err
	}
	req, err := newReq(ctx, "GET", u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "skype_token "+tok)
	body, res, err := c.do(req)
	if err != nil {
		return nil, "", err
	}
	ct := res.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	if !strings.HasPrefix(ct, "image/") {
		return nil, "", &Upstream{415, "not an image"}
	}
	return body, ct, nil
}

// ---- people ----

type Me struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mail any    `json:"mail"`
}

func (c *Client) Me(ctx context.Context) (*Me, error) {
	c.mu.Lock()
	me := c.me
	c.mu.Unlock()
	if me != nil {
		return me, nil
	}
	d, err := c.graph(ctx, "/me?$select=id,displayName,mail,userPrincipalName", "")
	if err != nil {
		return nil, err
	}
	mail := d["mail"]
	if !truthy(mail) {
		mail = d["userPrincipalName"]
	}
	me = &Me{ID: str(d, "id"), Name: str(d, "displayName"), Mail: mail}
	c.mu.Lock()
	c.me = me
	c.mu.Unlock()
	return me, nil
}

func (c *Client) Names(ctx context.Context, ids []string) (map[string]string, error) {
	var missing []string
	seen := map[string]bool{}
	c.mu.Lock()
	for _, i := range ids {
		if _, ok := c.names[i]; i != "" && !ok && !seen[i] {
			missing = append(missing, i)
			seen[i] = true
		}
	}
	c.mu.Unlock()
	if len(missing) > 0 {
		tok, err := c.S.Token(ctx, Graph)
		if err != nil {
			return nil, err
		}
		for start := 0; start < len(missing); start += 20 {
			chunk := missing[start:min(start+20, len(missing))]
			var reqs []M
			for n, id := range chunk {
				reqs = append(reqs, M{"id": strconv.Itoa(n), "method": "GET", "url": "/users/" + id + "?$select=id,displayName"})
			}
			req, err := newReq(ctx, "POST", c.S.EP.Graph+"/$batch", M{"requests": reqs})
			if err != nil {
				return nil, err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			res, err := c.S.HTTP.Do(req)
			if err != nil {
				return nil, err
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			d, _ := decode(b)
			c.mu.Lock()
			for _, r := range arr(d, "responses") {
				rm, _ := r.(M)
				n, err := strconv.Atoi(pyStr(rm["id"]))
				if err != nil || n < 0 || n >= len(chunk) {
					continue
				}
				c.names[chunk[n]] = str(obj(rm, "body"), "displayName")
			}
			c.mu.Unlock()
		}
	}
	out := map[string]string{}
	c.mu.Lock()
	for _, i := range ids {
		out[i] = c.names[i]
	}
	c.mu.Unlock()
	return out, nil
}

// ---- chats ----

var chatKinds = map[string]string{"chat": "chat", "meeting": "meeting", "topic": "channel"}

type Last struct {
	Text string `json:"text"`
	From string `json:"from"`
	Time any    `json:"time"`
	Mine bool   `json:"mine"`
}

type Chat struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Title  string `json:"title"`
	Last   *Last  `json:"last"`
	Unread bool   `json:"unread"`
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// bigger compares two digit strings as numbers.
func bigger(a, b string) bool {
	x, _ := new(big.Int).SetString(a, 10)
	y, _ := new(big.Int).SetString(b, 10)
	return x.Cmp(y) > 0
}

func (c *Client) Chats(ctx context.Context) ([]*Chat, error) {
	me, err := c.Me(ctx)
	if err != nil {
		return nil, err
	}
	r, err := c.chat(ctx, "GET", "/v1/users/ME/conversations?view=msnp24Equivalent&pageSize=200", nil)
	if err != nil {
		return nil, err
	}
	out := []*Chat{}
	var untitled []*Chat
	for _, x := range arr(r, "conversations") {
		cv, _ := x.(M)
		tp := obj(cv, "threadProperties")
		kind := chatKinds[str(tp, "threadType")]
		props := obj(cv, "properties")
		if kind == "" || props["isemptyconversation"] == "True" {
			continue
		}
		last := obj(cv, "lastMessage")
		hz := firstStr(props["consumptionhorizon"])
		if hz == "" {
			hz = "0"
		}
		horizon, _, _ := strings.Cut(hz, ";")
		lastID := firstStr(last["id"])
		if lastID == "" {
			lastID = "0"
		}
		mine := oid(str(last, "from")) == me.ID
		item := &Chat{ID: str(cv, "id"), Kind: kind, Title: firstStr(tp["topic"], tp["spaceThreadTopic"])}
		if len(last) > 0 {
			item.Last = &Last{Text: preview(last), From: str(last, "imdisplayname"), Time: last["composetime"], Mine: mine}
		}
		item.Unread = !mine && isDigits(lastID) && isDigits(horizon) && bigger(lastID, horizon)
		if item.Title == "" {
			untitled = append(untitled, item)
		}
		out = append(out, item)
	}
	if err := c.titleFromMembers(ctx, untitled, me.ID); err != nil {
		return nil, err
	}
	c.channelPrefs(ctx, out)
	key := func(ch *Chat) string {
		if ch.Last == nil {
			return ""
		}
		s, _ := ch.Last.Time.(string)
		return s
	}
	sort.SliceStable(out, func(i, j int) bool { return key(out[i]) > key(out[j]) })
	return out, nil
}

// channelPrefs: own names for channel conversations; a hidden channel (or one of a hidden team) is never unread.
func (c *Client) channelPrefs(ctx context.Context, items []*Chat) {
	if !c.Prefs.AnySet() {
		return
	}
	any := false
	for _, i := range items {
		any = any || i.Kind == "channel"
	}
	if !any {
		return
	}
	ts, err := c.Teams(ctx)
	if err != nil {
		return
	}
	type pair struct {
		t *Team
		c *Channel
	}
	by := map[string]pair{}
	for _, t := range ts {
		for _, ch := range t.Channels {
			by[ch.ID] = pair{t, ch}
		}
	}
	for _, i := range items {
		p, ok := by[i.ID]
		if i.Kind != "channel" || !ok {
			continue
		}
		if i.Title == p.c.Original {
			i.Title = p.c.Name
		} else if i.Title == p.t.Original {
			i.Title = p.t.Name
		}
		if p.t.Hidden || p.c.Hidden {
			i.Unread = false
		}
	}
}

func (c *Client) titleFromMembers(ctx context.Context, items []*Chat, my string) error {
	members := make([][]string, len(items))
	var wg sync.WaitGroup
	errs := make([]error, len(items))
	for n, it := range items {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer core.CatchPanic(&errs[n])
			t, err := c.chat(ctx, "GET", "/v1/threads/"+it.ID+"?view=msnp24Equivalent", nil)
			if err != nil {
				if _, ok := err.(*Upstream); !ok {
					errs[n] = err
				}
				return
			}
			for _, m := range arr(t, "members") {
				mm, _ := m.(M)
				if o := oid(str(mm, "id")); o != "" && o != my {
					members[n] = append(members[n], o)
				}
			}
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	var all []string
	for _, ids := range members {
		all = append(all, ids...)
	}
	resolved, err := c.Names(ctx, all)
	if err != nil {
		return err
	}
	for n, it := range items {
		ids := members[n]
		if len(ids) > 4 {
			ids = ids[:4]
		}
		var parts []string
		for _, i := range ids {
			parts = append(parts, resolved[i])
		}
		it.Title = strings.Join(parts, ", ")
		if it.Title == "" {
			it.Title = "Chat"
		}
	}
	return nil
}

// ---- cards and files ----

var swiftRe = regexp.MustCompile(`<Swift b64="([^"]+)"`)

const assignmentLink = "66aeee93-507d-479a-a3ef-8f494af43945" // Assignments app id in Teams deep links

type Target struct {
	ClassID any `json:"classId"`
	ID      any `json:"id"`
}

type Block struct {
	Text   string `json:"text"`
	Size   string `json:"size"`
	Bold   bool   `json:"bold"`
	Subtle bool   `json:"subtle"`
}

type Action struct {
	Title      any     `json:"title"`
	URL        string  `json:"url"`
	Assignment *Target `json:"assignment"`
}

type Card struct {
	Blocks  []Block  `json:"blocks"`
	Images  []any    `json:"images"`
	Actions []Action `json:"actions"`
}

// assignmentTarget: Teams deep link of the Assignments app -> {classId, id} for our own page.
func assignmentTarget(raw string) (t *Target) {
	if !strings.Contains(raw, assignmentLink) {
		return nil
	}
	defer func() {
		if recover() != nil {
			t = nil
		}
	}()
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	ctxs := u.Query()["context"]
	if len(ctxs) == 0 {
		return nil
	}
	var cx M
	if unmarshal([]byte(ctxs[0]), &cx) != nil {
		return nil
	}
	sub, ok := cx["subEntityId"].(string)
	if !ok {
		return nil
	}
	var se M
	if unmarshal([]byte(sub), &se) != nil {
		return nil
	}
	cls := arr(obj(se, "config"), "classes")[0].(M)
	ids := cls["assignmentIds"].([]any)
	if _, ok := cls["id"]; !ok {
		return nil
	}
	return &Target{ClassID: cls["id"], ID: ids[0]}
}

func action(a M) *Action {
	u := a["url"]
	if !truthy(u) {
		u = a["value"]
	}
	us, ok := u.(string)
	if t := a["type"]; (t != "Action.OpenUrl" && t != "openUrl") || !ok || !strings.HasPrefix(us, "https://") {
		return nil
	}
	title := a["title"]
	if !truthy(title) {
		title = "Open"
	}
	return &Action{Title: title, URL: us, Assignment: assignmentTarget(us)}
}

func walk(node any, out *Card) {
	if l, ok := node.([]any); ok {
		for _, n := range l {
			walk(n, out)
		}
		return
	}
	n, ok := node.(M)
	if !ok {
		return
	}
	t, _ := n["type"].(string)
	switch {
	case t == "TextBlock" && strings.TrimSpace(textVal(n, "text")) != "":
		size := "default"
		if s, ok := n["size"].(string); ok {
			size = s
		}
		out.Blocks = append(out.Blocks, Block{
			Text: strings.TrimSpace(pyStr(n["text"])), Size: strings.ToLower(size),
			Bold: strings.ToLower(textVal(n, "weight")) == "bolder", Subtle: truthy(n["isSubtle"]),
		})
	case t == "RichTextBlock":
		var b strings.Builder
		for _, i := range arr(n, "inlines") {
			if im, ok := i.(M); ok {
				b.WriteString(textVal(im, "text"))
			} else {
				b.WriteString(pyStr(i))
			}
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			out.Blocks = append(out.Blocks, Block{Text: s, Size: "default"})
		}
	case t == "FactSet":
		for _, f := range arr(n, "facts") {
			fm, _ := f.(M)
			out.Blocks = append(out.Blocks, Block{Text: textVal(fm, "title") + ": " + textVal(fm, "value"), Size: "small"})
		}
	case t == "Image" && strings.HasPrefix(textVal(n, "url"), "https://"):
		out.Images = append(out.Images, n["url"])
	case strings.HasPrefix(t, "Action."):
		if a := action(n); a != nil {
			out.Actions = append(out.Actions, *a)
		}
	}
	for _, k := range []string{"body", "items", "columns", "actions", "card"} {
		if v, ok := n[k]; ok {
			walk(v, out)
		}
	}
	if truthy(n["selectAction"]) {
		walk(n["selectAction"], out)
	}
}

// textVal is str(m.get(k, "")).
func textVal(m M, k string) string {
	v, ok := m[k]
	if !ok {
		return ""
	}
	return pyStr(v)
}

func b64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}

func cards(content string) []Card {
	m := swiftRe.FindStringSubmatch(content)
	if m == nil {
		return []Card{}
	}
	raw, err := b64(m[1])
	if err != nil {
		return []Card{}
	}
	var swift M
	if unmarshal(raw, &swift) != nil {
		return []Card{}
	}
	out := []Card{}
	for _, a := range arr(swift, "attachments") {
		att, _ := a.(M)
		cnt, _ := att["content"].(M)
		if cnt == nil {
			cnt = M{}
		}
		card := Card{Blocks: []Block{}, Images: []any{}, Actions: []Action{}}
		if strings.HasSuffix(str(att, "contentType"), "card.adaptive") {
			walk(orEmptyList(cnt["body"]), &card)
			walk(orEmptyList(cnt["actions"]), &card)
		} else { // hero / thumbnail / o365 connector cards
			for _, k := range []struct {
				key, size string
				bold      bool
			}{{"title", "large", true}, {"subtitle", "default", false}, {"text", "default", false}} {
				if truthy(cnt[k.key]) {
					card.Blocks = append(card.Blocks, Block{Text: strings.TrimSpace(tagRe.ReplaceAllString(pyStr(cnt[k.key]), " ")), Size: k.size, Bold: k.bold, Subtle: k.key == "subtitle"})
				}
			}
			for _, i := range arr(cnt, "images") {
				im, _ := i.(M)
				if strings.HasPrefix(textVal(im, "url"), "https://") {
					card.Images = append(card.Images, im["url"])
				}
			}
			for _, b := range arr(cnt, "buttons") {
				bm, _ := b.(M)
				if a := action(bm); a != nil {
					card.Actions = append(card.Actions, *a)
				}
			}
		}
		if len(card.Blocks) > 0 || len(card.Actions) > 0 {
			out = append(out, card)
		}
	}
	return out
}

func orEmptyList(v any) any {
	if v == nil {
		return []any{}
	}
	return v
}

type File struct {
	Name string `json:"name"`
	URL  any    `json:"url"`
	Type string `json:"type"`
	Size any    `json:"size"`
}

func files(props M) []File {
	fl := props["files"]
	if s, ok := fl.(string); ok {
		var v any
		if unmarshal([]byte(s), &v) != nil {
			v = []any{}
		}
		fl = v
	}
	out := []File{}
	list, _ := fl.([]any)
	for _, x := range list {
		f, ok := x.(M)
		if !ok {
			continue
		}
		name := firstStr(f["fileName"], f["title"])
		if name == "" {
			name = "File"
		}
		u := f["objectUrl"]
		if !truthy(u) {
			u = obj(f, "fileInfo")["fileUrl"]
		}
		out = append(out, File{Name: name, URL: u, Type: strings.ToLower(firstStr(f["fileType"])), Size: f["fileSize"]})
	}
	return out
}

var (
	recTitle = regexp.MustCompile(`(?s)<Title>(.*?)</Title>`)
	recHref  = regexp.MustCompile(`<a href="([^"]+)">`)
	recDur   = regexp.MustCompile(`duration="(\d+):(\d+):(\d+)`)
)

// recording: a finished meeting recording as a file entry; interim chunks (empty link) give nil.
func recording(content string) *File {
	href := recHref.FindStringSubmatch(content)
	if href == nil {
		return nil
	}
	name := "Recording"
	if t := recTitle.FindStringSubmatch(content); t != nil {
		name = strings.TrimSpace(html.UnescapeString(t[1]))
	}
	if d := recDur.FindStringSubmatch(content); d != nil {
		h, _ := strconv.Atoi(d[1])
		mi, _ := strconv.Atoi(d[2])
		se, _ := strconv.Atoi(d[3])
		if h > 0 || mi > 0 || se > 0 {
			if h > 0 {
				name += fmt.Sprintf(" (%d:%02d:%02d)", h, mi, se)
			} else {
				name += fmt.Sprintf(" (%d:%02d)", mi, se)
			}
		}
	}
	return &File{Name: name, URL: html.UnescapeString(href[1]), Type: "recording"}
}

func preview(m M) string {
	switch str(m, "messagetype") {
	case "RichText/Media_CallRecording":
		return "Recording"
	case "RichText/Media_Card":
		cs := cards(str(m, "content"))
		if len(cs) > 0 && len(cs[0].Blocks) > 0 {
			return core.Clip(cs[0].Blocks[0].Text, 200)
		}
		return "Card"
	}
	t := TextOf(str(m, "content"))
	if t == "" {
		fs := files(obj(m, "properties"))
		if len(fs) > 0 {
			return fs[0].Name
		}
		return ""
	}
	return t
}

type Message struct {
	ID      any    `json:"id"`
	FromID  string `json:"fromId"`
	From    string `json:"from"`
	Mine    bool   `json:"mine"`
	Time    any    `json:"time"`
	HTML    string `json:"html"`
	Format  string `json:"format"`
	Cards   []Card `json:"cards"`
	Files   []File `json:"files"`
	Edited  bool   `json:"edited"`
	Deleted bool   `json:"deleted"`
	Subject any    `json:"subject"`
}

func message(m M, my string) *Message {
	mtype := str(m, "messagetype")
	if !(strings.HasPrefix(mtype, "RichText") || mtype == "Text") || mtype == "RichText/Media_CallTranscript" {
		return nil
	}
	props := obj(m, "properties")
	var rec *File
	if mtype == "RichText/Media_CallRecording" {
		rec = recording(str(m, "content"))
		if rec == nil || truthy(props["deletetime"]) {
			return nil
		}
	}
	card := mtype == "RichText/Media_Card"
	out := &Message{
		ID: m["id"], FromID: oid(str(m, "from")), From: str(m, "imdisplayname"), Mine: oid(str(m, "from")) == my,
		Time: m["composetime"], Format: "text", Cards: []Card{}, Edited: truthy(props["edittime"]), Deleted: truthy(props["deletetime"]),
	}
	if !(truthy(props["deletetime"]) || card || mtype == "RichText/Media_CallRecording") {
		out.HTML = str(m, "content")
	}
	if strings.HasPrefix(mtype, "RichText") {
		out.Format = "html"
	}
	if card {
		out.Cards = cards(str(m, "content"))
	}
	if rec != nil {
		out.Files = []File{*rec}
	} else {
		out.Files = files(props)
	}
	if truthy(props["subject"]) {
		out.Subject = props["subject"]
	}
	return out
}

type Page struct {
	Messages []*Message `json:"messages"`
	Cursor   any        `json:"cursor"`
}

func (c *Client) Messages(ctx context.Context, conv, cursor string) (*Page, error) {
	me, err := c.Me(ctx)
	if err != nil {
		return nil, err
	}
	path := cursor
	if path == "" {
		path = "/v1/users/ME/conversations/" + conv + "/messages?view=msnp24Equivalent|supportsMessageProperties&pageSize=50&startTime=1"
	}
	d, err := c.chat(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	items := []*Message{}
	for _, x := range arr(d, "messages") {
		if mm, ok := x.(M); ok {
			if msg := message(mm, me.ID); msg != nil {
				items = append(items, msg)
			}
		}
	}
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 { // oldest first
		items[i], items[j] = items[j], items[i]
	}
	return &Page{Messages: items, Cursor: obj(d, "_metadata")["backwardLink"]}, nil
}

// Paragraphs is the text as HTML paragraphs (one per line).
func Paragraphs(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(text, "\n") {
		e := core.HTMLEscape(line)
		if e == "" {
			e = "&nbsp;"
		}
		b.WriteString("<p>" + e + "</p>")
	}
	return b.String()
}

func (c *Client) Send(ctx context.Context, conv, text string) (M, error) {
	me, err := c.Me(ctx)
	if err != nil {
		return nil, err
	}
	n, _ := rand.Int(rand.Reader, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
	cid := n.Add(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)).String()
	payload := M{
		"content": Paragraphs(text), "messagetype": "RichText/Html", "contenttype": "text", "clientmessageid": cid,
		"imdisplayname": me.Name, "properties": M{"importance": "", "subject": ""},
	}
	r, err := c.chat(ctx, "POST", "/v1/users/ME/conversations/"+conv+"/messages", payload)
	if err != nil {
		return nil, err
	}
	id := ""
	if v, ok := r["OriginalArrivalTime"]; ok {
		id = pyStr(v)
	}
	return M{"id": id, "clientId": cid}, nil
}

func (c *Client) MarkRead(ctx context.Context, conv, mid string) error {
	now := time.Now().UnixMilli()
	_, err := c.chat(ctx, "PUT", "/v1/users/ME/conversations/"+conv+"/properties?name=consumptionhorizon",
		M{"consumptionhorizon": fmt.Sprintf("%s;%d;%s", mid, now, mid)})
	return err
}

// ---- teams and channels ----

type Channel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Original string `json:"original"`
	Hidden   bool   `json:"hidden"`
}

type Team struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Original string     `json:"original"`
	Hidden   bool       `json:"hidden"`
	Channels []*Channel `json:"channels"`
}

type rawTeam struct {
	id, name string
	channels [][2]string
}

// Teams with their channels: name is the own display name when set, original Microsoft's.
func (c *Client) Teams(ctx context.Context) ([]*Team, error) {
	raw, err := c.teamsRaw(ctx)
	if err != nil {
		return nil, err
	}
	out := []*Team{}
	for _, t := range raw {
		team := &Team{ID: t.id, Name: c.Prefs.Name(t.id, t.name), Original: t.name, Hidden: c.Prefs.Hidden(t.id), Channels: []*Channel{}}
		for _, ch := range t.channels {
			team.Channels = append(team.Channels, &Channel{ID: ch[0], Name: c.Prefs.Name(ch[0], ch[1]), Original: ch[1], Hidden: c.Prefs.Hidden(ch[0])})
		}
		out = append(out, team)
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, nil
}

func (c *Client) teamsRaw(ctx context.Context) ([]rawTeam, error) {
	c.mu.Lock()
	cache := c.teams
	c.mu.Unlock()
	if cache != nil && time.Since(cache.at) < 600*time.Second {
		return cache.list, nil
	}
	d, err := c.graph(ctx, "/me/joinedTeams?$select=id,displayName,description", "")
	if err != nil {
		return nil, err
	}
	ts := arr(d, "value")
	out := make([]rawTeam, len(ts))
	errs := make([]error, len(ts))
	var wg sync.WaitGroup
	for n, x := range ts {
		t, _ := x.(M)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer core.CatchPanic(&errs[n])
			rt := rawTeam{id: str(t, "id"), name: str(t, "displayName")}
			cs, err := c.graph(ctx, "/teams/"+rt.id+"/channels?$select=id,displayName,membershipType", "")
			if err != nil {
				if _, ok := err.(*Upstream); !ok {
					errs[n] = err
				}
				cs = M{}
			}
			for _, y := range arr(cs, "value") {
				ch, _ := y.(M)
				rt.channels = append(rt.channels, [2]string{str(ch, "id"), str(ch, "displayName")})
			}
			out[n] = rt
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return strings.ToLower(out[i].name) < strings.ToLower(out[j].name) })
	c.mu.Lock()
	c.teams = &teamsCache{time.Now(), out}
	c.mu.Unlock()
	return out, nil
}

// ---- files (SharePoint document library of a team) ----

var DriveID = regexp.MustCompile(`^[A-Za-z0-9!_\-]{1,200}$`)

// toPDF: Office formats Graph converts to PDF, so they open in the browser.
var toPDF = map[string]bool{"doc": true, "docx": true, "ppt": true, "pptx": true, "pps": true, "ppsx": true, "xls": true, "xlsx": true, "odt": true, "odp": true, "ods": true, "rtf": true}

type Item struct {
	ID       any    `json:"id"`
	Name     string `json:"name"`
	Folder   bool   `json:"folder"`
	Count    any    `json:"count"`
	Size     any    `json:"size"`
	Modified any    `json:"modified"`
	WebURL   any    `json:"webUrl"`
}

func item(x M) Item {
	_, isFolder := x["folder"]
	return Item{ID: x["id"], Name: str(x, "name"), Folder: isFolder, Count: obj(x, "folder")["childCount"], Size: x["size"], Modified: x["lastModifiedDateTime"], WebURL: x["webUrl"]}
}

type Folder struct {
	Drive  string `json:"drive,omitempty"`
	ID     any    `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	WebURL any    `json:"webUrl,omitempty"`
	Items  []Item `json:"items"`
}

func (c *Client) ChannelFolder(ctx context.Context, team, channel string) (M, error) {
	f, err := c.graph(ctx, "/teams/"+team+"/channels/"+channel+"/filesFolder", "")
	if err != nil {
		return nil, err
	}
	drive := str(obj(f, "parentReference"), "driveId")
	items, err := c.Folder(ctx, drive, str(f, "id"))
	if err != nil {
		return nil, err
	}
	return M{"drive": drive, "id": f["id"], "name": str(f, "name"), "webUrl": f["webUrl"], "items": items}, nil
}

func (c *Client) Folder(ctx context.Context, drive, id string) ([]Item, error) {
	items := []Item{}
	path := "/drives/" + drive + "/items/" + id + "/children?$top=500&$select=id,name,size,lastModifiedDateTime,webUrl,folder,file"
	for path != "" {
		d, err := c.graph(ctx, path, "")
		if err != nil {
			return nil, err
		}
		for _, x := range arr(d, "value") {
			if xm, ok := x.(M); ok {
				items = append(items, item(xm))
			}
		}
		next := str(d, "@odata.nextLink")
		path = ""
		if strings.HasPrefix(next, c.S.EP.Graph) {
			path = next[len(c.S.EP.Graph):]
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Folder != items[j].Folder {
			return items[i].Folder
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	return items, nil
}

// FileStream opens a drive item for viewing: name, media type, inline?, body (close it).
func (c *Client) FileStream(ctx context.Context, drive, id string) (string, string, bool, io.ReadCloser, error) {
	meta, err := c.graph(ctx, "/drives/"+drive+"/items/"+id+"?$select=name,file", "")
	if err != nil {
		return "", "", false, nil, err
	}
	name := str(meta, "name")
	if _, ok := meta["name"]; !ok {
		name = "file"
	}
	ext := ""
	if i := strings.LastIndex(name, "."); i >= 0 {
		ext = strings.ToLower(name[i+1:])
	}
	mime := firstStr(obj(meta, "file")["mimeType"])
	if mime == "" {
		mime = "application/octet-stream"
	}
	u := c.S.EP.Graph + "/drives/" + drive + "/items/" + id + "/content"
	if toPDF[ext] {
		u += "?format=pdf"
		mime, name = "application/pdf", name[:strings.LastIndex(name, ".")]+".pdf"
	}
	tok, err := c.S.Token(ctx, Graph)
	if err != nil {
		return "", "", false, nil, err
	}
	req, err := newReq(ctx, "GET", u, nil)
	if err != nil {
		return "", "", false, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.stream.Do(req)
	if err != nil {
		return "", "", false, nil, err
	}
	if res.StatusCode >= 400 {
		res.Body.Close()
		return "", "", false, nil, &Upstream{res.StatusCode, "download failed"}
	}
	inline := false
	for _, p := range []string{"application/pdf", "image/", "text/plain", "video/", "audio/"} {
		inline = inline || strings.HasPrefix(mime, p)
	}
	// SVG can carry scripts: never rendered on our origin
	return name, mime, inline && !strings.Contains(mime, "svg"), res.Body, nil
}

// ---- assignments ----

type Resource struct {
	ID   any    `json:"id"`
	Name any    `json:"name"`
	Kind string `json:"kind"`
	URL  any    `json:"url"`
}

type Submission struct {
	ID        any        `json:"id"`
	Status    any        `json:"status"`
	Submitted any        `json:"submitted"`
	Returned  any        `json:"returned"`
	Resources []Resource `json:"resources"`
	Feedback  []any      `json:"feedback"`
	Points    any        `json:"points"`
}

type Assignment struct {
	ID           any         `json:"id"`
	ClassID      any         `json:"classId"`
	ClassName    string      `json:"className"`
	Title        any         `json:"title"`
	Due          any         `json:"due"`
	Closes       any         `json:"closes"`
	Assigned     any         `json:"assigned"`
	Done         bool        `json:"done"`
	Status       any         `json:"status"`
	Points       any         `json:"points"`
	WebURL       any         `json:"webUrl"`
	Instructions *string     `json:"instructions,omitempty"`
	Resources    *[]Resource `json:"resources,omitempty"` // detail only: always sent there, [] when empty
	Submission   *Submission `json:"submission,omitempty"`
	CanEdit      *bool       `json:"canEdit,omitempty"`
	CanUndo      *bool       `json:"canUndo,omitempty"`
	LateAllowed  *bool       `json:"lateAllowed,omitempty"`
}

func (c *Client) classNames(ctx context.Context) (map[string]string, error) {
	ts, err := c.Teams(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, t := range ts {
		out[t.ID] = t.Name
	}
	return out, nil
}

func subDone(a M) bool {
	for _, s := range arr(a, "submissions") {
		sm, _ := s.(M)
		if st := sm["status"]; st == "submitted" || st == "returned" {
			return true
		}
	}
	return false
}

func assignment(a M, classes map[string]string) *Assignment {
	title := a["displayName"]
	if _, ok := a["displayName"]; !ok {
		title = ""
	}
	out := &Assignment{
		ID: a["id"], ClassID: a["classId"], ClassName: classes[pyStr(a["classId"])], Title: title,
		Due: a["dueDateTime"], Closes: a["closeDateTime"], Assigned: a["assignedDateTime"], Status: a["status"],
		Points: obj(a, "grading")["maxPoints"], WebURL: a["webUrl"],
	}
	if _, ok := a["submissions"]; ok {
		out.Done = subDone(a)
	} else {
		out.Done = truthy(a["isCompleted"])
	}
	return out
}

func (c *Client) Assignments(ctx context.Context) ([]*Assignment, error) {
	classes, err := c.classNames(ctx)
	if err != nil {
		return nil, err
	}
	d, err := c.graph(ctx, "/me/work?$top=200&$expand=submissions($select=status)", c.S.EP.Edu)
	if err != nil {
		return nil, err
	}
	out := []*Assignment{}
	for _, x := range arr(d, "value") {
		if a, ok := x.(M); ok {
			out = append(out, assignment(a, classes))
		}
	}
	key := func(a *Assignment) string {
		if s, ok := a.Due.(string); ok && s != "" {
			return s
		}
		return "9999"
	}
	sort.SliceStable(out, func(i, j int) bool { return key(out[i]) < key(out[j]) })
	return out, nil
}

func getDefault(m M, k string, def bool) bool {
	v, ok := m[k]
	if !ok {
		return def
	}
	return truthy(v)
}

func (c *Client) Assignment(ctx context.Context, class, aid string) (*Assignment, error) {
	classes, err := c.classNames(ctx)
	if err != nil {
		return nil, err
	}
	a, err := c.graph(ctx, "/classes/"+class+"/assignments/"+aid+"?$expand=resources", c.S.EP.Edu)
	if err != nil {
		return nil, err
	}
	subs, err := c.graph(ctx, "/classes/"+class+"/assignments/"+aid+"/submissions?$expand=resources,submittedResources,outcomes", c.S.EP.Edu)
	if err != nil {
		return nil, err
	}
	sl := arr(subs, "value")
	if sl == nil {
		sl = []any{}
	}
	a["submissions"] = sl
	out := assignment(a, classes)
	instr := firstStr(obj(a, "instructions")["content"])
	out.Instructions = &instr
	res := []Resource{}
	for _, r := range arr(a, "resources") {
		rm, _ := r.(M)
		res = append(res, c.resource(rm))
	}
	out.Resources = &res
	if len(sl) > 0 {
		sub, _ := sl[0].(M)
		if sub != nil {
			s := &Submission{ID: sub["id"], Status: sub["status"], Submitted: sub["submittedDateTime"], Returned: sub["returnedDateTime"], Resources: []Resource{}, Feedback: []any{}}
			for _, r := range arr(sub, "resources") {
				rm, _ := r.(M)
				s.Resources = append(s.Resources, c.resource(rm))
			}
			pointsSet := false
			for _, o := range arr(sub, "outcomes") {
				om, _ := o.(M)
				fb := obj(om, "feedback")
				if truthy(fb["text"]) {
					s.Feedback = append(s.Feedback, obj(fb, "text")["content"])
				}
				if !pointsSet && truthy(om["points"]) {
					s.Points = obj(om, "points")["points"]
					pointsSet = true
				}
			}
			out.Submission = s
			st := sub["status"]
			canEdit := (st == "working" || st == "reassigned") && getDefault(a, "allowStudentsToAddResourcesToSubmission", true)
			canUndo := st == "submitted" && getDefault(a, "allowStudentsToUndoTurnIn", true)
			late := getDefault(a, "allowLateSubmissions", true)
			out.CanEdit, out.CanUndo, out.LateAllowed = &canEdit, &canUndo, &late
		}
	}
	return out, nil
}

// ---- turning in ----

const (
	fileResource = "#microsoft.education.assignments.api.educationFileResource"
	chunkSize    = 5 * 1024 * 1024 // multiple of 320 KiB, as Graph upload sessions require
)

func (c *Client) mySubmission(ctx context.Context, class, aid string) (M, error) {
	d, err := c.edu(ctx, "GET", "/classes/"+class+"/assignments/"+aid+"/submissions", nil)
	if err != nil {
		return nil, err
	}
	subs := arr(d, "value")
	if len(subs) == 0 {
		return nil, &Upstream{404, "no submission"}
	}
	s, _ := subs[0].(M)
	if s == nil {
		s = M{}
	}
	return s, nil
}

// Upload puts a file into the submission folder (Graph upload session) and attaches it to the submission.
func (c *Client) Upload(ctx context.Context, class, aid, name string, size int64, body io.Reader) (*Resource, error) {
	sub, err := c.mySubmission(ctx, class, aid)
	if err != nil {
		return nil, err
	}
	base := "/classes/" + class + "/assignments/" + aid + "/submissions/" + pyStr(sub["id"])
	folder := str(sub, "resourcesFolderUrl")
	if folder == "" {
		if _, err := c.edu(ctx, "POST", base+"/setUpResourcesFolder", M{}); err != nil {
			return nil, err
		}
		s2, err := c.mySubmission(ctx, class, aid)
		if err != nil {
			return nil, err
		}
		folder = str(s2, "resourcesFolderUrl")
	}
	if folder == "" || !strings.HasPrefix(folder, c.S.EP.Graph+"/drives/") {
		return nil, &Upstream{502, "no submission folder"}
	}
	tok, err := c.S.Token(ctx, Graph)
	if err != nil {
		return nil, err
	}
	req, err := newReq(ctx, "POST", folder+":/"+core.Quote(name, "/")+":/createUploadSession", M{"item": M{"@microsoft.graph.conflictBehavior": "rename"}})
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	b, _, err := c.do(req)
	if err != nil {
		return nil, err
	}
	sess, _ := decode(b)
	uploadURL := str(sess, "uploadUrl")
	put := func(data []byte, start int64) ([]byte, error) {
		r, err := newReq(ctx, "PUT", uploadURL, nil)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		r.ContentLength = int64(len(data))
		r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+int64(len(data))-1, size))
		res, err := c.stream.Do(r)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		rb, _ := io.ReadAll(res.Body)
		return rb, check(res, rb)
	}
	mismatch := func() error {
		if r, err := newReq(ctx, "DELETE", uploadURL, nil); err == nil {
			if res, err := c.S.HTTP.Do(r); err == nil {
				res.Body.Close()
			}
		}
		return &Upstream{400, "size mismatch"}
	}
	var sent int64
	buf := make([]byte, chunkSize)
	for sent+chunkSize < size {
		if _, err := io.ReadFull(body, buf); err != nil {
			return nil, mismatch()
		}
		if _, err := put(buf, sent); err != nil {
			return nil, err
		}
		sent += chunkSize
	}
	rest, err := io.ReadAll(io.LimitReader(body, size-sent+1))
	if err != nil {
		return nil, err
	}
	if sent+int64(len(rest)) != size {
		return nil, mismatch()
	}
	ib, err := put(rest, sent)
	if err != nil {
		return nil, err
	}
	it, _ := decode(ib)
	drive := str(obj(it, "parentReference"), "driveId")
	res, err := c.edu(ctx, "POST", base+"/resources", M{"resource": M{
		"@odata.type": fileResource, "displayName": it["name"], "fileUrl": c.S.EP.Graph + "/drives/" + drive + "/items/" + pyStr(it["id"]),
	}})
	if err != nil {
		return nil, err
	}
	r := c.resource(res)
	return &r, nil
}

func (c *Client) RemoveFile(ctx context.Context, class, aid, rid string) error {
	sub, err := c.mySubmission(ctx, class, aid)
	if err != nil {
		return err
	}
	_, err = c.edu(ctx, "DELETE", "/classes/"+class+"/assignments/"+aid+"/submissions/"+pyStr(sub["id"])+"/resources/"+rid, nil)
	return err
}

func (c *Client) TurnIn(ctx context.Context, class, aid string, undo bool) error {
	sub, err := c.mySubmission(ctx, class, aid)
	if err != nil {
		return err
	}
	verb := "submit"
	if undo {
		verb = "unsubmit"
	}
	_, err = c.edu(ctx, "POST", "/classes/"+class+"/assignments/"+aid+"/submissions/"+pyStr(sub["id"])+"/"+verb, nil)
	return err
}

// FileWebURL: Graph drive item URL (how assignment files are stored) -> its SharePoint web URL.
func (c *Client) FileWebURL(ctx context.Context, graphURL string) (string, error) {
	tok, err := c.S.Token(ctx, Graph)
	if err != nil {
		return "", err
	}
	req, err := newReq(ctx, "GET", graphURL+"?$select=webUrl", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	b, _, err := c.do(req)
	if err != nil {
		return "", err
	}
	d, _ := decode(b)
	return str(d, "webUrl"), nil
}

func (c *Client) resource(r M) Resource {
	res := obj(r, "resource")
	var u any
	for _, v := range []any{res["link"], res["fileUrl"], r["webUrl"]} {
		if truthy(v) {
			u = v
			break
		}
	}
	if s, ok := u.(string); ok && strings.HasPrefix(s, c.S.EP.Graph+"/drives/") {
		u = "/api/files/open?url=" + core.Quote(s, "") // Graph item: opened through our redirect
	}
	name := res["displayName"]
	if _, ok := res["displayName"]; !ok {
		name = ""
	}
	t := firstStr(res["@odata.type"])
	if i := strings.LastIndex(t, "."); i >= 0 {
		t = t[i+1:]
	}
	return Resource{ID: r["id"], Name: name, Kind: t, URL: u}
}
