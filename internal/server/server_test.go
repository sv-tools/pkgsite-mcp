package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/sv-tools/pkgsite-mcp/internal/pkgsite"
)

// connect starts our MCP server backed by a stubbed pkg.go.dev API and returns
// a connected client session.
func connect(t *testing.T, handler http.HandlerFunc) *mcp.ClientSession {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)

	client, err := pkgsite.New(api.URL)
	if err != nil {
		t.Fatalf("pkgsite.New: %v", err)
	}
	srv := New(client, "pkgsite-mcp-test", "test")

	serverT, clientT := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := srv.Connect(ctx, serverT, nil); err != nil {
		t.Fatalf("server.Connect: %v", err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestListToolsRegistersAll(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	got := make(map[string]bool, len(res.Tools))
	for _, tool := range res.Tools {
		got[tool.Name] = true
		if tool.InputSchema == nil {
			t.Errorf("tool %q has nil input schema", tool.Name)
		}
	}
	want := []string{
		"search", "get_package", "get_package_symbols", "get_imported_by",
		"get_module", "list_module_versions", "list_module_packages", "get_vulnerabilities",
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("tool %q not registered", name)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d tools, want %d: %v", len(got), len(want), got)
	}
}

func TestToolsAreAnnotatedReadOnly(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range res.Tools {
		if tool.Annotations == nil {
			t.Errorf("tool %q has no annotations", tool.Name)
			continue
		}
		if !tool.Annotations.ReadOnlyHint {
			t.Errorf("tool %q: ReadOnlyHint = false, want true", tool.Name)
		}
		if tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
			t.Errorf("tool %q: OpenWorldHint = %v, want true", tool.Name, tool.Annotations.OpenWorldHint)
		}
	}
}

func TestServerAdvertisesInstructions(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	got := cs.InitializeResult().Instructions
	if got == "" {
		t.Fatal("server advertised empty instructions")
	}
	// A couple of load-bearing phrases the model relies on.
	for _, want := range []string{"pkg.go.dev", "nextPageToken", "module"} {
		if !strings.Contains(got, want) {
			t.Errorf("instructions missing %q", want)
		}
	}
}

func TestServerAdvertisesDisplayMetadata(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	info := cs.InitializeResult().ServerInfo
	if info.Title == "" {
		t.Error("server advertised no title")
	}
	if !strings.Contains(info.Description, "pkg.go.dev") {
		t.Errorf("description = %q, want it to mention pkg.go.dev", info.Description)
	}
	if want := "https://github.com/sv-tools/pkgsite-mcp"; info.WebsiteURL != want {
		t.Errorf("websiteURL = %q, want %q", info.WebsiteURL, want)
	}
}

// Tools and prompts never change while the process runs, so the listings carry
// a non-zero SEP-2549 freshness hint rather than the SDK's "immediately stale"
// default.
func TestListResultsAreCacheable(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})
	ctx := context.Background()
	wantTTL := int(listTTL / time.Millisecond)

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if tools.TTLMs != wantTTL {
		t.Errorf("tools/list ttlMs = %d, want %d", tools.TTLMs, wantTTL)
	}
	if want := "public"; tools.CacheScope != want {
		t.Errorf("tools/list cacheScope = %q, want %q", tools.CacheScope, want)
	}

	prompts, err := cs.ListPrompts(ctx, nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	if prompts.TTLMs != wantTTL {
		t.Errorf("prompts/list ttlMs = %d, want %d", prompts.TTLMs, wantTTL)
	}
}

func TestToolDescriptionsLoadedFromDocs(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range res.Tools {
		if strings.TrimSpace(tool.Description) == "" {
			t.Errorf("tool %q has an empty description", tool.Name)
		}
		// The reworded get_package description steers the model to recover from
		// an ambiguous path.
		if tool.Name == "get_package" && !strings.Contains(tool.Description, "candidate modules") {
			t.Errorf("get_package description missing ambiguity hint: %q", tool.Description)
		}
	}
}

