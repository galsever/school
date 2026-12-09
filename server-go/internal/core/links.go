package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Signer signs the 15 min links of the MCP tools with the MCP token (same HMAC as Python, so links survive a switch).
type Signer struct{ key []byte }

func NewSigner(token string) *Signer { return &Signer{key: []byte(token)} }

// Sign is hex(HMAC-SHA256(token, msg)); msg is e.g. "pdf|<dates>|<exp>" or "moodle|<what>|<exp>".
func (s *Signer) Sign(msg string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// Check verifies sig for msg and that exp (unix seconds) is not over.
func (s *Signer) Check(msg string, exp int64, sig string) bool {
	return exp >= time.Now().Unix() && hmac.Equal([]byte(sig), []byte(s.Sign(msg)))
}

// QueryInt is Python's `exp: int = 0` query parameter (bad value: 400 like FastAPI).
func QueryInt(r *http.Request, k string, def int64) (int64, error) {
	v := r.URL.Query().Get(k)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, Errf(400, "bad_request", k+": Input should be a valid integer, unable to parse string as an integer")
	}
	return n, nil
}

// QueryBool is FastAPI's bool query parsing (true/1/yes/on, false/0/no/off).
func QueryBool(r *http.Request, k string) (bool, error) {
	switch strings.ToLower(r.URL.Query().Get(k)) {
	case "", "false", "0", "no", "off", "f", "n":
		return false, nil
	case "true", "1", "yes", "on", "t", "y":
		return true, nil
	}
	return false, Errf(400, "bad_request", k+": Input should be a valid boolean, unable to interpret input")
}

// ---- uploads waiting for a submission (website drop zone and the MCP upload link) ----

const (
	MaxUpload     = 100 * 1024 * 1024
	UploadSeconds = 60 * 60
)

var uploadID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,40}$`)

// Uploads is DATA_DIR/moodle-uploads: <id>.name holds the file name, <id>.data the bytes (same as Python).
type Uploads struct{ Dir string }

// Upload is a finished upload taken for a submission.
type Upload struct {
	Name string
	Path string
}

// CleanName is the file name rule of uploads.
func CleanName(name string) string {
	n := strings.NewReplacer("/", "_", "\\", "_").Replace(strings.TrimSpace(name))
	if r := []rune(n); len(r) > 200 {
		n = string(r[:200])
	}
	return n
}

func (u *Uploads) purge() {
	entries, _ := os.ReadDir(u.Dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > UploadSeconds*time.Second {
			_ = os.Remove(filepath.Join(u.Dir, e.Name()))
		}
	}
}

// New reserves an upload: the name is kept, the bytes follow with Store.
func (u *Uploads) New(name string) (string, error) {
	name = CleanName(name)
	if name == "" {
		return "", &BadArgs{"a file name is needed"}
	}
	if err := os.MkdirAll(u.Dir, 0o700); err != nil {
		return "", err
	}
	u.purge()
	id := RandToken(18)
	return id, os.WriteFile(filepath.Join(u.Dir, id+".name"), []byte(name), 0o644)
}

// Store writes the request body as the bytes of upload id (max 100 MB) and returns the size.
func (u *Uploads) Store(id string, r *http.Request) (int64, error) {
	if !uploadID.MatchString(id) {
		return 0, Errf(404, "not_found", "Unknown or expired upload")
	}
	if _, err := os.Stat(filepath.Join(u.Dir, id+".name")); err != nil {
		return 0, Errf(404, "not_found", "Unknown or expired upload")
	}
	tooBig := Errf(400, "bad_file", fmt.Sprintf("Larger than %d MB", MaxUpload>>20))
	if r.ContentLength > MaxUpload {
		return 0, tooBig
	}
	path := filepath.Join(u.Dir, id+".data")
	f, err := os.Create(path)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r.Body, MaxUpload+1))
	f.Close()
	if err != nil {
		os.Remove(path)
		return 0, err
	}
	if n > MaxUpload {
		os.Remove(path)
		return 0, tooBig
	}
	if n == 0 {
		os.Remove(path)
		return 0, Errf(400, "bad_file", "Empty file")
	}
	return n, nil
}

// Take returns the finished uploads of ids; an unknown one is a BadArgs (Python ValueError).
func (u *Uploads) Take(ids []string) ([]Upload, error) {
	var out []Upload
	for _, id := range ids {
		unknown := &BadArgs{fmt.Sprintf("upload %s is unknown, expired or has no file yet", id)}
		if !uploadID.MatchString(id) { // checked before any file is touched: the id is part of a path
			return nil, unknown
		}
		name, data := filepath.Join(u.Dir, id+".name"), filepath.Join(u.Dir, id+".data")
		b, err1 := os.ReadFile(name)
		_, err2 := os.Stat(data)
		if err1 != nil || err2 != nil {
			return nil, unknown
		}
		out = append(out, Upload{Name: string(b), Path: data})
	}
	return out, nil
}

// Drop removes taken uploads.
func (u *Uploads) Drop(taken []Upload) {
	for _, t := range taken {
		_ = os.Remove(t.Path)
		_ = os.Remove(strings.TrimSuffix(t.Path, ".data") + ".name")
	}
}

// StrList turns a JSON list into strings (Python's str(x) per item).
func StrList(v []any) []string {
	out := make([]string, 0, len(v))
	for _, x := range v {
		out = append(out, Args{"x": x}.Str("x"))
	}
	return out
}
