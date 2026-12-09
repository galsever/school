package mcpkit

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
)

// ProxyHandler serves the kit's routes (metadata, /healthz, sign-in and group check) in front of an MCP server
// you do not write yourself: every call that passes is forwarded to upstream, with the caller's Authorization
// removed and the given headers (e.g. the upstream's own Basic auth) set instead. Streams (SSE) pass through.
// The caller is passed on in X-Mcpkit-User (email, else subject or legacy:<name>) for the upstream's logs.
func (k *Kit) ProxyHandler(upstream string, headers http.Header) (http.Handler, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("mcpkit: upstream must be an http(s) URL, got %q", upstream)
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = u.Scheme
			pr.Out.URL.Host = u.Host
			pr.Out.URL.Path = u.Path
			pr.Out.URL.RawPath = u.RawPath
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = u.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Cookie")
			for name, vals := range headers {
				pr.Out.Header[http.CanonicalHeaderKey(name)] = vals
			}
			if id := IdentityFrom(pr.In.Context()); id != nil {
				who := id.Email
				if who == "" {
					who = id.Subject
				}
				pr.Out.Header.Set("X-Mcpkit-User", who)
			}
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			k.log.Warn("mcpkit proxy: upstream failed", "err", err)
			http.Error(w, "upstream MCP server unreachable", http.StatusBadGateway)
		},
	}
	mux := http.NewServeMux()
	k.mountWith(mux, rp)
	return mux, nil
}
