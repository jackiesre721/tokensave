package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tokensave/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestOpenCodeBeforeAfter(t *testing.T) {
	st := testStore(t)
	dir := t.TempDir()
	hc := BatchContext{Project: "p", Root: dir, Agent: "opencode", Session: "s1", Tool: "bash", CallID: "c1",
		Args: map[string]any{"command": "git status"}, Event: "before"}
	out := HandleBefore(st, hc)
	if out["action"] != "rewrite" {
		t.Fatalf("expected rewrite, got %v", out)
	}
	args := out["args"].(map[string]any)
	if got, _ := args["command"].(string); !strings.HasPrefix(got, "tokensave run --trace-id ") || !strings.HasSuffix(got, " 'git status'") {
		t.Fatalf("bad command: %v", args["command"])
	}

	// large read without offset is denied
	big := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(big, []byte(strings.Repeat("line\n", 5000)), 0o644); err != nil {
		t.Fatal(err)
	}
	out = HandleBefore(st, BatchContext{Project: "p", Root: dir, Agent: "opencode", Session: "s1", Tool: "read",
		Args: map[string]any{"filePath": big}})
	if out["action"] != "deny" {
		t.Fatalf("expected deny, got %v", out)
	}
	// with limit it passes
	if out = HandleBefore(st, BatchContext{Project: "p", Root: dir, Agent: "opencode", Session: "s1", Tool: "read",
		Args: map[string]any{"filePath": big, "limit": 100}}); out["action"] != "allow" {
		t.Fatalf("expected allow, got %v", out)
	}

	// after: big bash output replaced and indexed
	lines := make([]string, 0, 600)
	for i := 0; i < 600; i++ {
		lines = append(lines, "row "+strings.Repeat("x", 30))
	}
	bigOut := strings.Join(lines, "\n")
	out = HandleAfter(st, BatchContext{Project: "p", Root: dir, Agent: "opencode", Session: "s1", Tool: "bash",
		Args: map[string]any{"command": "somecmd"}, Text: bigOut})
	if out["action"] != "replace" {
		t.Fatalf("expected replace, got action=%v context=%v", out["action"], out["context"])
	}
	ctx := out["context"].(string)
	if !strings.Contains(ctx, "[tokensave] output indexed as source s") || !strings.Contains(ctx, "more: ts_search") {
		t.Fatalf("bad context:\n%s", ctx)
	}
	if len(ctx) >= len(bigOut) {
		t.Fatalf("context not smaller: %d vs %d", len(ctx), len(bigOut))
	}
	// source findable
	evs, _ := st.RecentEvents("s1", "p", 10)
	foundIndex := false
	for _, e := range evs {
		if e.Kind == "index" {
			foundIndex = true
		}
	}
	if !foundIndex {
		t.Fatalf("index event not recorded: %+v", evs)
	}
}