func TestPaginatedToolAppliesDefaultLimit(t *testing.T) {
	var gotLimit string
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"items":[],"total":0}`))
	})

	// No limit argument: the server should inject the default.
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "uuid"},
	}); err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if want := "50"; gotLimit != want {
		t.Errorf("default limit = %q, want %q", gotLimit, want)
	}

	// An explicit limit is forwarded unchanged.
	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "uuid", "limit": 3},
	}); err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if want := "3"; gotLimit != want {
		t.Errorf("explicit limit = %q, want %q", gotLimit, want)
	}
}

// Every list tool whose pkg.go.dev route filters by the documented JSON field
// names forwards the filter argument; get_vulnerabilities deliberately does not
// expose one, because that route evaluates filters against Go field names.
func TestListToolsForwardFilter(t *testing.T) {
	var gotFilter string
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {
		gotFilter = r.URL.Query().Get("filter")
		_, _ = w.Write([]byte(`{}`))
	})
	const filter = `hasPrefix(path, "k8s.io/") && name != "main"`
	for tool, args := range map[string]map[string]any{
		"search":               {"query": "uuid"},
		"get_package_symbols":  {"path": "github.com/google/uuid"},
		"get_imported_by":      {"path": "github.com/google/uuid"},
		"list_module_versions": {"path": "github.com/google/uuid"},
		"list_module_packages": {"modulePath": "github.com/google/uuid"},
	} {
		gotFilter = ""
		args["filter"] = filter
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: CallTool: %v", tool, err)
		}
		if res.IsError {
			t.Fatalf("%s: tool error: %+v", tool, res.Content)
		}
		if gotFilter != filter {
			t.Errorf("%s: forwarded filter = %q, want %q", tool, gotFilter, filter)
		}
	}

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "get_vulnerabilities" {
			continue
		}
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("get_vulnerabilities input schema type = %T, want map", tool.InputSchema)
		}
		if props, _ := schema["properties"].(map[string]any); props["filter"] != nil {
			t.Error("get_vulnerabilities unexpectedly exposes a filter argument")
		}
	}
}

func TestSearchToolReturnsStructuredContent(t *testing.T) {
	const body = `{"items":[{"packagePath":"github.com/google/uuid","synopsis":"UUIDs"}],"total":1}`
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/search" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if q := r.URL.Query().Get("q"); q != "uuid" {
			t.Errorf("q = %q, want uuid", q)
		}
		_, _ = w.Write([]byte(body))
	})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{"query": "uuid"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool returned error result: %+v", res.Content)
	}
	sc, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent type = %T, want map", res.StructuredContent)
	}
	if total, ok := sc["total"].(json.Number); !ok || total != "1" {
		t.Errorf("total = %v (%T), want 1", sc["total"], sc["total"])
	}
}

func TestToolPropagatesAPIError(t *testing.T) {
	const body = `{"code":404,"message":"package not found"}`
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(body))
	})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "get_package",
		Arguments: map[string]any{"path": "does/not/exist"},
	})
	if err != nil {
		t.Fatalf("CallTool returned protocol error: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected IsError result for API 404")
	}
	text := contentText(res)
	if !strings.Contains(text, "package not found") {
		t.Errorf("error text = %q, want it to mention 'package not found'", text)
	}
}

func TestToolValidatesRequiredArgs(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("API should not be called when required args are missing")
	})

	// "search" requires "query"; omit it. The SDK validates input against the
	// inferred schema and returns an IsError result rather than a protocol error.
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "search",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool returned protocol error: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected IsError result for missing required argument")
	}
}

func TestPromptsRegistered(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	res, err := cs.ListPrompts(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	got := make(map[string]bool, len(res.Prompts))
	for _, p := range res.Prompts {
		got[p.Name] = true
	}
	for _, want := range []string{"audit_module", "audit_project", "find_package"} {
		if !got[want] {
			t.Errorf("prompt %q not registered", want)
		}
	}
}

func TestGetPromptRendersArguments(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	res, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "audit_module",
		Arguments: map[string]string{"module": "github.com/google/uuid", "version": "v1.6.0"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	if len(res.Messages) == 0 {
		t.Fatal("prompt returned no messages")
	}
	tc, ok := res.Messages[0].Content.(*mcp.TextContent)
	if !ok {
		t.Fatalf("message content type = %T, want *mcp.TextContent", res.Messages[0].Content)
	}
	for _, want := range []string{"github.com/google/uuid@v1.6.0", "get_vulnerabilities"} {
		if !strings.Contains(tc.Text, want) {
			t.Errorf("prompt text missing %q:\n%s", want, tc.Text)
		}
	}
}

func TestGetPromptRequiresArgument(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	if _, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "audit_module"}); err == nil {
		t.Fatal("expected error for missing required argument")
	}
}

func TestGetPromptFindPackageRendersNeed(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	res, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "find_package",
		Arguments: map[string]string{"need": "parse YAML"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	tc, ok := res.Messages[0].Content.(*mcp.TextContent)
	if !ok {
		t.Fatalf("message content type = %T, want *mcp.TextContent", res.Messages[0].Content)
	}
	for _, want := range []string{"parse YAML", "search", "get_package"} {
		if !strings.Contains(tc.Text, want) {
			t.Errorf("prompt text missing %q:\n%s", want, tc.Text)
		}
	}
}

func TestGetPromptAuditProjectRendersPath(t *testing.T) {
	cs := connect(t, func(w http.ResponseWriter, r *http.Request) {})

	// With a path: the prompt should mention it and instruct a vuln scan.
	res, err := cs.GetPrompt(context.Background(), &mcp.GetPromptParams{
		Name:      "audit_project",
		Arguments: map[string]string{"path": "./myproj"},
	})
	if err != nil {
		t.Fatalf("GetPrompt: %v", err)
	}
	tc, ok := res.Messages[0].Content.(*mcp.TextContent)
	if !ok {
		t.Fatalf("message content type = %T, want *mcp.TextContent", res.Messages[0].Content)
	}
	for _, want := range []string{"./myproj", "get_vulnerabilities", "get_module", "go.mod", "unmaintained", "Unused"} {
		if !strings.Contains(tc.Text, want) {
			t.Errorf("prompt text missing %q:\n%s", want, tc.Text)
		}
	}

	// Without a path: it falls back to the current directory.
	res, err = cs.GetPrompt(context.Background(), &mcp.GetPromptParams{Name: "audit_project"})
	if err != nil {
		t.Fatalf("GetPrompt (no path): %v", err)
	}
	tc, ok = res.Messages[0].Content.(*mcp.TextContent)
	if !ok {
		t.Fatalf("message content type = %T, want *mcp.TextContent", res.Messages[0].Content)
	}
	if !strings.Contains(tc.Text, "current directory") {
		t.Errorf("prompt text missing current-directory fallback:\n%s", tc.Text)
	}
}

func contentText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}
