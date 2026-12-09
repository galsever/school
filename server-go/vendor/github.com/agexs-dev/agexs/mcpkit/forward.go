package mcpkit

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Upstream is another MCP server whose tools a Kit offers as its own, under a name prefix.
type Upstream struct {
	// Prefix goes in front of every tool name ("logs" makes "query" into "logs_query").
	Prefix string
	// URL is the upstream's streamable HTTP endpoint.
	URL string
	// Headers are sent upstream on every request (e.g. its own Basic auth); the caller's token never is.
	Headers http.Header
	// Describe is put in front of every tool description ("Srino server logs: "), so the model knows which one.
	Describe string
}

type headerRT struct {
	base    http.RoundTripper
	headers http.Header
}

func (h headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.headers {
		r.Header[http.CanonicalHeaderKey(k)] = v
	}
	return h.base.RoundTrip(r)
}

type forwarder struct {
	kit *Kit
	up  Upstream

	mu      sync.Mutex
	session *mcp.ClientSession
}

// Forward offers the upstream's tools on this server. It connects now and lists the tools; when the upstream is
// down, it keeps retrying in the background (every 30 s) and adds the tools once it answers. Tool calls reconnect
// on their own after the upstream restarted.
func (k *Kit) Forward(up Upstream) {
	f := k.newForwarder(up)
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := f.sync(ctx)
			cancel()
			if err == nil {
				return
			}
			k.log.Warn("mcpkit forward: upstream not ready", "prefix", up.Prefix, "err", err)
			time.Sleep(30 * time.Second)
		}
	}()
}

// ForwardNow is Forward that waits for the first tool list (for tests and servers that must not start half).
func (k *Kit) ForwardNow(ctx context.Context, up Upstream) error {
	return k.newForwarder(up).sync(ctx)
}

func (k *Kit) newForwarder(up Upstream) *forwarder {
	f := &forwarder{kit: k, up: up}
	k.fwdMu.Lock()
	k.forwarders = append(k.forwarders, f)
	k.fwdMu.Unlock()
	return f
}

// Close ends the connections to forwarded upstreams.
func (k *Kit) Close() {
	k.fwdMu.Lock()
	fs := k.forwarders
	k.fwdMu.Unlock()
	for _, f := range fs {
		f.mu.Lock()
		cs := f.session
		f.session = nil
		f.mu.Unlock()
		if cs != nil {
			_ = cs.Close()
		}
	}
}

func (f *forwarder) connect(ctx context.Context) (*mcp.ClientSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.session != nil {
		return f.session, nil
	}
	client := mcp.NewClient(&mcp.Implementation{Name: f.kit.cfg.Name + "-gateway", Version: f.kit.cfg.Version}, nil)
	base := http.DefaultTransport
	if f.kit.cfg.HTTPClient != nil && f.kit.cfg.HTTPClient.Transport != nil {
		base = f.kit.cfg.HTTPClient.Transport
	}
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   f.up.URL,
		HTTPClient: &http.Client{Transport: headerRT{base: base, headers: f.up.Headers}},
	}, nil)
	if err != nil {
		return nil, err
	}
	f.session = cs
	return cs, nil
}

func (f *forwarder) drop(cs *mcp.ClientSession) {
	f.mu.Lock()
	if f.session == cs {
		f.session = nil
	}
	f.mu.Unlock()
	_ = cs.Close()
}

func (f *forwarder) sync(ctx context.Context) error {
	cs, err := f.connect(ctx)
	if err != nil {
		return err
	}
	var tools []*mcp.Tool
	for t, err := range cs.Tools(ctx, nil) {
		if err != nil {
			f.drop(cs)
			return err
		}
		tools = append(tools, t)
	}
	for _, t := range tools {
		f.add(t)
	}
	f.kit.log.Info("mcpkit forward: tools added", "prefix", f.up.Prefix, "count", len(tools))
	return nil
}

func (f *forwarder) add(t *mcp.Tool) {
	orig := t.Name
	nt := *t
	nt.Name = f.up.Prefix + "_" + orig
	if f.up.Describe != "" {
		nt.Description = strings.TrimSpace(f.up.Describe + " " + t.Description)
	}
	if nt.InputSchema == nil {
		nt.InputSchema = map[string]any{"type": "object"}
	}
	nt.OutputSchema = nil
	f.kit.Server.AddTool(&nt, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var args any
		if raw := req.Params.Arguments; len(raw) > 0 {
			args = raw
		}
		res, err := f.call(ctx, orig, args)
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("%s is unreachable: %v", f.up.Prefix, err)}}}, nil
		}
		return res, nil
	})
}

// call runs the tool upstream; on a transport error it reconnects once (upstream restarted, session gone).
func (f *forwarder) call(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	for attempt := 0; ; attempt++ {
		cs, err := f.connect(ctx)
		if err != nil {
			return nil, err
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err == nil {
			return res, nil
		}
		f.drop(cs)
		if attempt == 1 || ctx.Err() != nil {
			return nil, err
		}
	}
}
