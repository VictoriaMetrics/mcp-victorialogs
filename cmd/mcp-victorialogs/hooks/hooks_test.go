package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/VictoriaMetrics/metrics"
)

// captureLogs sets a JSON slog default logger with the given level for the duration of the test
// and returns the buffer the logs are written to.
func captureLogs(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func parseLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
	}
	entry := map[string]any{}
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("failed to parse log line %q: %v", lines[0], err)
	}
	return entry
}

func TestLoggerHooksPayloads(t *testing.T) {
	ctx := context.Background()
	message := &mcp.ListResourcesRequest{}
	// large result, similar to resources/list with the embedded documentation index
	result := &mcp.ListResourcesResult{
		Resources: []mcp.Resource{mcp.NewResource("docs://"+strings.Repeat("a", 1<<20), "doc")},
	}

	hooks := NewLoggerHooks()
	calls := []struct {
		name         string
		call         func()
		level        string
		payloadKeys  []string
		requiredKeys []string
	}{
		{
			name:         "request received",
			call:         func() { hooks.OnBeforeAny[0](ctx, 1, mcp.MethodResourcesList, message) },
			level:        "INFO",
			payloadKeys:  []string{"message"},
			requiredKeys: []string{"request_id", "session_id", "method"},
		},
		{
			name:         "request succeeded",
			call:         func() { hooks.OnSuccess[0](ctx, 1, mcp.MethodResourcesList, message, result) },
			level:        "INFO",
			payloadKeys:  []string{"message", "result"},
			requiredKeys: []string{"request_id", "session_id", "method"},
		},
		{
			name:         "request failed",
			call:         func() { hooks.OnError[0](ctx, 1, mcp.MethodResourcesList, message, errors.New("boom")) },
			level:        "ERROR",
			payloadKeys:  []string{"message"},
			requiredKeys: []string{"request_id", "session_id", "method", "error"},
		},
	}

	for _, c := range calls {
		t.Run(c.name+" at info level", func(t *testing.T) {
			buf := captureLogs(t, slog.LevelInfo)
			c.call()
			entry := parseLogLine(t, buf)
			if entry["level"] != c.level {
				t.Fatalf("expected level %s, got %v", c.level, entry["level"])
			}
			for _, k := range c.requiredKeys {
				if _, ok := entry[k]; !ok {
					t.Fatalf("expected key %q in log entry %v", k, entry)
				}
			}
			for _, k := range c.payloadKeys {
				if _, ok := entry[k]; ok {
					t.Fatalf("unexpected payload key %q at info level", k)
				}
			}
			if buf.Len() > 1024 {
				t.Fatalf("expected small log line at info level, got %d bytes", buf.Len())
			}
		})

		t.Run(c.name+" at debug level", func(t *testing.T) {
			buf := captureLogs(t, slog.LevelDebug)
			c.call()
			entry := parseLogLine(t, buf)
			if entry["level"] != c.level {
				t.Fatalf("expected level %s, got %v", c.level, entry["level"])
			}
			for _, k := range append(c.requiredKeys, c.payloadKeys...) {
				if k == "request_id" {
					continue
				}
				v, ok := entry[k].(string)
				if !ok {
					t.Fatalf("expected string key %q in log entry", k)
				}
				if k == "result" && !strings.Contains(v, `"resources"`) {
					t.Fatalf("expected marshaled result, got %q", v[:min(len(v), 100)])
				}
			}
		})
	}
}

func TestWithPayload(t *testing.T) {
	ctx := context.Background()
	base := []any{"method", "tools/list"}

	captureLogs(t, slog.LevelInfo)
	if got := withPayload(ctx, base, "message", map[string]int{"a": 1}); len(got) != len(base) {
		t.Fatalf("expected args unchanged at info level, got %v", got)
	}

	captureLogs(t, slog.LevelDebug)
	got := withPayload(ctx, base, "message", map[string]int{"a": 1}, "result", nil)
	want := []any{"method", "tools/list", "message", `{"a":1}`, "result", ""}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
}

