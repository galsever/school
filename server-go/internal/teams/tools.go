package teams

import (
	"context"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

const maxText = 60_000

var (
	blockRe = regexp.MustCompile(`(?i)</?(p|div|br|li|tr|h[1-6]|blockquote)[^>]*>`)
	nlRe    = regexp.MustCompile(`\n{3,}`)
	driveRe = regexp.MustCompile(`/drives/([^/]+)/items/([^/?]+)`)
)

// HTMLText is the plain text of message or mail HTML (mcp._text).
func HTMLText(content string) string {
	t := blockRe.ReplaceAllString(content, "\n")
	t = html.UnescapeString(tagRe.ReplaceAllString(t, ""))
	return strings.TrimSpace(nlRe.ReplaceAllString(t, "\n\n"))
}

// driveRef: Graph drive item URL (also wrapped in /api/files/open?url=) -> drive and item id.
func driveRef(u any) (string, string, bool) {
	s, _ := u.(string)
	if s == "" {
		return "", "", false
	}
	if strings.HasPrefix(s, "/api/files/open?url=") {
		_, rest, _ := strings.Cut(s, "=")
		if un, err := url.PathUnescape(rest); err == nil {
			s = un
		} else {
			s = rest
		}
	}
	m := driveRe.FindStringSubmatch(s)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

func head(s string, n int) string { return core.Clip(s, n) }

// timeStr is str(v)[:n] of a JSON time value ("" for null where Python would crash on slicing None).
func timeStr(v any, n int) string {
	if v == nil {
		return ""
	}
	return core.Clip(pyStr(v), n)
}

var splitAddr = regexp.MustCompile(`[,;\s]+`)

func split(v string) []string {
	var out []string
	for _, a := range splitAddr.Split(v, -1) {
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

func text(s string) ([]core.Content, error) { return core.TextResult(s), nil }

func (a *Area) Tools() []core.Tool {
	c := a.C
	S := `{"type": "string"}`
	as := `"class_id": ` + S + `, "assignment_id": ` + S
	return []core.Tool{
		{Name: "list_chats", Kind: core.Read,
			Description: "List chats, meeting chats and active channels with their last message, newest first. Use the id with read_messages.",
			Properties:  `{"unread_only": {"type": "boolean"}, "kind": {"type": "string", "enum": ["chat", "meeting", "channel"]}}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				chats, err := c.Chats(ctx)
				if err != nil {
					return nil, err
				}
				var out []string
				kind := args.Str("kind")
				for _, ch := range chats {
					if (args.Bool("unread_only") && !ch.Unread) || (kind != "" && ch.Kind != kind) {
						continue
					}
					last := ch.Last
					if last == nil {
						last = &Last{}
					}
					who := last.From
					if last.Mine {
						who = "me"
					}
					flag := ""
					if ch.Unread {
						flag = ", UNREAD"
					}
					out = append(out, fmt.Sprintf("- %s [%s%s] id=%s\n  last %s %s: %s", ch.Title, ch.Kind, flag, ch.ID, timeStr(last.Time, 16), who, head(last.Text, 160)))
				}
				if len(out) == 0 {
					return text("No chats.")
				}
				return text(strings.Join(out, "\n"))
			}},
		{Name: "read_messages", Kind: core.Read, Required: []string{"chat_id"},
			Description: "Read the latest messages of a chat or channel (oldest first), including cards, attached files and assignment links.",
			Properties:  `{"chat_id": ` + S + `, "limit": {"type": "integer", "minimum": 1, "maximum": 200}}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				limit, err := args.Int("limit", 40)
				if err != nil {
					return nil, err
				}
				limit = max(1, min(limit, 200))
				var msgs []*Message
				cursor := ""
				for len(msgs) < limit {
					p, err := c.Messages(ctx, args.Str("chat_id"), cursor)
					if err != nil {
						return nil, err
					}
					msgs = append(append([]*Message{}, p.Messages...), msgs...)
					cursor, _ = p.Cursor.(string)
					if cursor == "" || len(p.Messages) == 0 {
						break
					}
				}
				if len(msgs) > limit {
					msgs = msgs[len(msgs)-limit:]
				}
				var lines []string
				for _, m := range msgs {
					if m.Deleted {
						continue
					}
					body := m.HTML
					if m.Format == "html" {
						body = HTMLText(m.HTML)
					}
					who := m.From
					if m.Mine {
						who = "me"
					}
					parts := []string{fmt.Sprintf("[%s] %s:", timeStr(m.Time, 16), who)}
					if m.Subject != nil {
						parts = append(parts, "**"+pyStr(m.Subject)+"**")
					}
					if body != "" {
						parts = append(parts, body)
					}
					for _, cd := range m.Cards {
						var ts []string
						for _, b := range cd.Blocks {
							ts = append(ts, b.Text)
						}
						parts = append(parts, "[card] "+strings.Join(ts, " | "))
						for _, ac := range cd.Actions {
							if ac.Assignment != nil {
								parts = append(parts, fmt.Sprintf("  -> assignment class_id=%s assignment_id=%s", pyStr(ac.Assignment.ClassID), pyStr(ac.Assignment.ID)))
							}
						}
					}
					for _, f := range m.Files {
						s := "[file] " + f.Name
						if truthy(f.URL) {
							s += " (" + pyStr(f.URL) + ")"
						}
						parts = append(parts, s)
					}
					lines = append(lines, strings.Join(parts, " "))
				}
				if len(lines) == 0 {
					return text("No messages.")
				}
				return text(strings.Join(lines, "\n"))
			}},
		{Name: "send_message", Kind: core.Destructive, Required: []string{"chat_id", "text"},
			Description: "Send a plain text message to a chat or channel as the user (real school account: only when the user asked for this exact message).",
			Properties:  `{"chat_id": ` + S + `, "text": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "chat_id", "text"); err != nil {
					return nil, err
				}
				t := strings.TrimSpace(args.Str("text"))
				if t == "" {
					return nil, &core.BadArgs{Msg: "empty text"}
				}
				if _, err := c.Send(ctx, args.Str("chat_id"), t); err != nil {
					return nil, err
				}
				return text("Sent.")
			}},
		{Name: "list_teams", Kind: core.Read,
			Description: "List the user's class teams with their channels (ids for read_messages and list_files).",
			Properties:  `{}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				ts, err := c.Teams(ctx)
				if err != nil {
					return nil, err
				}
				hid := func(h bool) string {
					if h {
						return " (hidden)"
					}
					return ""
				}
				var out []string
				for _, t := range ts {
					out = append(out, fmt.Sprintf("- %s%s team_id=%s", t.Name, hid(t.Hidden), t.ID))
					for _, ch := range t.Channels {
						out = append(out, fmt.Sprintf("  # %s%s channel_id=%s", ch.Name, hid(ch.Hidden), ch.ID))
					}
				}
				if len(out) == 0 {
					return text("No teams.")
				}
				return text(strings.Join(out, "\n"))
			}},
		{Name: "list_files", Kind: core.Read,
			Description: "List a channel's files (team_id + channel_id) or a subfolder (drive_id + folder_id).",
			Properties:  `{"team_id": ` + S + `, "channel_id": ` + S + `, "drive_id": ` + S + `, "folder_id": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				var items []Item
				var drive, hd string
				switch {
				case args.Str("drive_id") != "" && args.Str("folder_id") != "":
					if !DriveID.MatchString(args.Str("drive_id")) || !DriveID.MatchString(args.Str("folder_id")) {
						return nil, &core.BadArgs{Msg: "bad id"}
					}
					var err error
					if items, err = c.Folder(ctx, args.Str("drive_id"), args.Str("folder_id")); err != nil {
						return nil, err
					}
					drive = args.Str("drive_id")
				case args.Str("team_id") != "" && args.Str("channel_id") != "":
					d, err := c.ChannelFolder(ctx, args.Str("team_id"), args.Str("channel_id"))
					if err != nil {
						return nil, err
					}
					items, _ = d["items"].([]Item)
					drive = pyStr(d["drive"])
					hd = fmt.Sprintf("Folder %s (drive_id=%s folder_id=%s)\n", pyStr(d["name"]), drive, pyStr(d["id"]))
				default:
					return nil, &core.BadArgs{Msg: "give team_id + channel_id, or drive_id + folder_id"}
				}
				var rows []string
				for _, i := range items {
					pre, key, dr := "", "item_id", ""
					if i.Folder {
						pre, key = "[folder] ", "folder_id"
					}
					if hd == "" {
						dr = "drive_id=" + drive + " "
					}
					rows = append(rows, fmt.Sprintf("- %s%s  %s%s=%s  modified %s", pre, i.Name, dr, key, pyStr(i.ID), core.Clip(pyStr(i.Modified), 10)))
				}
				body := strings.Join(rows, "\n")
				if body == "" {
					body = "Empty folder."
				}
				return text(hd + body)
			}},
		{Name: "read_file", Kind: core.Read, Required: []string{"drive_id", "item_id"},
			Description: "Read the text of a file (PDF, Word, PowerPoint, Excel via PDF conversion, plain text).",
			Properties:  `{"drive_id": ` + S + `, "item_id": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				return c.readFile(ctx, args.Str("drive_id"), args.Str("item_id"))
			}},
		{Name: "list_assignments", Kind: core.Read,
			Description: "List assignments by due date; by default only open ones (not turned in, not closed, due within the last 60 days or later).",
			Properties:  `{"include_done": {"type": "boolean"}}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
				stale := time.Now().UTC().Add(-60 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
				list, err := c.Assignments(ctx)
				if err != nil {
					return nil, err
				}
				var out []string
				for _, as := range list {
					closes, _ := as.Closes.(string)
					due, _ := as.Due.(string)
					closed := closes != "" && closes < now
					// open = like the app: not done, not closed, not abandoned more than 60 days ago
					if !args.Bool("include_done") && (as.Done || closed || (due != "" && due < stale)) {
						continue
					}
					state := "open"
					switch {
					case as.Done:
						state = "done"
					case closed:
						state = "closed"
					case due != "" && due < now:
						state = "LATE"
					}
					cls := as.ClassName
					if cls == "" {
						cls = "?"
					}
					out = append(out, fmt.Sprintf("- %s [%s] class=%s due=%s\n  class_id=%s assignment_id=%s", pyStr(as.Title), state, cls, core.Clip(pyStr(as.Due), 16), pyStr(as.ClassID), pyStr(as.ID)))
				}
				if len(out) == 0 {
					return text("Nothing open.")
				}
				return text(strings.Join(out, "\n"))
			}},
		{Name: "get_assignment", Kind: core.Read, Required: []string{"class_id", "assignment_id"},
			Description: "Assignment details: instructions, material files (readable with read_file), own submission with resource ids of My work, feedback and points.",
			Properties:  `{` + as + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				as, err := c.Assignment(ctx, args.Str("class_id"), args.Str("assignment_id"))
				if err != nil {
					return nil, err
				}
				lines := []string{"# " + pyStr(as.Title), fmt.Sprintf("Class: %s  Due: %s  Closes: %s  Points: %s", as.ClassName, pyStr(as.Due), pyStr(as.Closes), pyStr(as.Points))}
				sub := as.Submission
				if sub != nil {
					lines = append(lines, fmt.Sprintf("My status: %s  submitted: %s  points: %s", pyStr(sub.Status), pyStr(sub.Submitted), pyStr(sub.Points)))
				}
				if as.Instructions != nil && *as.Instructions != "" {
					lines = append(lines, "", "## Instructions", HTMLText(*as.Instructions))
				}
				files := func(title string, items []Resource) {
					if len(items) == 0 {
						return
					}
					lines = append(lines, "", "## "+title)
					for _, r := range items {
						l := "- " + pyStr(r.Name)
						if title == "My work" && truthy(r.ID) {
							l += "  resource_id=" + pyStr(r.ID)
						}
						if d, i, ok := driveRef(r.URL); ok {
							l += "  drive_id=" + d + " item_id=" + i
						} else if truthy(r.URL) {
							l += "  " + pyStr(r.URL)
						}
						lines = append(lines, l)
					}
				}
				if as.Resources != nil {
					files("Material", *as.Resources)
				}
				if sub != nil {
					files("My work", sub.Resources)
					if len(sub.Feedback) > 0 {
						lines = append(lines, "", "## Feedback")
						for _, f := range sub.Feedback {
							s, _ := f.(string)
							lines = append(lines, HTMLText(s))
						}
					}
				}
				return text(strings.Join(lines, "\n"))
			}},
		{Name: "list_mail", Kind: core.Read,
			Description: "School Outlook mail: list a folder newest first, optionally only unread or a search.",
			Properties:  `{"folder": {"type": "string", "enum": ["inbox", "sent", "archive", "deleted"]}, "unread_only": {"type": "boolean"}, "search": ` + S + `, "limit": {"type": "integer", "minimum": 1, "maximum": 50}}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				folder := "inbox"
				if args.Has("folder") {
					folder = args.Str("folder")
				}
				limit, err := args.Int("limit", 25)
				if err != nil {
					return nil, err
				}
				d, err := c.ListMail(ctx, folder, "", args.Bool("unread_only"), strings.TrimSpace(args.Str("search")))
				if err != nil {
					return nil, err
				}
				msgs := d.Messages
				if n := max(1, min(limit, 50)); len(msgs) > n {
					msgs = msgs[:n]
				}
				var rows []string
				for _, m := range msgs {
					who := m.From.Name
					if folder == "sent" {
						var ns []string
						for _, r := range m.To {
							ns = append(ns, r.Name)
						}
						who = strings.Join(ns, ", ")
					}
					unread, att := "", ""
					if !m.Read {
						unread = "[UNREAD] "
					}
					if m.Attachments {
						att = " [attachments]"
					}
					rows = append(rows, fmt.Sprintf("- %s%s %s: %s%s\n  id=%s\n  %s", unread, core.Clip(pyStr(m.Time), 16), who, m.Subject, att, pyStr(m.ID), core.Clip(m.Preview, 140)))
				}
				if len(rows) == 0 {
					return text("No mail.")
				}
				return text(strings.Join(rows, "\n"))
			}},
		{Name: "read_mail", Kind: core.Read, Required: []string{"mail_id"},
			Description: "Read one school mail (marks it read).",
			Properties:  `{"mail_id": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if !ValidMailID(args.Str("mail_id")) {
					return nil, &core.BadArgs{Msg: "bad id"}
				}
				m, err := c.GetMail(ctx, args.Str("mail_id"), true)
				if err != nil {
					return nil, err
				}
				list := func(as []Addr) string {
					var s []string
					for _, r := range as {
						s = append(s, fmt.Sprintf("%s <%s>", r.Name, r.Address))
					}
					return strings.Join(s, ", ")
				}
				lines := []string{"# " + m.Subject, fmt.Sprintf("From: %s <%s>", m.From.Name, m.From.Address), "To: " + list(m.To)}
				if m.Cc != nil && len(*m.Cc) > 0 {
					lines = append(lines, "Cc: "+list(*m.Cc))
				}
				lines = append(lines, "Date: "+pyStr(m.Time), "", core.Clip(HTMLText(*m.HTML), maxText))
				if m.Files != nil && len(*m.Files) > 0 {
					var ns []string
					for _, f := range *m.Files {
						ns = append(ns, f.Name)
					}
					lines = append(lines, "", "Attachments: "+strings.Join(ns, ", "))
				}
				return text(strings.Join(lines, "\n"))
			}},
		{Name: "send_mail", Kind: core.Destructive, Required: []string{"to", "subject", "text"},
			Description: "Send a new mail from the school account (only when the user asked for this exact mail). to/cc: addresses separated by commas.",
			Properties:  `{"to": ` + S + `, "subject": ` + S + `, "text": ` + S + `, "cc": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "to", "subject", "text", "cc"); err != nil {
					return nil, err
				}
				if err := c.SendPlain(ctx, split(args.Str("to")), args.Str("subject"), args.Str("text"), split(args.Str("cc"))); err != nil {
					return nil, err
				}
				return text("Sent.")
			}},
		{Name: "reply_mail", Kind: core.Destructive, Required: []string{"mail_id", "text"},
			Description: "Reply to a school mail (only when the user asked for this exact reply).",
			Properties:  `{"mail_id": ` + S + `, "text": ` + S + `, "reply_all": {"type": "boolean"}}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "mail_id", "text"); err != nil {
					return nil, err
				}
				if !ValidMailID(args.Str("mail_id")) {
					return nil, &core.BadArgs{Msg: "bad id"}
				}
				if err := c.Reply(ctx, args.Str("mail_id"), args.Str("text"), args.Bool("reply_all")); err != nil {
					return nil, err
				}
				return text("Replied.")
			}},
		{Name: "add_assignment_file", Kind: core.Write, Required: []string{"class_id", "assignment_id", "upload_id"},
			Description: "Teams assignment: add a local file to My work (upload_id from upload_link, after curl -T). Does not turn in. Real school account: only when the user asked for it.",
			Properties:  `{` + as + `, "upload_id": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "class_id", "assignment_id", "upload_id"); err != nil {
					return nil, err
				}
				taken, err := a.d.Uploads.Take([]string{args.Str("upload_id")})
				if err != nil {
					return nil, err
				}
				f, err := os.Open(taken[0].Path)
				if err != nil {
					return nil, err
				}
				st, _ := f.Stat()
				_, err = c.Upload(ctx, args.Str("class_id"), args.Str("assignment_id"), taken[0].Name, st.Size(), f)
				f.Close()
				if err != nil {
					return nil, err
				}
				a.d.Uploads.Drop(taken)
				return text(fmt.Sprintf("Added %s to My work (not turned in yet).", taken[0].Name))
			}},
		{Name: "remove_assignment_file", Kind: core.Destructive, Required: []string{"class_id", "assignment_id", "resource_id"},
			Description: "Teams assignment: remove a file from My work (resource_id from get_assignment). Only when the user asked for it.",
			Properties:  `{` + as + `, "resource_id": ` + S + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "class_id", "assignment_id", "resource_id"); err != nil {
					return nil, err
				}
				if err := c.RemoveFile(ctx, args.Str("class_id"), args.Str("assignment_id"), args.Str("resource_id")); err != nil {
					return nil, err
				}
				return text("Removed.")
			}},
		{Name: "turn_in", Kind: core.Destructive, Required: []string{"class_id", "assignment_id"},
			Description: "Teams assignment: turn in My work for real (the teacher sees it). Only when the user clearly said to turn it in.",
			Properties:  `{` + as + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "class_id", "assignment_id"); err != nil {
					return nil, err
				}
				if err := c.TurnIn(ctx, args.Str("class_id"), args.Str("assignment_id"), false); err != nil {
					return nil, err
				}
				return text("Turned in.")
			}},
		{Name: "undo_turn_in", Kind: core.Write, Required: []string{"class_id", "assignment_id"},
			Description: "Teams assignment: undo the turn in (back to editing). Only when the user asked for it.",
			Properties:  `{` + as + `}`,
			Handler: func(ctx context.Context, args core.Args) ([]core.Content, error) {
				if err := strict(args, "class_id", "assignment_id"); err != nil {
					return nil, err
				}
				if err := c.TurnIn(ctx, args.Str("class_id"), args.Str("assignment_id"), true); err != nil {
					return nil, err
				}
				return text("Turn in undone.")
			}},
	}
}

