package handler

import (
	"context"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ToolLog protokolliert jeden Tool-Aufruf: Connector, Tool, Dauer und ggf. die Fehlermeldung.
// Argumente und Inhalte (Mails, Dateien) werden bewusst nicht geloggt.
func ToolLog(connector string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, req)
			}
			name := ""
			if r, ok := req.(*mcp.CallToolRequest); ok && r.Params != nil {
				name = r.Params.Name
			}
			start := time.Now()
			res, err := next(ctx, method, req)
			ms := time.Since(start).Milliseconds()
			switch {
			case err != nil:
				slog.Error("TOOL", "connector", connector, "tool", name, "ms", ms, "err", err)
			default:
				if r, ok := res.(*mcp.CallToolResult); ok && r.IsError {
					msg := ""
					if len(r.Content) > 0 {
						if t, ok := r.Content[0].(*mcp.TextContent); ok {
							msg = truncate(t.Text, 300)
						}
					}
					slog.Warn("TOOL", "connector", connector, "tool", name, "ms", ms, "fehler", msg)
				} else {
					slog.Info("TOOL", "connector", connector, "tool", name, "ms", ms, "ok", true)
				}
			}
			return res, err
		}
	}
}
