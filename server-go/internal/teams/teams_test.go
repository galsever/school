package teams

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/prefs"
)

// call is one request the fake Microsoft got.
type call struct {
	Method, Path string
	Body         map[string]any
}

// fakeMS is Microsoft for tests: the token endpoint answers a token, every other request goes to answer.
type fakeMS struct {
	mu    sync.Mutex
	calls []call
}

func newClient(t *testing.T, answer func(method, path string, body map[string]any) (int, any)) (*Client, *fakeMS) {
	t.Helper()
	f := &fakeMS{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/auth/") {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600})
			return
		}
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		path := strings.TrimPrefix(r.URL.RequestURI(), "/graph")
		f.mu.Lock()
		f.calls = append(f.calls, call{r.Method, path, body})
		f.mu.Unlock()
		status, out := answer(r.Method, path, body)
		w.WriteHeader(status)
		if out != nil {
			_ = json.NewEncoder(w).Encode(out)
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	tok := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(tok, []byte(`{"refresh_token": "rt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ep := Endpoints{Authority: srv.URL + "/auth", Authz: srv.URL + "/authz", Graph: srv.URL + "/graph", Edu: srv.URL + "/edu"}
	return NewClient(NewSession(tok, ep, slog.Default()), prefs.New(filepath.Join(dir, "prefs.json")), slog.Default()), f
}

func (f *fakeMS) list() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]call{}, f.calls...)
}

func TestPrependGoesAfterBodyTag(t *testing.T) {
	if got := prepend("<p>hi</p>", `<html><body dir="ltr"><hr>old</body></html>`); got != `<html><body dir="ltr"><p>hi</p><hr>old</body></html>` {
		t.Fatal(got)
	}
	if got := prepend("<p>hi</p>", "old"); got != "<p>hi</p>old" {
		t.Fatal(got)
	}
}

func TestReplyPatchesDraftAndSends(t *testing.T) {
	c, f := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		if m == "POST" && strings.HasPrefix(p, "/me/messages/abcdefghijk/createReplyAll") {
			return 200, map[string]any{"id": "draft1", "body": map[string]any{"contentType": "html", "content": "<html><body><hr>q</body></html>"}}
		}
		return 200, map[string]any{}
	})
	err := c.Compose(context.Background(), "replyAll", "abcdefghijk", []string{"a@b.at"}, []string{"c@d.at"}, "", "<div>x</div>",
		[]OutFile{{Name: "f.txt", Type: "text/plain", Data: []byte("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	calls := f.list()
	want := []string{"POST /me/messages/abcdefghijk/createReplyAll", "PATCH /me/messages/draft1", "POST /me/messages/draft1/attachments", "POST /me/messages/draft1/send"}
	if len(calls) != len(want) {
		t.Fatalf("calls %v", calls)
	}
	for i, w := range want {
		if calls[i].Method+" "+calls[i].Path != w {
			t.Fatalf("call %d = %s %s, want %s", i, calls[i].Method, calls[i].Path, w)
		}
	}
	patch := calls[1].Body
	if patch["body"].(map[string]any)["content"] != "<html><body><div>x</div><hr>q</body></html>" {
		t.Fatal(patch["body"])
	}
	if b, _ := json.Marshal(patch["toRecipients"]); string(b) != `[{"emailAddress":{"address":"a@b.at"}}]` {
		t.Fatal(string(b))
	}
	if _, ok := patch["subject"]; ok {
		t.Fatal("subject in patch")
	}
	if calls[2].Body["contentBytes"] != "aGk=" {
		t.Fatal(calls[2].Body)
	}
}

func TestFailedSendDeletesDraft(t *testing.T) {
	c, f := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		if strings.HasSuffix(p, "/send") {
			return 400, map[string]any{"error": map[string]any{"message": "nope"}}
		}
		return 200, map[string]any{"id": "d2"}
	})
	err := c.Compose(context.Background(), "new", "", []string{"a@b.at"}, nil, "s", "<p>x</p>", nil)
	var up *Upstream
	if !errors.As(err, &up) || up.Detail != "nope" {
		t.Fatal(err)
	}
	calls := f.list()
	if last := calls[len(calls)-1]; last.Method != "DELETE" || last.Path != "/me/messages/d2" {
		t.Fatal(last)
	}
}

func TestComposeChecksModeAndSize(t *testing.T) {
	c, _ := newClient(t, func(string, string, map[string]any) (int, any) { return 200, map[string]any{} })
	ctx := context.Background()
	var up *Upstream
	if err := c.Compose(ctx, "reply", "", []string{"a@b.at"}, nil, "", "x", nil); !errors.As(err, &up) {
		t.Fatal(err)
	}
	big := []OutFile{{Name: "big", Type: "x", Data: make([]byte, maxFiles+1)}}
	if err := c.Compose(ctx, "new", "", []string{"a@b.at"}, nil, "", "x", big); !errors.As(err, &up) {
		t.Fatal(err)
	}
	if err := c.Compose(ctx, "new", "", []string{"not an address"}, nil, "", "x", nil); !errors.As(err, &up) {
		t.Fatal(err)
	}
}

func TestThreadSortsAndSkipsDraftsAndDeleted(t *testing.T) {
	msg := func(id, at, folder string, draft bool) map[string]any {
		return map[string]any{"id": id, "receivedDateTime": at, "isRead": true, "parentFolderId": folder, "isDraft": draft,
			"body": map[string]any{"contentType": "html", "content": "<p>" + id + "</p>"}}
	}
	c, f := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		switch {
		case strings.HasPrefix(p, "/me/messages/opened00001?"):
			return 200, map[string]any{"conversationId": "c1", "subject": "Re: x"}
		case strings.HasPrefix(p, "/me/messages?$filter="):
			return 200, map[string]any{"value": []any{
				msg("opened00001", "2026-11-02T10:00:00Z", "inbox", false),
				msg("older000001", "2026-11-01T10:00:00Z", "sent", false),
				msg("draft000001", "2026-11-03T10:00:00Z", "drafts-id", true),
				msg("trash000001", "2026-11-04T10:00:00Z", "deleted-id", false),
			}}
		case strings.HasPrefix(p, "/me/mailFolders/deleteditems"):
			return 200, map[string]any{"id": "deleted-id"}
		case strings.HasPrefix(p, "/me/mailFolders/drafts"):
			return 200, map[string]any{"id": "drafts-id"}
		}
		return 200, map[string]any{}
	})
	th, err := c.Thread(context.Background(), "opened00001", false)
	if err != nil {
		t.Fatal(err)
	}
	if th.Subject != "Re: x" || len(th.Messages) != 2 || th.Messages[0].ID != "older000001" || th.Messages[1].ID != "opened00001" {
		t.Fatalf("%+v", th)
	}
	for _, cl := range f.list() {
		if cl.Method == "PATCH" {
			t.Fatal("marked read with mark_read=false")
		}
	}
}

func TestSignedPartsSkipBodyAndSignature(t *testing.T) {
	raw := "Content-Type: multipart/signed; boundary=b1; protocol=\"application/pkcs7-signature\"\r\n\r\n" +
		"--b1\r\nContent-Type: multipart/mixed; boundary=b2\r\n\r\n" +
		"--b2\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--b2\r\nContent-Type: image/png; name=\"a.png\"\r\nContent-ID: <img1>\r\nContent-Transfer-Encoding: base64\r\n\r\naGk=\r\n" +
		"--b2--\r\n" +
		"--b1\r\nContent-Type: application/pkcs7-signature; name=smime.p7s\r\n\r\nsig\r\n--b1--\r\n"
	parts, err := ParseSigned([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || parts[0].Name != "a.png" || parts[0].CID != "img1" || string(parts[0].Data) != "hi" || parts[0].Type != "image/png" {
		t.Fatalf("%+v", parts)
	}
}

func TestMessageShapes(t *testing.T) {
	rec := message(map[string]any{"id": "1", "messagetype": "RichText/Media_CallRecording", "from": "x/8:orgid:me",
		"content": `<URIObject><Title>Math &amp; more</Title><a href="https://sp/rec?a=1&amp;b=2">x</a><OriginalName duration="0:05:07"/></URIObject>`}, "me")
	if rec == nil || !rec.Mine || len(rec.Files) != 1 || rec.Files[0].Name != "Math & more (5:07)" || rec.Files[0].URL != "https://sp/rec?a=1&b=2" || rec.HTML != "" {
		t.Fatalf("%+v", rec)
	}
	if message(map[string]any{"messagetype": "RichText/Media_CallTranscript"}, "me") != nil {
		t.Fatal("transcript shown")
	}
	if TextOf("<p>Hallo &amp; <b>du</b></p>\nzwei") != "Hallo &  du" {
		t.Fatal(TextOf("<p>Hallo &amp; <b>du</b></p>\nzwei"))
	}
	if Paragraphs("a'b\n") != "<p>a&#x27;b</p><p>&nbsp;</p>" {
		t.Fatal(Paragraphs("a'b\n"))
	}
}

func TestChatsUnreadAndTitles(t *testing.T) {
	c, _ := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		return 200, map[string]any{"id": "me", "displayName": "Me"}
	})
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/users/ME/conversations"):
			_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{
				map[string]any{"id": "19:a", "threadProperties": map[string]any{"threadType": "chat"}, "properties": map[string]any{"consumptionhorizon": "5;1;5"},
					"lastMessage": map[string]any{"id": "7", "from": "8:orgid:other", "content": "<p>hey</p>", "composetime": "2026-01-02", "imdisplayname": "O"}},
				map[string]any{"id": "19:b", "threadProperties": map[string]any{"threadType": "topic", "topic": "Allgemein"}, "properties": map[string]any{},
					"lastMessage": map[string]any{"id": "9", "from": "8:orgid:me", "content": "x", "composetime": "2026-01-03"}},
				map[string]any{"id": "19:c", "threadProperties": map[string]any{"threadType": "space"}},
			}})
		case strings.HasPrefix(r.URL.Path, "/v1/threads/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"members": []any{map[string]any{"id": "8:orgid:me"}, map[string]any{"id": "8:orgid:other"}}})
		}
	}))
	defer tok.Close()
	c.S.mu.Lock()
	c.S.skype = &skypeTok{"sk", tok.URL, timeFar}
	c.S.mu.Unlock()
	c.names["other"] = "Other Person"
	chats, err := c.Chats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(chats) != 2 || chats[0].ID != "19:b" || chats[0].Unread || chats[1].Title != "Other Person" || !chats[1].Unread || chats[0].Kind != "channel" {
		b, _ := json.Marshal(chats)
		t.Fatal(string(b))
	}
}

var timeFar = time.Now().Add(24 * time.Hour)
