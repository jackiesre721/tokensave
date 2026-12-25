package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"tokensave/internal/store"
)

func testServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var out bytes.Buffer
	srv := &Server{St: st, Env: Env{Project: "p", Root: t.TempDir(), Agent: "test", Session: "s1"}, Out: &out}
	return srv, st
}

func callTool(t *testing.T, st *store.Store, name string, args map[string]any) (string, bool) {
	t.Helper()
	return CallTool(st, Env{Project: "p", Root: ".", Agent: "test", Session: "s1"}, name, args)
}

func TestCallToolBasics(t *testing.T) {
	_, st := testServer(t)
	out, isErr := callTool(t, st, "ts_execute", map[string]any{"language": "bash", "code": "echo hi"})
	if isErr || !strings.Contains(out, "hi") {
		t.Fatalf("ts_execute: %v %s", isErr, out)
	}
	// error exit: small output still returned with exit code, not isError
	out, isErr = callTool(t, st, "ts_execute", map[string]any{"language": "bash", "code": "echo bad; exit 2"})
	if isErr || !strings.Contains(out, "exit 2") || !strings.Contains(out, "bad") {
		t.Fatalf("ts_execute fail: %v %s", isErr, out)
	}
	// unknown tool
	if _, isErr := callTool(t, st, "nope", nil); !isErr {
		t.Fatal("unknown tool should error")
	}

	// index content + search
	out, isErr = callTool(t, st, "ts_index", map[string]any{"content": strings.Repeat("filler line\n", 300) + "\nunique_token_quux here\n", "name": "doc"})
	if isErr || !strings.Contains(out, "indexed source s") {
		t.Fatalf("ts_index: %v %s", isErr, out)
	}
	out, isErr = callTool(t, st, "ts_search", map[string]any{"queries": []any{"unique_token_quux"}})
	if isErr || !strings.Contains(out, "unique_token_quux") {
		t.Fatalf("ts_search: %v %s", isErr, out)
	}
	// resume
	out, _ = callTool(t, st, "ts_resume", nil)
	if !strings.Contains(out, "Session state") {
		t.Fatalf("ts_resume: %s", out)
	}
	// batch
	out, isErr = callTool(t, st, "ts_batch", map[string]any{"commands": []any{"echo one", "echo two"}})
	if isErr || !strings.Contains(out, "## $ echo one") || !strings.Contains(out, "## $ echo two") {
		t.Fatalf("ts_batch: %v %s", isErr, out)
	}
	// stats
	out, _ = callTool(t, st, "ts_stats", nil)
	if !strings.Contains(out, "tokensave v") || !strings.Contains(out, "commands filtered") {
		t.Fatalf("ts_stats: %s", out)
	}
	// acp cycle
	out, isErr = callTool(t, st, "ts_compress", map[string]any{"ranges": []any{
		map[string]any{"startRef": "m00001", "endRef": "m00004", "summary": "Discussed design and picked Go as the implementation language."},
	}})
	if isErr || !strings.Contains(out, "created b0") {
		t.Fatalf("ts_compress: %v %s", isErr, out)
	}
	out, _ = callTool(t, st, "ts_acp_status", nil)
	if !strings.Contains(out, "b0") {
		t.Fatalf("ts_acp_status: %s", out)
	}
	out, isErr = callTool(t, st, "ts_decompress", map[string]any{"blockId": "b0"})
	if isErr || !strings.Contains(out, "decompressed b0") {
		t.Fatalf("ts_decompress: %v %s", isErr, out)
	}
	// purge
	out, isErr = callTool(t, st, "ts_purge", map[string]any{"scope": "all"})
	if isErr {
		t.Fatalf("ts_purge: %s", out)
	}
}

func TestServeProtocol(t *testing.T) {
	srv, _ := testServer(t)
	reqs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"t","version":"1"},"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ts_execute","arguments":{"language":"bash","code":"echo mcp"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"bogus"}`,
	}
	srv.In = strings.NewReader(strings.Join(reqs, "\n") + "\n")
	if err := srv.Serve(); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(srv.Out.(*bytes.Buffer).String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 responses (notification skipped), got %d:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	var init struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	json.Unmarshal([]byte(lines[0]), &init)
	if init.Result.ServerInfo.Name != "tokensave" || init.Result.ProtocolVersion == "" {
		t.Fatalf("init: %s", lines[0])
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	json.Unmarshal([]byte(lines[1]), &list)
	if len(list.Result.Tools) < 18 {
		t.Fatalf("tools=%d", len(list.Result.Tools))
	}
	if !strings.Contains(lines[2], "mcp") {
		t.Fatalf("call: %s", lines[2])
	}
	if !strings.Contains(lines[3], `"code":-32601`) {
		t.Fatalf("bogus method: %s", lines[3])
	}
}