func TestAdapters(t *testing.T) {
	st := testStore(t)
	dir := t.TempDir()
	root := filepath.Join(dir, "myproj")
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(root, "go.mod"), []byte("module myproj\n"), 0o644)
	if got := ProjectName(filepath.Join(dir, "plain")); got != "plain" {
		t.Fatalf("ProjectName plain=%q", got)
	}
	os.MkdirAll(filepath.Join(dir, "plain"), 0o755)

	// OpenCode system + before + after via JSON
	js := OpenCodeHook(st, "system", []byte(`{"directory":"`+root+`"}`))
	if !strings.Contains(js, "ts_explore") {
		t.Fatalf("system prompt missing: %s", js)
	}
	raw := `{"event":"before","tool":"bash","session":"s1","callID":"c9","args":{"command":"ls -la"},"directory":"` + root + `"}`
	rawOut := OpenCodeHook(st, "before", []byte(raw))
	var parsed map[string]any
	if err := json.Unmarshal([]byte(rawOut), &parsed); err != nil || parsed["action"] != "rewrite" {
		t.Fatalf("opencode before: %q err=%v", rawOut, err)
	}

	// Claude PreToolUse rewrite / deny / allow
	cl := ClaudeHook(st, "PreToolUse", []byte(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"git status"},"session_id":"s1","cwd":"`+dir+`"}`))
	if !strings.Contains(cl, `"permissionDecision":"allow"`) || !strings.Contains(cl, "tokensave run --trace-id ") || !strings.Contains(cl, "'git status'") {
		t.Fatalf("claude rewrite: %s", cl)
	}
	big := filepath.Join(dir, "big.txt")
	os.WriteFile(big, []byte(strings.Repeat("y", 40000)), 0o644)
	clDeny := ClaudeHook(st, "PreToolUse", []byte(`{"hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":"`+big+`"},"session_id":"s1","cwd":"`+dir+`"}`))
	if !strings.Contains(clDeny, `"permissionDecision":"deny"`) {
		t.Fatalf("claude deny: %s", clDeny)
	}
	// allow: non-rewritable command → empty (no interference)
	if clAllow := ClaudeHook(st, "PreToolUse", []byte(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"echo hi"},"session_id":"s1","cwd":"`+dir+`"}`)); clAllow != "" {
		t.Fatalf("claude allow should be empty, got %s", clAllow)
	}
	// PostToolUse large output
	bigOut := strings.Repeat("some long output line here\n", 500)
	clPost := ClaudeHook(st, "PostToolUse", []byte(`{"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"command":"x"},"tool_response":{"stdout":"`+strings.ReplaceAll(bigOut, "\n", `\n`)+`"},"session_id":"s1","cwd":"`+dir+`"}`))
	if clPost != "" {
		t.Fatalf("claude post must not add additionalContext (original output is kept), got: %s", clPost[:min(len(clPost), 300)])
	}
	// Indexing still happened silently so ts_search can find the output.
	var n int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE kind='index'`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("claude post should index output, events=%d err=%v", n, err)
	}
	// Claude PostToolUse cannot replace output, so it must not claim savings.
	var clSaved, clIndex int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM trace_spans WHERE name='hook.after' AND json_extract(attrs,'$.action')='index' AND CAST(json_extract(attrs,'$.saved_tokens') AS INTEGER)=0`).Scan(&clIndex); err != nil || clIndex == 0 {
		t.Fatalf("claude post should record an index-only trace, n=%d err=%v", clIndex, err)
	}
	if err := st.DB.QueryRow(`SELECT COALESCE(SUM(CAST(json_extract(attrs,'$.saved_tokens') AS INTEGER)),0) FROM trace_spans WHERE name='hook.after' AND json_extract(attrs,'$.tool')='Bash'`).Scan(&clSaved); err != nil || clSaved != 0 {
		t.Fatalf("claude post must not record saved tokens, got %d err=%v", clSaved, err)
	}
	// SessionStart
	if ss := ClaudeHook(st, "SessionStart", []byte(`{"hook_event_name":"SessionStart","session_id":"s1","cwd":"`+dir+`"}`)); !strings.Contains(ss, "additionalContext") {
		t.Fatalf("claude sessionstart: %s", ss)
	}
	// extractText variants
	if got := extractText(map[string]any{"content": []any{map[string]any{"text": "abc"}}}); got != "abc" {
		t.Fatalf("extractText content: %q", got)
	}
}

func TestExecuteToolOutputIsCompressed(t *testing.T) {
	st := testStore(t)
	dir := t.TempDir()
	lines := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		lines = append(lines, "result_"+itoa(i)+": match in file_"+itoa(i%17)+" value="+itoa(i*13))
	}
	bigOut := strings.Join(lines, "\n")
	out := HandleAfter(st, BatchContext{Project: "p", Root: dir, Agent: "opencode", Session: "s1",
		Tool: "execute", Args: map[string]any{"code": "search({query:'x'})"}, Text: bigOut})
	if out["action"] != "replace" {
		t.Fatalf("execute output should be compressed, got action=%v", out["action"])
	}
	ctx, _ := out["context"].(string)
	if len(ctx) >= len(bigOut) || !strings.Contains(ctx, "more: ts_search") {
		t.Fatalf("unexpected execute context: %d bytes of %d", len(ctx), len(bigOut))
	}
}

