package eval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mcpchecker/mcpchecker/pkg/llmjudge"
	"github.com/mcpchecker/mcpchecker/pkg/mcpapps"
	"github.com/mcpchecker/mcpchecker/pkg/mcpclient"
	"github.com/mcpchecker/mcpchecker/pkg/mcpproxy"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func coverageHandler(server *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

func serveCoverageFixture(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func coverageContext(t *testing.T, ctx context.Context, config *mcpclient.MCPConfig) context.Context {
	t.Helper()
	manager, err := mcpclient.NewManager(ctx, config)
	require.NoError(t, err)
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = manager.Close(closeCtx)
	})
	return mcpclient.ManagerToContext(ctx, manager)
}

func addCoverageTool(server *mcp.Server, name string, meta mcp.Meta) {
	server.AddTool(&mcp.Tool{Name: name, Meta: meta, Description: name, InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
		})
}

func TestToolCoverageUsesAllowedToolsFromSummary(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "server", Version: "1"}, &mcp.ServerOptions{PageSize: 1})
	addCoverageTool(server, "allowed", nil)
	addCoverageTool(server, "excluded", nil)
	addCoverageTool(server, "ui-only", mcp.Meta{"ui/visibility": []string{"app"}})
	var pages atomic.Int32
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				pages.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	upstream := serveCoverageFixture(t, coverageHandler(server))
	config := &mcpclient.MCPConfig{MCPServers: map[string]*mcpclient.ServerConfig{
		"server":   {URL: upstream.URL, AlwaysAllow: []string{"allowed", "ui-only"}},
		"disabled": {Disabled: true},
	}}
	ctx := coverageContext(t, mcpapps.WithHost(t.Context()), config)
	judge, err := llmjudge.NewLLMJudge(nil)
	require.NoError(t, err)
	runner := &evalRunner{spec: &EvalSpec{}}
	summary, discoveryErrors := runner.buildSummary(ctx, nil, config, judge, nil)
	coverage := aggregateToolCoverage(summary.MCPServers, discoveryErrors, nil)
	require.EqualValues(t, 3, pages.Load())
	require.Len(t, summary.MCPServers, 1)
	assert.Equal(t, []ToolSummary{{Name: "allowed", Description: "allowed", InputSchema: map[string]any{"type": "object"}}}, summary.MCPServers[0].Tools)
	assert.Equal(t, []ServerToolCoverage{{ServerName: "server", DiscoveryOK: true, Tools: []ToolCoverage{
		{Name: "allowed"},
	}}}, coverage)
}

func TestDiscoveryTransportErrorDoesNotExposeURL(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "server", Version: "1"}, nil)
	addCoverageTool(server, "tool", nil)
	upstream := serveCoverageFixture(t, coverageHandler(server))
	config := &mcpclient.MCPConfig{MCPServers: map[string]*mcpclient.ServerConfig{
		"server": {URL: upstream.URL + "/?token=example-secret"},
	}}
	ctx := coverageContext(t, t.Context(), config)
	upstream.Close() // The next request fails with a transport error containing the URL.
	judge, err := llmjudge.NewLLMJudge(nil)
	require.NoError(t, err)
	runner := &evalRunner{spec: &EvalSpec{}}
	summary, discoveryErrors := runner.buildSummary(ctx, nil, config, judge, nil)
	coverage := aggregateToolCoverage(summary.MCPServers, discoveryErrors, nil)
	require.Len(t, coverage, 1)
	require.False(t, coverage[0].DiscoveryOK)
	require.Equal(t, "failed to discover allowed tools", coverage[0].DiscoveryError)
	data, err := json.Marshal(EvalOutput{Summary: summary, ToolCoverage: coverage})
	require.NoError(t, err)
	assert.NotContains(t, string(data), "example-secret")
}

func TestAggregateToolCoverage(t *testing.T) {
	call := func(server, name string, success bool) *mcpproxy.ToolCall {
		return &mcpproxy.ToolCall{CallRecord: mcpproxy.CallRecord{ServerName: server, Success: success}, ToolName: name}
	}
	servers := []MCPServerSummary{
		{Name: "a", Tools: []ToolSummary{{Name: "unused"}, {Name: "shared"}}},
		{Name: "b", Tools: []ToolSummary{{Name: "shared"}}},
		{Name: "empty"},
		{Name: "failed"},
	}
	results := []*EvalResult{
		{CallHistory: &mcpproxy.CallHistory{ToolCalls: []*mcpproxy.ToolCall{call("a", "shared", true), call("a", "shared", false), call("b", "shared", false), call("failed", "unknown", true)}}},
		{CallHistory: &mcpproxy.CallHistory{ToolCalls: []*mcpproxy.ToolCall{call("a", "shared", true), call("a", "new", true)}}},
		{CallHistory: nil},
	}
	got := aggregateToolCoverage(servers, map[string]string{"failed": "unavailable"}, results)
	require.Len(t, got, 4)
	assert.Equal(t, []ToolCoverage{{Name: "shared", Called: true, SuccessCount: 2, FailureCount: 1}, {Name: "unused"}}, got[0].Tools)
	assert.Equal(t, ToolCoverage{Name: "shared", Called: true, FailureCount: 1}, got[1].Tools[0])
	assert.Empty(t, got[2].Tools)
	assert.True(t, got[2].DiscoveryOK)
	assert.False(t, got[3].DiscoveryOK)
	assert.Equal(t, "unavailable", got[3].DiscoveryError)
	assert.Empty(t, got[3].Tools)

	data, err := json.Marshal(EvalOutput{Summary: &EvalSummary{}, Results: results, ToolCoverage: got})
	require.NoError(t, err)
	var output map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &output))
	assert.Contains(t, output, "summary")
	assert.Contains(t, output, "results")
	assert.Contains(t, output, "toolCoverage")
}
