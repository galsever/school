# mcpkit

Go package for MCP servers that sign callers in with an OAuth issuer (Pocket ID or any OIDC provider with RFC 9068
JWT access tokens and RFC 8707 resources). Import `github.com/agexs-dev/agexs/mcpkit`.

```go
kit, err := mcpkit.New(mcpkit.FromEnv("finance", version))
if err != nil { log.Fatal(err) }
mcpkit.Add(kit, "month_summary", "Summary of one month", mcpkit.Read, func(ctx context.Context, in struct {
	Month string `json:"month" jsonschema:"YYYY-MM"`
}) (any, error) {
	return summary(ctx, in.Month)
})
log.Fatal(kit.ListenAndServe(":8080"))
```

What a server gets:

- `POST <path>`: streamable HTTP MCP (go-sdk), only with a valid token, else 401 with
  `WWW-Authenticate: Bearer resource_metadata=...`, so clients (agexs code, Claude Code) find the login themselves.
- `/.well-known/oauth-protected-resource<path>`: RFC 9728 metadata naming the issuer.
- Token check: signature via the issuer's JWKS, `iss`, `exp`, and `aud` must contain `MCPKIT_RESOURCE` (a token for
  another server is refused). Groups come from the token or the issuer's userinfo (cached per token, max 15 min).
- `MCPKIT_GROUPS`: caller must be in one of them (403 otherwise). Empty: any signed-in user of the issuer.
- Legacy static tokens (`MCPKIT_LEGACY_TOKENS_FILE`, `name=token` per line, 24+ chars) for callers that cannot sign in
  yet; `mcpkit.IdentityFrom(ctx).Legacy` names them.
- `kit.Files.UploadLink` / `DownloadLink`: single-use links under `<path>/files/` (`curl -T file <url>`).
- `/healthz`, graceful stop on SIGTERM.
- `mcpkit.Read`, `Write`, `Destructive` set the MCP tool annotations agexs code uses for "Ask on writes".
- `mcpkit.Failf(...)`: an error the caller sees as the tool result.

Bundling (one MCP per category): `kit.Forward(mcpkit.Upstream{Prefix: "logs", URL: ..., Headers: ...})` offers another
MCP server's tools on this one as `logs_<tool>` (retries in the background while it is down, reconnects after restarts).

Servers you do not write yourself, alone: `cmd/mcp-proxy` (or `kit.ProxyHandler`) puts the same sign-in in front and
forwards to `MCPKIT_UPSTREAM` with `MCPKIT_UPSTREAM_HEADERS_FILE` (`Header: value` per line) instead of the caller's
token.

## Adding a server at the issuer (Pocket ID)

1. Admin: APIs > new API, resource = the exact public MCP URL (`MCPKIT_RESOURCE`, cannot be changed later).
2. Grant the client the clients log in with (user-delegated access).
3. The client's allowed groups must include the groups of `MCPKIT_GROUPS`.

In agexs code: add the server as a custom connector with that client id, then Connect.
