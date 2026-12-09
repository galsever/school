// Package mcpkit builds MCP servers that sign callers in with an OAuth 2.1 issuer (e.g. Pocket ID) and gives them
// the parts every server needs: streamable HTTP, RFC 9728 metadata, group checks, tool helpers, single-use file
// links, a health route and an authenticating reverse proxy for MCP servers you do not write yourself.
//
// A server in a few lines:
//
//	kit, err := mcpkit.New(mcpkit.FromEnv("finance", "1.0.0"))
//	mcpkit.Add(kit, "overview", "Plan of the month", mcpkit.Read, func(ctx context.Context, in struct{ Month string }) (any, error) {
//		return plan(in.Month)
//	})
//	log.Fatal(kit.ListenAndServe(":8080"))
//
// Clients find the login on their own: an unauthenticated call gets 401 with WWW-Authenticate pointing at
// /.well-known/oauth-protected-resource<path>, which names the issuer; the token they bring must carry
// aud = Resource (RFC 8707), so a token for one server never works on another.
package mcpkit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Config describes one MCP server.
type Config struct {
	// Name and Version are what the server reports in initialize.
	Name    string
	Version string
	// Resource is the public URL of the MCP endpoint, exactly as registered at the issuer (e.g. the Pocket ID
	// API resource): https://finance.example.com/api/mcp. Its path is where the MCP handler is mounted.
	Resource string
	// Issuer is the OAuth/OIDC issuer, e.g. https://auth.example.com. Empty: only legacy tokens work.
	Issuer string
	// Groups: the caller must be in one of them (from the token or userinfo). Empty: any signed-in user.
	Groups []string
	// LegacyTokens maps a name (e.g. "calbot") to a static bearer token (24+ chars) for callers that cannot
	// sign in yet. Meant to go away; leave empty when not needed.
	LegacyTokens map[string]string
	// Instructions are sent to the client in initialize.
	Instructions string
	// Stateless serves every request without a session (no server to client messages).
	Stateless  bool
	Logger     *slog.Logger
	HTTPClient *http.Client

	// groupsUnset is set by FromEnv when MCPKIT_GROUPS is given but names no group (e.g. ","): New refuses it
	// instead of letting every signed-in user in.
	groupsUnset bool
}

// FromEnv reads a Config from MCPKIT_RESOURCE, MCPKIT_ISSUER, MCPKIT_GROUPS (comma separated),
// MCPKIT_LEGACY_TOKENS ("name=token,name2=token2") and MCPKIT_LEGACY_TOKENS_FILE (one name=token per line).
func FromEnv(name, version string) Config {
	cfg := Config{
		Name:         name,
		Version:      version,
		Resource:     os.Getenv("MCPKIT_RESOURCE"),
		Issuer:       os.Getenv("MCPKIT_ISSUER"),
		Groups:       splitList(os.Getenv("MCPKIT_GROUPS")),
		LegacyTokens: map[string]string{},
	}
	if strings.TrimSpace(os.Getenv("MCPKIT_GROUPS")) != "" && len(cfg.Groups) == 0 {
		cfg.groupsUnset = true
	}
	parsePairs(cfg.LegacyTokens, strings.Split(os.Getenv("MCPKIT_LEGACY_TOKENS"), ","))
	if f := os.Getenv("MCPKIT_LEGACY_TOKENS_FILE"); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			parsePairs(cfg.LegacyTokens, strings.Split(string(b), "\n"))
		}
	}
	return cfg
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parsePairs(dst map[string]string, lines []string) {
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) != "" {
			dst[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
}

// Kit is one MCP server with its HTTP routes.
type Kit struct {
	// Server is the go-sdk server: add tools with Add or mcp.AddTool, prompts and resources directly.
	Server *mcp.Server
	// Files hands out single-use upload and download links (mounted under <path>/files/).
	Files *Files

	cfg  Config
	auth *authenticator
	path string
	log  *slog.Logger

	fwdMu      sync.Mutex
	forwarders []*forwarder
}

// New checks the config and creates the server.
func New(cfg Config) (*Kit, error) {
	if cfg.Name == "" {
		return nil, errors.New("mcpkit: Name is required")
	}
	u, err := url.Parse(cfg.Resource)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Fragment != "" {
		return nil, fmt.Errorf("mcpkit: Resource must be the absolute http(s) URL of the MCP endpoint, got %q", cfg.Resource)
	}
	if cfg.groupsUnset {
		return nil, errors.New("mcpkit: MCPKIT_GROUPS is set but names no group")
	}
	if cfg.Issuer == "" && len(cfg.LegacyTokens) == 0 {
		return nil, errors.New("mcpkit: set Issuer (or, only for now, LegacyTokens)")
	}
	if cfg.Issuer != "" {
		iu, err := url.Parse(cfg.Issuer)
		if err != nil || iu.Scheme != "https" || iu.Host == "" {
			return nil, fmt.Errorf("mcpkit: Issuer must be an https URL, got %q", cfg.Issuer)
		}
	}
	for name, tok := range cfg.LegacyTokens {
		if len(tok) < 24 {
			return nil, fmt.Errorf("mcpkit: legacy token %q is shorter than 24 characters", name)
		}
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		path = "/mcp"
	}
	k := &Kit{
		Server: mcp.NewServer(&mcp.Implementation{Name: cfg.Name, Version: cfg.Version}, &mcp.ServerOptions{Instructions: cfg.Instructions, Logger: log}),
		cfg:    cfg,
		auth:   newAuthenticator(cfg),
		path:   path,
		log:    log,
	}
	k.Files = newFiles(strings.TrimRight(cfg.Resource, "/") + "/files")
	return k, nil
}

// Protect wraps any handler with the same sign-in and group check as the MCP endpoint.
func (k *Kit) Protect(h http.Handler) http.Handler { return k.auth.middleware(h) }

// Mount adds the server's routes to mux: the MCP endpoint, its file links, the RFC 9728 metadata and /healthz.
// Use it when the app serves other routes too; Handler is the stand-alone version.
func (k *Kit) Mount(mux *http.ServeMux) {
	k.mountWith(mux, mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return k.Server }, &mcp.StreamableHTTPOptions{
		Stateless: k.cfg.Stateless,
		Logger:    k.log,
	}))
}

func (k *Kit) mountWith(mux *http.ServeMux, mcpHandler http.Handler) {
	_, wk := metadataURL(k.cfg.Resource)
	meta := k.auth.metadataHandler()
	mux.Handle(wk, meta)
	if wk != "/.well-known/oauth-protected-resource" {
		mux.Handle("/.well-known/oauth-protected-resource", meta)
	}
	mux.Handle(k.path, k.Protect(mcpHandler))
	mux.Handle(k.path+"/files/", http.StripPrefix(k.path+"/files", k.Files))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok\n"))
	})
}

// Handler is the whole server as one http.Handler.
func (k *Kit) Handler() http.Handler {
	mux := http.NewServeMux()
	k.Mount(mux)
	return mux
}

// ListenAndServe serves Handler on addr until SIGINT/SIGTERM, then drains for up to 10 seconds.
func (k *Kit) ListenAndServe(addr string) error {
	defer k.Close()
	return Serve(addr, k.Handler(), k.log)
}

// Serve runs h on addr with sane timeouts and a graceful stop on SIGINT/SIGTERM.
func Serve(addr string, h http.Handler, log *slog.Logger) error {
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	if log != nil {
		log.Info("mcpkit listening", "addr", addr)
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shut)
}
