package mcpkit

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Identity is who called: a person signed in at the issuer, or a legacy static token.
type Identity struct {
	Subject  string
	Email    string
	Name     string
	Groups   []string
	ClientID string
	// Legacy is the name of the static token used (e.g. "calbot"); empty for an OAuth login.
	Legacy string
}

// InGroup reports whether the caller is in one of the groups.
func (id *Identity) InGroup(groups ...string) bool {
	for _, g := range groups {
		if slices.Contains(id.Groups, g) {
			return true
		}
	}
	return false
}

type identityKey struct{}

// IdentityFrom returns the caller of a request or tool call, nil outside an authenticated request.
func IdentityFrom(ctx context.Context) *Identity {
	if id, ok := ctx.Value(identityKey{}).(*Identity); ok {
		return id
	}
	if ti := auth.TokenInfoFromContext(ctx); ti != nil {
		if id, ok := ti.Extra["identity"].(*Identity); ok {
			return id
		}
	}
	return nil
}

// authenticator checks bearer tokens: RFC 9068 JWT access tokens of the issuer whose aud names this resource,
// plus optional legacy static tokens. Groups come from the token or, when it has none, from userinfo (cached).
type authenticator struct {
	issuer   string
	resource string
	groups   []string
	legacy   map[string][32]byte
	client   *http.Client
	now      func() time.Time

	discoverMu  sync.Mutex
	keys        *keySet
	userinfoURL string
	// discoverErr and discoverAt keep a failed discovery for discoverRetry, so bad tokens do not each
	// trigger a request to the issuer while it is down.
	discoverErr error
	discoverAt  time.Time

	cacheMu sync.Mutex
	cache   map[[32]byte]cachedGroups
}

type cachedGroups struct {
	groups  []string
	email   string
	name    string
	expires time.Time
}

func trimSlash(s string) string { return strings.TrimRight(s, "/") }