func TestHandleContextCompressesHistoricalOutputsOnce(t *testing.T) {
	st := testStore(t)
	lines := make([]string, 0, 160)
	for i := 0; i < 160; i++ {
		lines = append(lines, fmt.Sprintf("item_%d: const value_%d = compute_%d(%d) // unique %d", i, i, i*3, i, i*7))
	}
	big := strings.Join(lines, "\n")
	req := ContextRequest{
		Session: "s1", Directory: t.TempDir(), Agent: "opencode",
		Items: []ContextItem{
			{ID: "call_1", Tool: "shell", Text: big, Label: "cat report.txt"},
			{ID: "call_2", Tool: "read", Text: "tiny output", Label: "read x"},
		},
	}
	res := HandleContext(st, req)
	items, _ := res["items"].(map[string]any)
	got, _ := items["call_1"].(map[string]any)
	action, _ := got["action"].(string)
	out, _ := got["output"].(string)
	if action != "replace" || len(out) >= len(big) || !strings.Contains(out, "ts_search") {
		t.Fatalf("expected compressed replacement, got action=%q len=%d", action, len(out))
	}
	if _, ok := items["call_2"]; ok {
		t.Fatalf("small output should be skipped")
	}
	var nSources, nEvents, nSpans int
	st.DB.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&nSources)
	st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE kind='index'`).Scan(&nEvents)
	st.DB.QueryRow(`SELECT COUNT(*) FROM trace_spans WHERE name='hook.after' AND json_extract(attrs,'$.context_compress')=1`).Scan(&nSpans)
	if nSources != 1 || nEvents != 1 || nSpans != 1 {
		t.Fatalf("expected 1 source/event/span, got %d/%d/%d", nSources, nEvents, nSpans)
	}
	// Second pass (plugin restart) reuses the source and does not double count.
	res2 := HandleContext(st, req)
	items2, _ := res2["items"].(map[string]any)
	if _, ok := items2["call_1"]; !ok {
		t.Fatalf("second pass should still return replacement")
	}
	st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE kind='index'`).Scan(&nEvents)
	st.DB.QueryRow(`SELECT COUNT(*) FROM trace_spans WHERE name='hook.after' AND json_extract(attrs,'$.context_compress')=1`).Scan(&nSpans)
	if nEvents != 1 || nSpans != 1 {
		t.Fatalf("second pass duplicated event/span: %d/%d", nEvents, nSpans)
	}
	var saved int
	st.DB.QueryRow(`SELECT CAST(json_extract(attrs,'$.saved_tokens') AS INTEGER) FROM trace_spans WHERE name='hook.after' LIMIT 1`).Scan(&saved)
	if saved <= 0 {
		t.Fatalf("expected positive saved tokens, got %d", saved)
	}
}

func TestHandleContextRecordsReasoningStrip(t *testing.T) {
	st := testStore(t)
	dir := t.TempDir()
	req := ContextRequest{Session: "s1", Directory: dir, Agent: "opencode",
		Reasonings: []ContextItem{{ID: "m1_0", Tool: "reasoning", Bytes: 4000, Label: "reasoning"}}}
	HandleContext(st, req)
	var n, saved int
	st.DB.QueryRow(`SELECT COUNT(*) FROM trace_spans WHERE json_extract(attrs,'$.reasoning_strip')=1`).Scan(&n)
	st.DB.QueryRow(`SELECT COALESCE(SUM(CAST(json_extract(attrs,'$.saved_tokens') AS INTEGER)),0) FROM trace_spans WHERE json_extract(attrs,'$.reasoning_strip')=1`).Scan(&saved)
	if n != 1 || saved != 1000 {
		t.Fatalf("reasoning strip trace n=%d saved=%d, want 1/1000", n, saved)
	}
	HandleContext(st, req)
	st.DB.QueryRow(`SELECT COUNT(*) FROM trace_spans WHERE json_extract(attrs,'$.reasoning_strip')=1`).Scan(&n)
	if n != 1 {
		t.Fatalf("duplicate reasoning trace: %d", n)
	}
}
