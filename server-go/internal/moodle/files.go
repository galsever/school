package moodle

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// fileURL checks that raw is a file of this Moodle (the key must never leave the site) and adds the key.
func (m *Moodle) fileURL(raw, token string) (string, error) {
	l := m.loadLogin()
	if l == nil {
		return "", &Error{"Moodle is not connected", "not_connected"}
	}
	base, err := url.Parse(l.URL)
	if err != nil {
		return "", &Error{"Not a file on " + l.URL, "bad_url"}
	}
	b2, _ := url.Parse(l.URL + "/")
	ref, err := url.Parse(raw)
	if err != nil {
		return "", &Error{"Not a file on " + base.Host, "bad_url"}
	}
	u := b2.ResolveReference(ref)
	if u.Scheme != base.Scheme || u.Host != base.Host || u.User.String() != base.User.String() {
		return "", &Error{"Not a file on " + netloc(base), "bad_url"}
	}
	root := strings.TrimRight(base.EscapedPath(), "/")
	p := u.EscapedPath()
	switch {
	case strings.HasPrefix(p, root+"/pluginfile.php/"):
		p = root + "/webservice" + p[len(root):]
	case strings.HasPrefix(p, root+"/webservice/pluginfile.php/"), strings.HasPrefix(p, root+"/tokenpluginfile.php/"):
	default:
		return "", &Error{"Not a Moodle file (pluginfile.php)", "bad_url"}
	}
	var q []qpair
	for _, kv := range parseQsl(u.RawQuery) {
		if kv.k != "token" && kv.k != "forcedownload" {
			q = append(q, kv)
		}
	}
	q = append(q, qpair{"token", token})
	return u.Scheme + "://" + netloc(u) + p + "?" + urlencode(q), nil
}

func netloc(u *url.URL) string {
	if u.User != nil {
		return u.User.String() + "@" + u.Host
	}
	return u.Host
}

func dispositionName(cd string) string {
	for _, part := range strings.Split(cd, ";") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "filename*=UTF-8''"); ok {
			return unquote(v, false)
		}
		if v, ok := strings.CutPrefix(part, "filename="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return ""
}

