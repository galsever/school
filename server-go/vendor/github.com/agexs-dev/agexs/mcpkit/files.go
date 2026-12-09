package mcpkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

// Files hands out single-use links, so an agent can move a file with plain curl instead of base64 in a tool call:
// an upload link takes one PUT/POST of the raw body (`curl -T file <url>`), a download link serves its bytes once.
// The random link is the only key; links live in memory and die with the process or after their TTL.
type Files struct {
	base string
	now  func() time.Time

	mu    sync.Mutex
	links map[string]*fileLink
}

type fileLink struct {
	expires  time.Time
	upload   func(ctx context.Context, name string, data []byte) error
	maxBytes int64
	name     string
	ctype    string
	data     []byte
}

func newFiles(base string) *Files {
	return &Files{base: base, now: time.Now, links: map[string]*fileLink{}}
}

func (f *Files) add(l *fileLink) string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	tok := base64.RawURLEncoding.EncodeToString(b)
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	for k, x := range f.links {
		if now.After(x.expires) {
			delete(f.links, k)
		}
	}
	f.links[tok] = l
	return f.base + "/" + tok
}

// UploadLink returns a URL that accepts one upload of at most maxBytes within ttl; onUpload gets the file.
// The file name is the last path segment after the link (`<url>/report.pdf`) or the name query parameter.
func (f *Files) UploadLink(ttl time.Duration, maxBytes int64, onUpload func(ctx context.Context, name string, data []byte) error) string {
	return f.add(&fileLink{expires: f.now().Add(ttl), upload: onUpload, maxBytes: maxBytes})
}

// DownloadLink returns a URL that serves data once within ttl.
func (f *Files) DownloadLink(name, contentType string, data []byte, ttl time.Duration) string {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	return f.add(&fileLink{expires: f.now().Add(ttl), name: name, ctype: contentType, data: data})
}

// take removes and returns a live link of the wanted kind.
func (f *Files) take(tok string, upload bool) *fileLink {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.links[tok]
	if !ok || f.now().After(l.expires) || (l.upload != nil) != upload {
		return nil
	}
	delete(f.links, tok)
	return l
}

func (f *Files) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/")
	tok, name, _ := strings.Cut(rest, "/")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		l := f.take(tok, false)
		if l == nil {
			http.Error(w, "link expired or used", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", l.ctype)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(l.name)))
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, l.name, time.Time{}, bytes.NewReader(l.data))
	case http.MethodPut, http.MethodPost:
		l := f.take(tok, true)
		if l == nil {
			http.Error(w, "link expired or used", http.StatusNotFound)
			return
		}
		if name == "" {
			name = r.URL.Query().Get("name")
		}
		name = path.Base("/" + name)
		if name == "/" || name == "." {
			name = "upload"
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, l.maxBytes))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				http.Error(w, fmt.Sprintf("file larger than %d bytes", l.maxBytes), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "read upload: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := l.upload(r.Context(), name, data); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintf(w, "stored %s (%d bytes)\n", name, len(data))
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