func TestMergeKeepsEveryHookKind(t *testing.T) {
	// Fill every hook slice of two Hooks values with one no-op callback each.
	fill := func() *server.Hooks {
		h := &server.Hooks{}
		v := reflect.ValueOf(h).Elem()
		for i := range v.NumField() {
			field := v.Field(i)
			if field.Kind() != reflect.Slice {
				continue
			}
			fn := reflect.MakeFunc(field.Type().Elem(), func([]reflect.Value) []reflect.Value { return nil })
			field.Set(reflect.Append(field, fn))
		}
		return h
	}

	merged := Merge(fill(), nil, fill())
	v := reflect.ValueOf(merged).Elem()
	for i := range v.NumField() {
		if field := v.Field(i); field.Kind() == reflect.Slice && field.Len() != 2 {
			t.Errorf("%s has %d hooks after merge, want 2", v.Type().Field(i).Name, field.Len())
		}
	}
}

func TestMetricsHooksEscapeLabelValues(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		value   string
		escaped string
	}{
		{
			name:    "plain value",
			value:   "client-1.0",
			escaped: "client-1.0",
		},
		{
			name:    "double quote, backslash and line feed",
			value:   "a\"b\\c\nd",
			escaped: `a\"b\\c\nd`,
		},
		{
			name:    "trailing backslash",
			value:   `a\`,
			escaped: `a\\`,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ms := metrics.NewSet()
			hooks := New(ms)

			initialize := &mcp.InitializeRequest{}
			initialize.Params.ClientInfo = mcp.Implementation{Name: c.value, Version: c.value}
			callTool := &mcp.CallToolRequest{}
			callTool.Params.Name = c.value
			getPrompt := &mcp.GetPromptRequest{}
			getPrompt.Params.Name = c.value
			readResource := &mcp.ReadResourceRequest{}
			readResource.Params.URI = c.value

			hooks.OnAfterInitialize[0](ctx, 1, initialize, &mcp.InitializeResult{})
			hooks.OnAfterCallTool[0](ctx, 1, callTool, &mcp.CallToolResult{IsError: true})
			hooks.OnAfterGetPrompt[0](ctx, 1, getPrompt, &mcp.GetPromptResult{})
			hooks.OnAfterReadResource[0](ctx, 1, readResource, &mcp.ReadResourceResult{})
			hooks.OnError[0](ctx, 1, mcp.MCPMethod(c.value), nil, errors.New(c.value))

			var buf bytes.Buffer
			ms.WritePrometheus(&buf)
			got := buf.String()
			for _, want := range []string{
				`mcp_victorialogs_initialize_total{client_name="` + c.escaped + `",client_version="` + c.escaped + `"} 1`,
				`mcp_victorialogs_call_tool_total{name="` + c.escaped + `",is_error="true"} 1`,
				`mcp_victorialogs_get_prompt_total{name="` + c.escaped + `"} 1`,
				`mcp_victorialogs_read_resource_total{uri="` + c.escaped + `"} 1`,
				`mcp_victorialogs_error_total{method="` + c.escaped + `",error="` + c.escaped + `"} 1`,
			} {
				if !strings.Contains(got, want+"\n") {
					t.Errorf("missing metric %s in:\n%s", want, got)
				}
			}
		})
	}

	// the error mcp-go returns for a ping sent with protocol version 2026-07-28
	t.Run("ping error from mcp-go", func(t *testing.T) {
		ms := metrics.NewSet()
		New(ms).OnError[0](ctx, 1, mcp.MethodPing, nil, errors.New(`request error: "ping" was removed in protocol version 2026-07-28`))

		var buf bytes.Buffer
		ms.WritePrometheus(&buf)
		want := `mcp_victorialogs_error_total{method="ping",error="request error: \"ping\" was removed in protocol version 2026-07-28"} 1` + "\n"
		if got := buf.String(); got != want {
			t.Fatalf("got\n%s\nwant\n%s", got, want)
		}
	})
}