// plainSize is Content-Length of the body as passed on: a compressed length would be wrong.
func plainSize(resp *http.Response) *int64 {
	enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if enc != "" && enc != "identity" {
		return nil
	}
	cl := resp.Header.Get("Content-Length")
	if cl == "" || strings.Trim(cl, "0123456789") != "" {
		return nil
	}
	n, err := strconv.ParseInt(cl, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func mediaType(h http.Header, def string) string {
	ct := h.Get("Content-Type")
	if ct == "" {
		ct = def
	}
	ct, _, _ = strings.Cut(ct, ";")
	return strings.TrimSpace(ct)
}

// Stream is an open file: name, media type, size when known, and the body to close.
type Stream struct {
	Name string
	Mime string
	Size *int64
	Body io.ReadCloser
}

// OpenFile opens a Moodle file (address from course contents or an assignment).
func (m *Moodle) OpenFile(ctx context.Context, raw string) (*Stream, error) {
	return withToken(ctx, m, func(token string) (*Stream, error) {
		u, err := m.fileURL(raw, token)
		if err != nil {
			return nil, err
		}
		cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
		req, err := http.NewRequestWithContext(cctx, "GET", u, nil)
		if err != nil {
			cancel()
			return nil, &Error{"Not a Moodle file (pluginfile.php)", "bad_url"}
		}
		resp, err := m.client.Do(req)
		if err != nil {
			cancel()
			return nil, merr("network", "Moodle does not answer: %s", netErr(err))
		}
		mime := mediaType(resp.Header, "application/octet-stream")
		// Moodle answers file errors with a JSON exception and HTTP 200 or 404.
		if mime == "application/json" || resp.StatusCode != 200 {
			data, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			cancel()
			var body any
			if decode(data, &body) == nil {
				if err := raiseIfError(body); err != nil {
					return nil, err
				}
			}
			if resp.StatusCode != 200 {
				code := "http"
				if resp.StatusCode == 404 {
					code = "not_found"
				}
				return nil, merr(code, "File: HTTP %d", resp.StatusCode)
			}
			return nil, &Error{"File: unexpected answer", "http"}
		}
		name := dispositionName(resp.Header.Get("Content-Disposition"))
		if name == "" {
			if name = path.Base(req.URL.EscapedPath()); name == "/" || name == "." {
				name = ""
			}
			name = unquote(name, false)
		}
		return &Stream{Name: name, Mime: mime, Size: plainSize(resp), Body: cancelBody{resp.Body, cancel}}, nil
	})
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelBody) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Download reads a Moodle file into memory (at most maxDownload).
func (m *Moodle) Download(ctx context.Context, raw string) (name, mime string, data []byte, err error) {
	s, err := m.OpenFile(ctx, raw)
	if err != nil {
		return "", "", nil, err
	}
	defer s.Body.Close()
	data, err = io.ReadAll(io.LimitReader(s.Body, maxDownload+1))
	if err != nil {
		return "", "", nil, merr("network", "Moodle does not answer: %s", netErr(err))
	}
	if len(data) > maxDownload {
		return "", "", nil, merr("too_big", "File is larger than %d MB", maxDownload>>20)
	}
	return s.Name, s.Mime, data, nil
}

// source is a file to upload: bytes, or a file on disk (an upload waiting in DATA_DIR/moodle-uploads).
type source struct {
	Name string
	Data []byte
	Path string
}

func (s source) open() (io.ReadCloser, error) {
	if s.Path != "" {
		return os.Open(s.Path)
	}
	return io.NopCloser(bytes.NewReader(s.Data)), nil
}

func (s source) size() int64 {
	if s.Path != "" {
		if st, err := os.Stat(s.Path); err == nil {
			return st.Size()
		}
		return 0
	}
	return int64(len(s.Data))
}

// upload puts a file into a draft area and returns its item id; item id 0 makes a new area.
func (m *Moodle) upload(ctx context.Context, itemID int64, src source) (int64, error) {
	return withToken(ctx, m, func(token string) (int64, error) {
		l := m.loadLogin()
		if l == nil {
			return 0, &Error{"Moodle is not connected", "not_connected"}
		}
		f, err := src.open()
		if err != nil {
			return 0, err
		}
		defer f.Close()
		// Multipart head and tail are built in memory and the file streams between them, so the
		// request carries a Content-Length like Python's (PHP may leave $_FILES empty without one).
		size := int64(len(src.Data))
		if osf, ok := f.(*os.File); ok {
			st, err := osf.Stat()
			if err != nil {
				return 0, err
			}
			size = st.Size()
		}
		var head bytes.Buffer
		mw := multipart.NewWriter(&head)
		for _, kv := range [][2]string{{"token", token}, {"filearea", "draft"}, {"itemid", strconv.FormatInt(itemID, 10)}} {
			if err := mw.WriteField(kv[0], kv[1]); err != nil {
				return 0, err
			}
		}
		if _, err := mw.CreateFormFile("file_1", src.Name); err != nil {
			return 0, err
		}
		headLen := head.Len()
		if err := mw.Close(); err != nil {
			return 0, err
		}
		tail := append([]byte(nil), head.Bytes()[headLen:]...)
		head.Truncate(headLen)
		payload := io.MultiReader(bytes.NewReader(head.Bytes()), io.LimitReader(f, size), bytes.NewReader(tail))
		cctx, cancel := context.WithTimeout(ctx, 300*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, "POST", l.URL+"/webservice/upload.php", payload)
		if err != nil {
			return 0, err
		}
		req.ContentLength = int64(headLen) + size + int64(len(tail))
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := m.client.Do(req)
		if err != nil {
			return 0, merr("network", "Upload failed: %s", netErr(err))
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		var body any
		if err == nil {
			err = decode(raw, &body)
		}
		if err != nil {
			return 0, merr("network", "Upload failed: %s", netErr(err))
		}
		if err := raiseIfError(body); err != nil {
			return 0, err
		}
		list := ls(body)
		if len(list) == 0 {
			return 0, &Error{"Upload: unexpected answer", "http"}
		}
		first := mp(list[0])
		v, ok := first["itemid"]
		if !ok {
			return 0, &Error{"Upload: unexpected answer", "http"}
		}
		id, ok := num(v)
		if !ok {
			if n, err := strconv.ParseInt(str(v), 10, 64); err == nil {
				return n, nil
			}
			return 0, &Error{"Upload: unexpected answer", "http"}
		}
		return id, nil
	})
}

// pageHTML is the HTML of a page activity (its index.html), for the website.
func (m *Moodle) pageHTML(ctx context.Context, fileURL string) (string, error) {
	_, _, data, err := m.Download(ctx, fileURL)
	if err != nil {
		return "", err
	}
	return localHTML(decodeReplace(data)), nil
}
