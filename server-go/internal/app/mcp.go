package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/agexs-dev/agexs/mcpkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/galsever/school/server-go/internal/core"
)

const maxMCPBody = 16 << 20

// mcpEndpoint is /api/mcp: mcpkit's token check, then the transport answers the Python server gave where the
// go-sdk differs (any Accept, DELETE 204, JSON-RPC errors for parse errors, unknown methods and unknown tools),
// then the go-sdk handler.
func mcpEndpoint(kit *mcpkit.Kit, sdk http.Handler, tools map[string]int) http.Handler {
	front := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g, ok := r.Context().Value(guardKey{}).(*authGuard); ok {
			g.passed = true
		}
		switch r.Method {
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent) // no sessions to end
			return
		case http.MethodPost:
		default:
			sdk.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPBody))
		if err != nil || !json.Valid(body) {
			rpcError(w, http.StatusBadRequest, nil, -32700, "Parse error")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 && trimmed[0] == '{' && json.Unmarshal(body, &m) == nil && len(m.ID) > 0 && string(m.ID) != "null" {
			switch m.Method {
			case "initialize", "ping", "tools/list", "logging/setLevel": // the go-sdk advertises logging in initialize
			case "tools/call":
				if _, ok := tools[m.Params.Name]; !ok {
					rpcError(w, http.StatusOK, m.ID, -32602, "Unknown tool")
					return
				}
			default:
				rpcError(w, http.StatusOK, m.ID, -32601, "Method not found")
				return
			}
		}
		sdk.ServeHTTP(w, r)
	})
	protected := kit.Protect(front)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(originHeader, core.RequestOrigin(r))
		if r.Method == http.MethodPost {
			// Python answered JSON whatever the Accept header; the go-sdk wants both types listed
			if r.Header.Get("Content-Type") == "" { // Python read the body as JSON whatever the type
				r.Header.Set("Content-Type", "application/json")
			}
			acc := r.Header.Get("Accept")
			if !strings.Contains(acc, "application/json") || !strings.Contains(acc, "text/event-stream") {
				r.Header.Set("Accept", "application/json, text/event-stream")
			}
		}
		g := &authGuard{ResponseWriter: w}
		protected.ServeHTTP(g, r.WithContext(context.WithValue(r.Context(), guardKey{}, g)))
	})
}

func rpcError(w http.ResponseWriter, status int, id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	core.WriteJSON(w, status, core.O{{K: "jsonrpc", V: "2.0"}, {K: "id", V: id}, {K: "error", V: core.O{{K: "code", V: code}, {K: "message", V: msg}}}})
}

type guardKey struct{}

// authGuard turns a 500 of the token check (the issuer could not be asked) into a 503 with a clear text.
type authGuard struct {
	http.ResponseWriter
	passed  bool // the token check let the request through
	swallow bool
}

func (g *authGuard) WriteHeader(code int) {
	if !g.passed && code == http.StatusInternalServerError {
		g.swallow = true
		g.ResponseWriter.Header().Set("Content-Type", "text/plain; charset=utf-8")
		g.ResponseWriter.Header().Set("Retry-After", "15")
		g.ResponseWriter.WriteHeader(http.StatusServiceUnavailable)
		_, _ = g.ResponseWriter.Write([]byte("The login service cannot be reached to check this token; try again shortly.\n"))
		return
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *authGuard) Write(b []byte) (int, error) {
	if g.swallow {
		return len(b), nil
	}
	return g.ResponseWriter.Write(b)
}

func (g *authGuard) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// toolOrder lists tools in the Python order (the go-sdk sorts them by name).
func toolOrder(order map[string]int) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if lr, ok := res.(*mcp.ListToolsResult); ok && err == nil && method == "tools/list" {
				sort.SliceStable(lr.Tools, func(i, j int) bool { return order[lr.Tools[i].Name] < order[lr.Tools[j].Name] })
			}
			return res, err
		}
	}
}
