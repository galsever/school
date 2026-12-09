package mcpkit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Kind tells clients what a tool does, so they can allow reads and ask before writes.
type Kind int

const (
	// Read only reads.
	Read Kind = iota
	// Write changes something that can be changed back.
	Write
	// Destructive deletes or sends something that cannot be taken back (mail, payment, delete).
	Destructive
)

func (k Kind) annotations() *mcp.ToolAnnotations {
	f := false
	t := true
	switch k {
	case Read:
		return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &f}
	case Write:
		return &mcp.ToolAnnotations{DestructiveHint: &f, OpenWorldHint: &f}
	default:
		return &mcp.ToolAnnotations{DestructiveHint: &t, OpenWorldHint: &f}
	}
}

// UserError is an error the caller should see as the tool result (bad input, not found), not as a crash.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

// Failf returns a UserError.
func Failf(format string, args ...any) error { return &UserError{Msg: fmt.Sprintf(format, args...)} }

// Text is a tool result shown as plain text (not JSON-encoded).
type Text string

// Add registers a tool. The input schema comes from In (json and jsonschema struct tags); the handler returns
// a value that is sent as JSON text (a Text or string as is), or an error that becomes an error result.
// Every error is shown to the caller: wrap internal ones in a plain message when they could leak details.
func Add[In any](k *Kit, name, description string, kind Kind, h func(ctx context.Context, in In) (any, error)) {
	mcp.AddTool(k.Server, &mcp.Tool{Name: name, Description: description, Annotations: kind.annotations()},
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			if id := identityOf(req); id != nil {
				ctx = context.WithValue(ctx, identityKey{}, id)
			}
			out, err := h(ctx, in)
			if err != nil {
				var ue *UserError
				msg := err.Error()
				if errors.As(err, &ue) {
					msg = ue.Msg
				}
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
			}
			return Result(out), nil, nil
		})
}

// Result turns a value into a tool result: Text/string as is, a *mcp.CallToolResult unchanged, else JSON.
func Result(v any) *mcp.CallToolResult {
	switch x := v.(type) {
	case *mcp.CallToolResult:
		return x
	case Text:
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(x)}}}
	case string:
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: x}}}
	case nil:
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "encode result: " + err.Error()}}}
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

// identityOf reads the caller from the request's token info (set by the auth middleware on the HTTP request).
func identityOf(req *mcp.CallToolRequest) *Identity {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil
	}
	id, _ := req.Extra.TokenInfo.Extra["identity"].(*Identity)
	return id
}
