package teams

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// School Outlook mail through Graph with the same login (Mail.ReadWrite, Mail.Send are in the Teams client's token).

var mailFolders = map[string]string{"inbox": "inbox", "sent": "sentitems", "archive": "archive", "deleted": "deleteditems"}

var mailID = regexp.MustCompile(`^[A-Za-z0-9=_\-+/]{10,300}$`)

const (
	listFields = "id,subject,from,toRecipients,receivedDateTime,sentDateTime,isRead,bodyPreview,hasAttachments,flag"
	fullFields = listFields + ",ccRecipients,body"
	maxFiles   = 25 << 20        // all attachments of one mail together
	smallFile  = 3 << 20         // larger attachments go through an upload session
	mailChunk  = 12 * 320 * 1024 // upload session chunks must be multiples of 320 KiB
)

var preferHTML = map[string]string{"Prefer": `outlook.body-content-type="html"`}

var composeModes = map[string]string{"new": "", "reply": "createReply", "replyAll": "createReplyAll", "forward": "createForward"}

// ValidMailID reports whether i looks like a Graph message or attachment id.
func ValidMailID(i string) bool { return mailID.MatchString(i) }

func (c *Client) req(ctx context.Context, method, path string, payload any, headers map[string]string) ([]byte, error) {
	tok, err := c.S.Token(ctx, Graph)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	r, err := newReq(ctx, method, c.S.EP.Graph+path, payload)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	res, err := c.stream.Do(r)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return b, check(res, b)
}

func (c *Client) reqJSON(ctx context.Context, method, path string, payload any, headers map[string]string) (M, error) {
	b, err := c.req(ctx, method, path, payload, headers)
	if err != nil {
		return nil, err
	}
	m, _ := decode(b)
	if m == nil {
		m = M{}
	}
	return m, nil
}

type Addr struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

func addr(r any) Addr {
	rm, _ := r.(M)
	e := obj(rm, "emailAddress")
	return Addr{Name: firstStr(e["name"], e["address"]), Address: firstStr(e["address"])}
}

func addrs(v []any) []Addr {
	out := []Addr{}
	for _, r := range v {
		out = append(out, addr(r))
	}
	return out
}

type MailFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size any    `json:"size"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

// Mail is a MailSummary, plus cc, html and files for a full mail.
type Mail struct {
	ID          any    `json:"id"`
	Subject     string `json:"subject"`
	From        Addr   `json:"from"`
	To          []Addr `json:"to"`
	Time        any    `json:"time"`
	Read        bool   `json:"read"`
	Preview     string `json:"preview"`
	Attachments bool   `json:"attachments"`
	Flagged     bool   `json:"flagged"`
	// full mail only (nil in a list): always sent, [] when empty, like Python
	Cc    *[]Addr     `json:"cc,omitempty"`
	HTML  *string     `json:"html,omitempty"`
	Files *[]MailFile `json:"files,omitempty"`
}

func summary(m M) *Mail {
	t := m["receivedDateTime"]
	if !truthy(t) {
		t = m["sentDateTime"]
	}
	return &Mail{
		ID: m["id"], Subject: firstStr(m["subject"]), From: addr(m["from"]), To: addrs(arr(m, "toRecipients")), Time: t,
		Read: truthy(m["isRead"]), Preview: core.Clip(firstStr(m["bodyPreview"]), 200), Attachments: truthy(m["hasAttachments"]),
		Flagged: obj(m, "flag")["flagStatus"] == "flagged",
	}
}

type MailPage struct {
	Messages []*Mail `json:"messages"`
	Cursor   any     `json:"cursor"`
}

var searchStrip = regexp.MustCompile(`["\\]+`)

func (c *Client) ListMail(ctx context.Context, folder, cursor string, unreadOnly bool, search string) (*MailPage, error) {
	f, ok := mailFolders[folder]
	if !ok {
		f = "inbox"
	}
	var path string
	if cursor != "" {
		if !strings.HasPrefix(cursor, c.S.EP.Graph+"/me/") {
			return nil, &Upstream{400, "bad cursor"}
		}
		path = cursor[len(c.S.EP.Graph):]
	} else {
		path = "/me/mailFolders/" + f + "/messages?$top=50&$select=" + listFields
		// the term is sent as one quoted phrase: a quote or backslash inside it is a Graph syntax error
		search = strings.TrimSpace(searchStrip.ReplaceAllString(core.Clip(search, 100), " "))
		if search != "" {
			path += "&$search=" + core.Quote(`"`+search+`"`, "/") // $search cannot be combined with $orderby
		} else {
			path += "&$orderby=receivedDateTime%20desc"
			if unreadOnly {
				path += "&$filter=isRead%20eq%20false"
			}
		}
	}
	d, err := c.reqJSON(ctx, "GET", path, nil, nil)
	if err != nil {
		return nil, err
	}
	out := &MailPage{Messages: []*Mail{}, Cursor: d["@odata.nextLink"]}
	for _, x := range arr(d, "value") {
		if m, ok := x.(M); ok {
			out.Messages = append(out.Messages, summary(m))
		}
	}
	return out, nil
}

func (c *Client) UnreadCount(ctx context.Context) (int, error) {
	d, err := c.reqJSON(ctx, "GET", "/me/mailFolders/inbox?$select=unreadItemCount", nil, nil)
	if err != nil {
		return 0, err
	}
	return int(num(d["unreadItemCount"])), nil
}

// SignedPart is a leaf of an S/MIME signed mail.
type SignedPart struct {
	Name, Type, CID string
	Data            []byte
}

type signedEntry struct {
	at    time.Time
	parts []SignedPart
}

// SignedParts: Graph hands the whole signed MIME over as one attachment (smime.p7m, multipart/signed), so its
// inline images and real attachments are only in there.
func (c *Client) SignedParts(ctx context.Context, mid, aid string) ([]SignedPart, error) {
	key := [2]string{mid, aid}
	c.signedMu.Lock()
	if hit, ok := c.signed[key]; ok && time.Since(hit.at) < 600*time.Second {
		c.signedMu.Unlock()
		return hit.parts, nil
	}
	c.signedMu.Unlock()
	data, err := c.req(ctx, "GET", "/me/messages/"+mid+"/attachments/"+aid+"/$value", nil, nil)
	if err != nil {
		return nil, err
	}
	parts, err := ParseSigned(data)
	if err != nil {
		return nil, err
	}
	c.signedMu.Lock()
	if len(c.signed) >= 8 {
		var oldest [2]string
		var at time.Time
		for k, v := range c.signed {
			if at.IsZero() || v.at.Before(at) {
				oldest, at = k, v.at
			}
		}
		delete(c.signed, oldest)
	}
	c.signed[key] = signedEntry{time.Now(), parts}
	c.signedMu.Unlock()
	return parts, nil
}

// ParseSigned walks a MIME message and returns its leaf parts without the signature and the unnamed text bodies.
func ParseSigned(data []byte) ([]SignedPart, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	parts := []SignedPart{}
	err = walkPart(textproto.MIMEHeader(msg.Header), msg.Body, &parts)
	return parts, err
}

func walkPart(h textproto.MIMEHeader, body io.Reader, out *[]SignedPart) error {
	ctype, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || h.Get("Content-Type") == "" {
		ctype, params = "text/plain", map[string]string{}
	}
	ctype = strings.ToLower(ctype)
	if strings.HasPrefix(ctype, "multipart/") {
		mr := multipart.NewReader(body, params["boundary"])
		for {
			p, err := mr.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := walkPart(p.Header, p, out); err != nil {
				return err
			}
		}
	}
	name := ""
	if _, dp, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil {
		name = dp["filename"]
	}
	if name == "" {
		name = params["name"]
	}
	name = decodeWord(name)
	if strings.Contains(ctype, "pkcs7-signature") || ((ctype == "text/plain" || ctype == "text/html") && name == "") {
		return nil // the signature and the body Graph already gave us
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	var data []byte
	switch strings.ToLower(strings.TrimSpace(h.Get("Content-Transfer-Encoding"))) {
	case "base64":
		data, _ = base64.StdEncoding.DecodeString(strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, string(raw)))
	case "quoted-printable":
		data, _ = io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
	default:
		data = raw
	}
	cid := strings.Trim(strings.TrimSpace(h.Get("Content-ID")), "<>")
	*out = append(*out, SignedPart{Name: name, Type: ctype, CID: cid, Data: data})
	return nil
}

func decodeWord(s string) string {
	if d, err := new(mime.WordDecoder).DecodeHeader(s); err == nil {
		return d
	}
	return s
}

// withFiles: summary plus cc, html and files of a Graph message read with its body.
func (c *Client) withFiles(ctx context.Context, m M, markRead bool) (*Mail, error) {
	mid := pyStr(m["id"])
	bodyObj := obj(m, "body")
	body := firstStr(bodyObj["content"])
	if bodyObj["contentType"] == "text" {
		body = Paragraphs(body)
	}
	var atts []any
	if truthy(m["hasAttachments"]) || strings.Contains(body, "cid:") {
		d, err := c.reqJSON(ctx, "GET", "/me/messages/"+mid+"/attachments?$select=id,name,size,contentType,isInline,microsoft.graph.fileAttachment/contentId", nil, nil)
		if err != nil {
			return nil, err
		}
		atts = arr(d, "value")
	}
	// inline images: src="cid:<contentId>" -> our attachment route
	base := "/api/mail/" + core.Quote(mid, "") + "/attachments/"
	files := []MailFile{}
	for _, x := range atts {
		a, _ := x.(M)
		aid := pyStr(a["id"])
		u := base + core.Quote(aid, "")
		if cid := firstStr(a["contentId"]); cid != "" {
			body = strings.ReplaceAll(body, "cid:"+cid, u)
		}
		if strings.HasPrefix(firstStr(a["contentType"]), "multipart/signed") {
			parts, err := c.SignedParts(ctx, mid, aid)
			if err == nil { // not parseable: keep the p7m as a plain attachment
				for n, p := range parts {
					pu := fmt.Sprintf("%s/parts/%d", u, n)
					if p.CID != "" && strings.Contains(body, "cid:"+p.CID) {
						body = strings.ReplaceAll(body, "cid:"+p.CID, pu)
					} else {
						name := p.Name
						if name == "" {
							name = "file"
						}
						files = append(files, MailFile{ID: fmt.Sprintf("%s/parts/%d", aid, n), Name: name, Size: len(p.Data), Type: p.Type, URL: pu})
					}
				}
				continue
			}
		}
		if !truthy(a["isInline"]) {
			files = append(files, MailFile{ID: aid, Name: firstStr(a["name"]), Size: a["size"], Type: firstStr(a["contentType"]), URL: u})
		}
	}
	if markRead && !truthy(m["isRead"]) {
		if _, err := c.req(ctx, "PATCH", "/me/messages/"+mid, M{"isRead": true}, nil); err != nil {
			return nil, err
		}
	}
	out := summary(m)
	cc := addrs(arr(m, "ccRecipients"))
	out.Cc = &cc
	out.HTML = &body
	out.Files = &files
	return out, nil
}

// GetMail reads one mail; markRead marks it read (read in the answer is the state before).
func (c *Client) GetMail(ctx context.Context, mid string, markRead bool) (*Mail, error) {
	m, err := c.reqJSON(ctx, "GET", "/me/messages/"+mid+"?$select="+fullFields, nil, preferHTML)
	if err != nil {
		return nil, err
	}
	return c.withFiles(ctx, m, markRead)
}

// skippedFolders: ids of Deleted Items and Drafts, whose mails are not part of a conversation view.
func (c *Client) skippedFolders(ctx context.Context) []string {
	c.skipMu.Lock()
	defer c.skipMu.Unlock()
	if len(c.skip) == 0 {
		for _, f := range []string{"deleteditems", "drafts"} {
			d, err := c.reqJSON(ctx, "GET", "/me/mailFolders/"+f+"?$select=id", nil, nil)
			if err == nil {
				c.skip = append(c.skip, pyStr(d["id"]))
			}
		}
	}
	return c.skip
}

type Thread struct {
	Subject  string  `json:"subject"`
	Messages []*Mail `json:"messages"`
}

// Thread: all mails of the conversation of mid in every folder, oldest first, at most 30; drafts and deleted
// ones left out, mid always in. Unread ones are marked read.
func (c *Client) Thread(ctx context.Context, mid string, markRead bool) (*Thread, error) {
	first, err := c.reqJSON(ctx, "GET", "/me/messages/"+mid+"?$select=conversationId,subject", nil, nil)
	if err != nil {
		return nil, err
	}
	cid := firstStr(first["conversationId"])
	var msgs []M
	if cid != "" {
		flt := core.Quote("conversationId eq '"+strings.ReplaceAll(cid, "'", "''")+"'", "/")
		d, err := c.reqJSON(ctx, "GET", "/me/messages?$filter="+flt+"&$top=40&$select="+fullFields+",parentFolderId,isDraft", nil, preferHTML)
		if err != nil {
			return nil, err
		}
		skip := c.skippedFolders(ctx)
		for _, x := range arr(d, "value") {
			m, _ := x.(M)
			if m == nil {
				continue
			}
			pf := pyStr(m["parentFolderId"])
			inSkip := false
			for _, s := range skip {
				inSkip = inSkip || (m["parentFolderId"] != nil && s == pf)
			}
			if pyStr(m["id"]) == mid || (!truthy(m["isDraft"]) && !inSkip) {
				msgs = append(msgs, m)
			}
		}
	}
	found := false
	for _, m := range msgs {
		found = found || pyStr(m["id"]) == mid
	}
	if !found {
		m, err := c.reqJSON(ctx, "GET", "/me/messages/"+mid+"?$select="+fullFields, nil, preferHTML)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	key := func(m M) string { return firstStr(m["receivedDateTime"], m["sentDateTime"]) }
	sort.SliceStable(msgs, func(i, j int) bool { return key(msgs[i]) < key(msgs[j]) })
	if len(msgs) > 30 {
		msgs = msgs[len(msgs)-30:]
	}
	out := make([]*Mail, len(msgs))
	errs := make([]error, len(msgs))
	var wg sync.WaitGroup
	for i, m := range msgs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer core.CatchPanic(&errs[i])
			out[i], errs[i] = c.withFiles(ctx, m, markRead)
		}()
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	return &Thread{Subject: firstStr(first["subject"]), Messages: out}, nil
}

func (c *Client) Attachment(ctx context.Context, mid, aid string) ([]byte, string, string, error) {
	meta, err := c.reqJSON(ctx, "GET", "/me/messages/"+mid+"/attachments/"+aid+"?$select=name,contentType", nil, nil)
	if err != nil {
		return nil, "", "", err
	}
	data, err := c.req(ctx, "GET", "/me/messages/"+mid+"/attachments/"+aid+"/$value", nil, nil)
	if err != nil {
		return nil, "", "", err
	}
	ct := firstStr(meta["contentType"])
	if ct == "" {
		ct = "application/octet-stream"
	}
	name := firstStr(meta["name"])
	if name == "" {
		name = "file"
	}
	return data, ct, name, nil
}

var addrRe = regexp.MustCompile(`^[^@\s<>]+@[^@\s<>]+\.[^@\s<>]+$`)

func recipients(list []string) ([]M, error) {
	out := []M{}
	for _, a := range list {
		a = strings.TrimSpace(a)
		if !addrRe.MatchString(a) {
			return nil, &Upstream{400, "bad address: " + a}
		}
		out = append(out, M{"emailAddress": M{"address": a}})
	}
	return out, nil
}

// SendPlain sends a new mail with plain text (MCP send_mail).
func (c *Client) SendPlain(ctx context.Context, to []string, subject, text string, cc []string) error {
	if len(to) == 0 {
		return &Upstream{400, "no recipient"}
	}
	tr, err := recipients(to)
	if err != nil {
		return err
	}
	cr, err := recipients(cc)
	if err != nil {
		return err
	}
	msg := M{"subject": subject, "body": M{"contentType": "HTML", "content": Paragraphs(text)}, "toRecipients": tr, "ccRecipients": cr}
	_, err = c.req(ctx, "POST", "/me/sendMail", M{"message": msg, "saveToSentItems": true}, nil)
	return err
}

// Reply answers a mail with plain text (MCP reply_mail).
func (c *Client) Reply(ctx context.Context, mid, text string, all bool) error {
	verb := "reply"
	if all {
		verb = "replyAll"
	}
	_, err := c.req(ctx, "POST", "/me/messages/"+mid+"/"+verb, M{"comment": Paragraphs(text)}, nil)
	return err
}

// OutFile is an attachment of a composed mail.
type OutFile struct {
	Name, Type string
	Data       []byte
}

func (c *Client) attach(ctx context.Context, draft string, f OutFile) error {
	if len(f.Data) <= smallFile {
		_, err := c.req(ctx, "POST", "/me/messages/"+draft+"/attachments", M{
			"@odata.type": "#microsoft.graph.fileAttachment", "name": f.Name, "contentType": f.Type, "contentBytes": base64.StdEncoding.EncodeToString(f.Data),
		}, nil)
		return err
	}
	s, err := c.reqJSON(ctx, "POST", "/me/messages/"+draft+"/attachments/createUploadSession", M{"AttachmentItem": M{
		"attachmentType": "file", "name": f.Name, "size": len(f.Data), "contentType": f.Type,
	}}, nil)
	if err != nil {
		return err
	}
	u := str(s, "uploadUrl")
	for start := 0; start < len(f.Data); start += mailChunk {
		part := f.Data[start:min(start+mailChunk, len(f.Data))]
		ctx2, cancel := context.WithTimeout(ctx, 120*time.Second)
		r, err := newReq(ctx2, "PUT", u, nil)
		if err != nil {
			cancel()
			return err
		}
		r.Body = io.NopCloser(bytes.NewReader(part))
		r.ContentLength = int64(len(part))
		// the upload URL carries its own token: no Authorization header
		r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+len(part)-1, len(f.Data)))
		r.Header.Set("Content-Type", "application/octet-stream")
		res, err := c.stream.Do(r)
		if err != nil {
			cancel()
			return err
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		cancel()
		if err := check(res, b); err != nil {
			return err
		}
	}
	return nil
}

