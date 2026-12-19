// Package audit records every tool call as one JSON line, so a human can see
// afterwards exactly what an agent looked at. See docs/adr/0006-audit-log.md.
package audit

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/SoufianAy/kubewitness/internal/redact"
)

// Entry is one audit record. Field names are part of the public contract.
type Entry struct {
	Time       time.Time `json:"time"`
	Session    string    `json:"session,omitempty"`
	Client     string    `json:"client,omitempty"`
	Tool       string    `json:"tool"`
	Arguments  any       `json:"arguments,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	Outcome    string    `json:"outcome"` // ok | tool_error | protocol_error
	Error      string    `json:"error,omitempty"`
}

// Logger writes entries as JSON lines. It is safe for concurrent use.
type Logger struct {
	mu  sync.Mutex
	enc *json.Encoder
}

// New returns a Logger writing to w. A nil w disables auditing.
func New(w io.Writer) *Logger {
	if w == nil {
		return nil
	}
	return &Logger{enc: json.NewEncoder(w)}
}

// Write records e. Errors are ignored: auditing must never break a call,
// and the writer is a local file or stderr.
func (l *Logger) Write(e Entry) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_ = l.enc.Encode(e)
}

// Middleware returns MCP receiving middleware that audits tools/call.
func (l *Logger) Middleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			call, ok := req.(*mcp.CallToolRequest)
			if l == nil || !ok {
				return next(ctx, method, req)
			}

			start := time.Now()
			res, err := next(ctx, method, req)

			e := Entry{
				Time:       start.UTC(),
				Tool:       call.Params.Name,
				Arguments:  redactedArgs(call.Params.Arguments),
				DurationMS: time.Since(start).Milliseconds(),
				Outcome:    "ok",
			}
			if s := call.Session; s != nil {
				e.Session = s.ID()
				if p := s.InitializeParams(); p != nil && p.ClientInfo != nil {
					e.Client = p.ClientInfo.Name
				}
			}
			switch {
			case err != nil:
				e.Outcome, e.Error = "protocol_error", err.Error()
			case isToolError(res):
				e.Outcome = "tool_error"
				e.Error = firstText(res.(*mcp.CallToolResult))
			}
			l.Write(e)
			return res, err
		}
	}
}

func isToolError(res mcp.Result) bool {
	r, ok := res.(*mcp.CallToolResult)
	return ok && r != nil && r.IsError
}

func firstText(r *mcp.CallToolResult) string {
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			if len(t.Text) > 500 {
				return t.Text[:500]
			}
			return t.Text
		}
	}
	return ""
}

// redactedArgs returns the call arguments with secrets removed. Redaction can
// break JSON syntax (a quoted value becomes a bare placeholder); the audit
// line then keeps the arguments as a string instead of dropping them.
func redactedArgs(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	s := redact.Text(string(raw))
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	return s
}