var textExt = []string{".md", ".csv", ".java", ".py", ".kt", ".sql", ".json", ".xml"}

func (c *Client) readFile(ctx context.Context, drive, item string) ([]core.Content, error) {
	if !DriveID.MatchString(drive) || !DriveID.MatchString(item) {
		return nil, &core.BadArgs{Msg: "bad id"}
	}
	name, mime, _, body, err := c.FileStream(ctx, drive, item)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := readMax(body, 60*1024*1024)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return text(name + ": too big to read.")
	}
	var t string
	lower := strings.ToLower(name)
	isText := strings.HasPrefix(mime, "text/")
	for _, e := range textExt {
		isText = isText || strings.HasSuffix(lower, e)
	}
	switch {
	case mime == "application/pdf":
		pages, err := core.PDFPages(data)
		if err != nil {
			return nil, &core.BadArgs{Msg: err.Error()}
		}
		var ps []string
		for n, p := range pages {
			ps = append(ps, fmt.Sprintf("--- page %d ---\n%s", n+1, p))
		}
		t = strings.Join(ps, "\n\n")
	case isText:
		t = strings.ToValidUTF8(string(data), "�")
	default:
		return text(fmt.Sprintf("%s (%s): no text to read (images, video and archives are not supported).", name, mime))
	}
	t = strings.TrimSpace(t)
	if t == "" {
		t = "(no extractable text, maybe a scan)"
	}
	if n := len([]rune(t)); n > maxText {
		t = core.Clip(t, maxText) + fmt.Sprintf("\n\n[truncated, %d characters in total]", n)
	}
	return text("# " + name + "\n\n" + t)
}

// readMax reads r; nil when it is larger than n.
func readMax(r io.Reader, n int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > n {
		return nil, nil
	}
	return b, nil
}

// strict checks that the named arguments of a write tool, when given, are strings (null or a number is a bad
// argument instead of turning into "None" or "42"); missing required ones were refused before.
func strict(args core.Args, names ...string) error {
	for _, n := range names {
		if _, err := args.OptStr(n, ""); err != nil {
			return err
		}
	}
	return nil
}
