package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const initializeRequest = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1.0.0"}}}`

func TestStatelessRejectsStandaloneGET(t *testing.T) {
	mcpServer := server.NewMCPServer("test", "1.0.0")
	handler := server.NewStreamableHTTPServer(mcpServer, server.WithStateLess(true), server.WithDisableStreaming(true))

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}

	// DELETE, HEAD and POST keep working.
	for _, method := range []string{http.MethodDelete, http.MethodHead} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "/mcp", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want %d", method, rec.Code, http.StatusOK)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initializeRequest))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func TestHTTPInitializeCapabilities(t *testing.T) {
	for _, tt := range []struct {
		name      string
		stateless bool
	}{
		{name: "stateful"},
		{name: "stateless", stateless: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newMCPServer("http", tt.stateless, nil, "")
			handler := server.NewStreamableHTTPServer(s,
				server.WithStateLess(tt.stateless),
				server.WithDisableStreaming(tt.stateless),
			)
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initializeRequest))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
			}

			var response struct {
				Result mcp.InitializeResult `json:"result"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode initialize response: %v", err)
			}
			caps := response.Result.Capabilities
			if caps.Logging == nil || caps.Tools == nil || caps.Resources == nil || caps.Prompts == nil {
				t.Fatalf("initialize response missing capability groups: %s", rec.Body.String())
			}
			for capability, got := range map[string]bool{
				"tools.listChanged":     caps.Tools.ListChanged,
				"resources.subscribe":   caps.Resources.Subscribe,
				"resources.listChanged": caps.Resources.ListChanged,
				"prompts.listChanged":   caps.Prompts.ListChanged,
			} {
				if got != !tt.stateless {
					t.Errorf("%s = %t, want %t", capability, got, !tt.stateless)
				}
			}
		})
	}
}