var bodyTag = regexp.MustCompile(`(?i)<body[^>]*>`)

// prepend puts the own text in front of the quoted mail Outlook put into a reply or forward draft.
func prepend(own, draft string) string {
	if loc := bodyTag.FindStringIndex(draft); loc != nil {
		return draft[:loc[1]] + own + draft[loc[1]:]
	}
	return own + draft
}

// Compose sends a new mail, reply, reply all or forward as HTML with attachments, through a draft.
func (c *Client) Compose(ctx context.Context, mode, mid string, to, cc []string, subject, htmlText string, files []OutFile) error {
	verb, ok := composeModes[mode]
	if !ok || (mode != "new") != (mid != "") {
		return &Upstream{400, "bad mode"}
	}
	if len(to) == 0 {
		return &Upstream{400, "no recipient"}
	}
	total := 0
	for _, f := range files {
		total += len(f.Data)
	}
	if total > maxFiles {
		return &Upstream{400, fmt.Sprintf("attachments larger than %d MB", maxFiles>>20)}
	}
	tr, err := recipients(to)
	if err != nil {
		return err
	}
	cr, err := recipients(cc)
	if err != nil {
		return err
	}
	var draft M
	if mode == "new" {
		draft, err = c.reqJSON(ctx, "POST", "/me/messages", M{"subject": subject, "body": M{"contentType": "HTML", "content": htmlText}, "toRecipients": tr, "ccRecipients": cr}, nil)
		if err != nil {
			return err
		}
	} else {
		draft, err = c.reqJSON(ctx, "POST", "/me/messages/"+mid+"/"+verb, M{}, preferHTML)
		if err != nil {
			return err
		}
		b := obj(draft, "body")
		quoted := firstStr(b["content"])
		if b["contentType"] == "text" {
			quoted = Paragraphs(quoted)
		}
		patch := M{"body": M{"contentType": "HTML", "content": prepend(htmlText, quoted)}, "toRecipients": tr, "ccRecipients": cr}
		if subject != "" {
			patch["subject"] = subject
		}
		if _, err := c.req(ctx, "PATCH", "/me/messages/"+pyStr(draft["id"]), patch, nil); err != nil {
			return err
		}
	}
	id := pyStr(draft["id"])
	err = func() error {
		for _, f := range files {
			if err := c.attach(ctx, id, f); err != nil {
				return err
			}
		}
		_, err := c.req(ctx, "POST", "/me/messages/"+id+"/send", nil, nil)
		return err
	}()
	if err != nil {
		_, _ = c.req(context.WithoutCancel(ctx), "DELETE", "/me/messages/"+id, nil, nil) // no half-made draft left behind
		return err
	}
	return nil
}

// SearchPeople: address suggestions for the compose form.
func (c *Client) SearchPeople(ctx context.Context, q string) ([]Addr, error) {
	d, err := c.reqJSON(ctx, "GET", "/me/people?$search="+core.Quote(core.Clip(q, 60), "/")+"&$top=8&$select=displayName,scoredEmailAddresses", nil, nil)
	if err != nil {
		return nil, err
	}
	out := []Addr{}
	for _, x := range arr(d, "value") {
		p, _ := x.(M)
		for _, e := range arr(p, "scoredEmailAddresses") {
			em, _ := e.(M)
			if a := firstStr(em["address"]); a != "" {
				name := firstStr(p["displayName"])
				if name == "" {
					name = a
				}
				out = append(out, Addr{Name: name, Address: a})
				break
			}
		}
	}
	return out, nil
}
