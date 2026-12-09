package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
)

// APIError is an HTTP error answer {"error": Code, "detail": Detail} (docs/API.md).
type APIError struct {
	Status int
	Code   string
	Detail string
}

func (e *APIError) Error() string { return e.Detail }

// Errf builds an APIError.
func Errf(status int, code, detail string) *APIError {
	return &APIError{Status: status, Code: code, Detail: detail}
}

// HTTPError is implemented by area errors (Upstream, MoodleError, BooksError, ...) to choose their HTTP answer.
type HTTPError interface {
	error
	HTTPStatus() (status int, code, detail string)
}

// ToolError is implemented by errors that know the text an MCP tool shows for them
// (Python: "Microsoft error 404: ..." for Upstream, str(e) for Fail, MoodleError, BooksError).
type ToolError interface {
	error
	ToolText() string
}

// Fail is a tool answer the model reads as an error (Python's Fail): shown as is.
type Fail struct{ Msg string }

func (e *Fail) Error() string    { return e.Msg }
func (e *Fail) ToolText() string { return e.Msg }

// BadArgs is Python's ValueError/TypeError in a tool: shown as "Bad arguments: msg".
// Over HTTP it is a 400 bad_request.
type BadArgs struct{ Msg string }

func (e *BadArgs) Error() string    { return e.Msg }
func (e *BadArgs) ToolText() string { return "Bad arguments: " + e.Msg }
func (e *BadArgs) HTTPStatus() (int, string, string) {
	return 400, "bad_request", e.Msg
}

// ToolText is what an MCP tool shows for err.
func ToolText(err error) string {
	var te ToolError
	if errors.As(err, &te) {
		return te.ToolText()
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Detail
	}
	return Mask(err.Error())
}

var (
	maskURL   = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	maskToken = regexp.MustCompile(`[A-Za-z0-9_\-.~+/=%]{24,}`)
)

// Mask hides addresses (they can carry keys) and long token-like strings in an error text shown to the model.
func Mask(s string) string {
	s = maskURL.ReplaceAllString(s, "<url>")
	return maskToken.ReplaceAllString(s, "<hidden>")
}

// WriteJSON writes v as JSON with status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.WriteHeader(status)
	_, _ = w.Write(bytes.TrimSuffix(b.Bytes(), []byte("\n"))) // no newline, like Starlette
}

// WriteError answers err as {"error", "detail"}; unknown errors are a logged 500.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *APIError
	if errors.As(err, &ae) {
		WriteJSON(w, ae.Status, O{{"error", ae.Code}, {"detail", ae.Detail}})
		return
	}
	var he HTTPError
	if errors.As(err, &he) {
		status, code, detail := he.HTTPStatus()
		WriteJSON(w, status, O{{"error", code}, {"detail", detail}})
		return
	}
	slog.Error("request failed", "path", r.URL.Path, "err", err)
	WriteJSON(w, 500, O{{"error", "internal"}, {"detail", "Internal Server Error"}})
}

// H is a handler that returns an error; Handle turns it into an http.Handler.
type H func(w http.ResponseWriter, r *http.Request) error

func (h H) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := h(w, r); err != nil {
		WriteError(w, r, err)
	}
}

// JSONH is a handler whose result is sent as 200 JSON (nil result: 204).
func JSONH(f func(r *http.Request) (any, error)) http.Handler {
	return H(func(w http.ResponseWriter, r *http.Request) error {
		v, err := f(r)
		if err != nil {
			return err
		}
		if v == nil {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		WriteJSON(w, 200, v)
		return nil
	})
}

// Query is a required query parameter (FastAPI: 400 "name: Field required" when missing).
func Query(r *http.Request, k string) (string, error) {
	q := r.URL.Query()
	if !q.Has(k) {
		return "", Errf(400, "bad_request", k+": Field required")
	}
	return q.Get(k), nil
}

// ReadBody decodes a JSON object body into a map (FastAPI's `payload: dict = Body(...)`).
// Only a JSON content type is read (application/json or application/*+json like FastAPI): a plain HTML form cannot
// post to these routes from another site.
func ReadBody(r *http.Request) (map[string]any, error) {
	if !IsJSONType(r.Header.Get("Content-Type")) {
		return nil, Errf(400, "bad_request", ": Field required")
	}
	var m map[string]any
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<20))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, Errf(400, "bad_request", ": Field required")
	}
	return m, nil
}

// IsJSONType reports whether a Content-Type header is application/json or application/*+json.
func IsJSONType(ct string) bool {
	t, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return t == "application/json" || strings.HasPrefix(t, "application/") && strings.HasSuffix(t, "+json")
}