func newAuthenticator(cfg Config) *authenticator {
	// Hashed, so the compare takes the same time whatever the length of the sent token.
	legacy := map[string][32]byte{}
	for name, tok := range cfg.LegacyTokens {
		if len(tok) >= 24 {
			legacy[name] = sha256.Sum256([]byte(tok))
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &authenticator{
		issuer:   trimSlash(cfg.Issuer),
		resource: trimSlash(cfg.Resource),
		groups:   cfg.Groups,
		legacy:   legacy,
		client:   client,
		now:      time.Now,
		cache:    map[[32]byte]cachedGroups{},
	}
}

// discover reads the issuer's OpenID configuration once (retried on the next request after a failure).
func (a *authenticator) discover(ctx context.Context) (*keySet, string, error) {
	a.discoverMu.Lock()
	defer a.discoverMu.Unlock()
	if a.keys != nil {
		return a.keys, a.userinfoURL, nil
	}
	if a.discoverErr != nil && a.now().Sub(a.discoverAt) < discoverRetry {
		return nil, "", a.discoverErr
	}
	ks, ui, err := a.discoverOnce(ctx)
	if err != nil {
		a.discoverErr, a.discoverAt = err, a.now()
		return nil, "", err
	}
	a.keys, a.userinfoURL, a.discoverErr = ks, ui, nil
	return ks, ui, nil
}

// discoverRetry is how long a failed issuer discovery is reused before the next try.
const discoverRetry = 15 * time.Second

func (a *authenticator) discoverOnce(ctx context.Context) (*keySet, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, "", err
	}
	res, err := a.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("issuer discovery: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("issuer discovery: HTTP %d", res.StatusCode)
	}
	var meta struct {
		Issuer   string `json:"issuer"`
		JWKSURI  string `json:"jwks_uri"`
		Userinfo string `json:"userinfo_endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&meta); err != nil {
		return nil, "", fmt.Errorf("issuer discovery: %w", err)
	}
	if trimSlash(meta.Issuer) != a.issuer || meta.JWKSURI == "" {
		return nil, "", errors.New("issuer discovery: issuer mismatch or no jwks_uri")
	}
	return newKeySet(meta.JWKSURI, a.client), meta.Userinfo, nil
}

func (a *authenticator) legacyName(token string) string {
	got := sha256.Sum256([]byte(token))
	found := ""
	for name, want := range a.legacy {
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			found = name
		}
	}
	return found
}

// verify is the go-sdk TokenVerifier. A bad token unwraps to auth.ErrInvalidToken (401 + WWW-Authenticate).
func (a *authenticator) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	if name := a.legacyName(token); name != "" {
		id := &Identity{Subject: "legacy:" + name, Legacy: name, Groups: a.groups}
		return &auth.TokenInfo{UserID: id.Subject, Expiration: a.now().Add(time.Hour), Extra: map[string]any{"identity": id}}, nil
	}
	if a.issuer == "" {
		return nil, fmt.Errorf("%w: no issuer configured", auth.ErrInvalidToken)
	}
	ks, userinfo, err := a.discover(ctx)
	if err != nil {
		return nil, err
	}
	c, err := verifyJWT(ctx, token, ks)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
	}
	now := a.now()
	switch {
	case trimSlash(c.Iss) != a.issuer:
		return nil, fmt.Errorf("%w: wrong issuer", auth.ErrInvalidToken)
	case !slices.ContainsFunc(c.Aud, func(s string) bool { return trimSlash(s) == a.resource }):
		return nil, fmt.Errorf("%w: token is not for %s", auth.ErrInvalidToken, a.resource)
	case c.Exp == 0 || now.After(time.Unix(c.Exp, 0).Add(30*time.Second)):
		return nil, fmt.Errorf("%w: token expired", auth.ErrInvalidToken)
	case c.Nbf != 0 && now.Add(30*time.Second).Before(time.Unix(c.Nbf, 0)):
		return nil, fmt.Errorf("%w: token not valid yet", auth.ErrInvalidToken)
	case c.Sub == "":
		return nil, fmt.Errorf("%w: token has no subject", auth.ErrInvalidToken)
	}
	id := &Identity{Subject: c.Sub, Email: c.Email, Name: c.Name, Groups: c.Groups, ClientID: c.ClientID}
	if len(a.groups) > 0 && len(id.Groups) == 0 && userinfo != "" {
		g, err := a.userinfoGroups(ctx, token, userinfo, time.Unix(c.Exp, 0))
		if err != nil {
			return nil, err
		}
		id.Groups, id.Email, id.Name = g.groups, firstNonEmpty(id.Email, g.email), firstNonEmpty(id.Name, g.name)
	}
	return &auth.TokenInfo{
		Scopes:     strings.Fields(c.Scope),
		Expiration: time.Unix(c.Exp, 0),
		UserID:     c.Sub,
		Extra:      map[string]any{"identity": id},
	}, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// userinfoGroups asks the issuer's userinfo endpoint for the caller's groups, cached per token until it expires.
func (a *authenticator) userinfoGroups(ctx context.Context, token, url string, exp time.Time) (cachedGroups, error) {
	key := sha256.Sum256([]byte(token))
	now := a.now()
	a.cacheMu.Lock()
	if g, ok := a.cache[key]; ok && now.Before(g.expires) {
		a.cacheMu.Unlock()
		return g, nil
	}
	for k, g := range a.cache {
		if !now.Before(g.expires) {
			delete(a.cache, k)
		}
	}
	a.cacheMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return cachedGroups{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return cachedGroups{}, fmt.Errorf("userinfo: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized {
		return cachedGroups{}, fmt.Errorf("%w: userinfo refused the token", auth.ErrInvalidToken)
	}
	if res.StatusCode != http.StatusOK {
		return cachedGroups{}, fmt.Errorf("userinfo: HTTP %d", res.StatusCode)
	}
	var info struct {
		Email  string   `json:"email"`
		Name   string   `json:"name"`
		Groups []string `json:"groups"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&info); err != nil {
		return cachedGroups{}, fmt.Errorf("userinfo: %w", err)
	}
	g := cachedGroups{groups: info.Groups, email: info.Email, name: info.Name, expires: exp}
	if max := now.Add(15 * time.Minute); g.expires.After(max) {
		g.expires = max
	}
	a.cacheMu.Lock()
	a.cache[key] = g
	a.cacheMu.Unlock()
	return g, nil
}

// metadataURL is where this resource's RFC 9728 metadata lives: the origin plus the well-known path plus the resource path.
func metadataURL(resource string) (string, string) {
	origin, path := resource, ""
	if i := strings.Index(resource, "://"); i >= 0 {
		if j := strings.Index(resource[i+3:], "/"); j >= 0 {
			origin, path = resource[:i+3+j], resource[i+3+j:]
		}
	}
	wk := "/.well-known/oauth-protected-resource" + trimSlash(path)
	return origin + wk, wk
}

// middleware wraps h: 401 with WWW-Authenticate (resource_metadata) without a valid token, 403 outside the groups.
func (a *authenticator) middleware(h http.Handler) http.Handler {
	full, _ := metadataURL(a.resource)
	bearer := auth.RequireBearerToken(a.verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: full, ClockSkew: 30 * time.Second})
	return bearer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := IdentityFrom(r.Context())
		if id == nil {
			http.Error(w, "no identity", http.StatusUnauthorized)
			return
		}
		if len(a.groups) > 0 && id.Legacy == "" && !id.InGroup(a.groups...) {
			http.Error(w, "forbidden: not in an allowed group", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	}))
}

// metadataHandler serves the RFC 9728 document that points clients at the issuer.
func (a *authenticator) metadataHandler() http.Handler {
	return auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               a.resource,
		AuthorizationServers:   []string{a.issuer},
		ScopesSupported:        []string{"openid", "profile", "email", "groups"},
		BearerMethodsSupported: []string{"header"},
	})
}
