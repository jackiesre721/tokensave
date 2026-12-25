// Package hooks implements the decision logic for the OpenCode and Claude
// Code hook protocols: command rewriting, large-read denial, and indexing /
// compaction of oversized tool outputs into retrieval chunks.
package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"tokensave/internal/app"
	"tokensave/internal/index"
	"tokensave/internal/shell"
	"tokensave/internal/store"
)

const (
	// ReadDenyBytes is the size above which a whole-file read without
	// offset/limit is denied in favour of indexed access.
	ReadDenyBytes = 16384
	// PostIndexBytes is the size above which a tool output is chunk-indexed.
	PostIndexBytes = 4096
	// PostInlineBudget is the byte budget of intent-selected chunks shown inline.
	PostInlineBudget = 8000
)

// BatchContext carries per-call metadata resolved by the plugin/CLI.
type BatchContext struct {
	Project string
	Root    string
	Agent   string
	Session string
	Tool    string
	CallID  string
	Args    map[string]any
	Text    string // for "after": the output text to inspect
	Event   string // before | after | system
}

func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func intVal(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			switch t := v.(type) {
			case float64:
				return int(t)
			case int:
				return t
			case json.Number:
				n, _ := t.Int64()
				return int(n)
			}
		}
	}
	return 0
}

// HandleBefore decides what to do before a tool executes. It returns one of:
// {"action":"allow"} / {"action":"rewrite","args":{...}} / {"action":"deny","reason":"..."}
func HandleBefore(st *store.Store, hc BatchContext) map[string]any {
	tool := strings.ToLower(hc.Tool)
	args := hc.Args
	if args == nil {
		args = map[string]any{}
	}
	// ---- shell commands ----
	switch tool {
	case "bash", "shell", "command", "execute_command", "terminal":
		cmd := str(args, "command", "cmd")
		if cmd != "" {
			if rew, ok := shell.Rewrite(cmd); ok {
				cp := copyMap(args)
				cp["command"] = rew
				recordEvent(st, hc, "decision", "rewrite", cmd, true, 0, "rewrote command for filtering", len(cmd), len(rew))
				return map[string]any{"action": "rewrite", "args": cp, "reason": "tokensave: filter output of `" + short(cmd, 80) + "`"}
			}
		}
		return map[string]any{"action": "allow"}
	}
	// ---- file reads ----
	if isReadTool(tool) {
		path := str(args, "filePath", "file_path", "path", "file")
		off := intVal(args, "offset", "startLine", "start_line")
		lim := intVal(args, "limit", "lineLimit", "line_limit")
		if path != "" && off == 0 && lim == 0 {
			abs := path
			if !filepath.IsAbs(abs) && hc.Root != "" {
				abs = filepath.Join(hc.Root, path)
			}
			if fi, err := os.Stat(abs); err == nil && !fi.IsDir() && fi.Size() > ReadDenyBytes {
				rel := path
				if r, err := filepath.Rel(hc.Root, abs); err == nil && hc.Root != "" && !strings.HasPrefix(r, "..") {
					rel = filepath.ToSlash(r)
				}
				lang, isCode := langFor(abs)
				var reason string
				if isCode {
					reason = fmt.Sprintf("File %s is %d bytes. tokensave is active: use ts_explore({query:\"<what you need>\"}) for budgeted source of the relevant files/symbols (preferred for code), or ts_node({symbol}) for one symbol, or ts_index({path:%q}) then ts_search, or Read with offset/limit.", rel, fi.Size(), rel)
				} else {
					reason = fmt.Sprintf("File %s is %d bytes. tokensave is active: call ts_index({path:%q}) then ts_search({queries:[...], source}) to read only relevant chunks, or Read with offset/limit.", rel, fi.Size(), rel)
				}
				_ = lang
				recordEvent(st, hc, "decision", "deny-read", rel, false, 0, reason, int(fi.Size()), len(reason))
				return map[string]any{"action": "deny", "reason": reason}
			}
		}
		return map[string]any{"action": "allow"}
	}
	// ---- web fetch ----
	if tool == "webfetch" || tool == "web_fetch" || tool == "fetch" {
		url := str(args, "url")
		if url != "" {
			reason := fmt.Sprintf("tokensave is active: do not fetch full web pages into context. Run `tokensave index-url %q` or call ts_index({url:%q}) then ts_search({queries:[...], source}).", url, url)
			recordEvent(st, hc, "decision", "deny-webfetch", url, false, 0, reason, 0, len(reason))
			return map[string]any{"action": "deny", "reason": reason}
		}
	}
	return map[string]any{"action": "allow"}
}

// HandleAfter compacts/indexes oversized tool output. It returns
// {"action":"allow"} or {"action":"replace","output":"...","context":"..."}.
func HandleAfter(st *store.Store, hc BatchContext) map[string]any {
	tool := strings.ToLower(hc.Tool)
	text := hc.Text
	if len(text) < PostIndexBytes {
		return map[string]any{"action": "allow"}
	}
	switch tool {
	case "bash", "shell", "command", "execute_command", "terminal", "read", "read_file", "webfetch", "web_fetch", "grep", "glob", "task":
		// handled below
	default:
		return map[string]any{"action": "allow"}
	}
	if st == nil {
		return map[string]any{"action": "allow"}
	}
	label := str(hc.Args, "command", "filePath", "file_path", "path", "url")
	if label == "" {
		label = hc.Tool + " output"
	}
	intent := label
	kind := "cmd"
	if isReadTool(tool) {
		kind = "read"
	}
	src, err := index.IndexText(st, hc.Project, hc.Session, agentOf(hc), kind, label, text)
	if err != nil {
		return map[string]any{"action": "allow"}
	}
	chunks, _ := index.SourceChunks(st, src.SourceID)
	sid := fmt.Sprintf("s%d", src.SourceID)
	var b strings.Builder
	fmt.Fprintf(&b, "[tokensave] output indexed as source %s · %d bytes · %d chunks\n", sid, src.Bytes, src.Chunks)
	// If the command text has no keyword overlap with the output (e.g. a
	// script producing a mixed report/log), intent ranking cannot pick chunks;
	// inject an extractive digest of all chunks instead of only chunk 0.
	if !index.HasIntentMatch(chunks, intent) && len(chunks) > 1 {
		if digest := index.DigestChunks(chunks, PostInlineBudget-180); digest != "" {
			fmt.Fprintf(&b, "[tokensave] digest (representative lines from every chunk; use ts_search for exact context)\n%s\n", digest)
		}
	}
	if !strings.Contains(b.String(), "\n[tokensave] digest") {
		selected := index.PickByIntent(chunks, intent, PostInlineBudget)
		for _, c := range selected {
			if b.Len()+len(c.Text) > PostInlineBudget+800 {
				break
			}
			fmt.Fprintf(&b, "--- chunk %d ---\n%s\n", c.Ord, c.Text)
		}
	}
	fmt.Fprintf(&b, "more: ts_search({queries:[intent], source:%q})", sid)
	out := b.String()
	res := map[string]any{"action": "allow"}
	returned := len(out)
	if len(out) < len(text) {
		res = map[string]any{"action": "replace", "output": out, "context": out}
	} else {
		ptr := fmt.Sprintf("[tokensave] output also indexed as source %s (%d bytes, %d chunks); use ts_search({queries:[...], source:%q}).", sid, src.Bytes, src.Chunks, sid)
		returned = len(ptr)
		res = map[string]any{"action": "allow", "context": ptr}
	}
	recordEvent(st, hc, "index", sid, label, true, 0, "indexed "+itoa(src.Bytes)+" bytes into "+itoa(src.Chunks)+" chunks", len(text), returned)
	return res
}

// SystemPrompt returns the short guidance appended to the agent system prompt.
func SystemPrompt() string {
	return strings.Join([]string{
		"[tokensave] Context-saving toolkit is active (MCP server `tokensave`, tools prefixed ts_):",
		"- Code questions: call ts_explore({query}) FIRST — it returns budgeted source of the most relevant files/symbols with line ranges, cheaper than reading files. Follow up with ts_callers/ts_callees/ts_impact/ts_node.",
		"- Large command output: shell commands are auto-filtered; for ad-hoc analysis run code with ts_execute({language,code,intent}) instead of dumping big outputs; search indexed outputs with ts_search({queries,source}).",
		"- Big files: use ts_index({path}) + ts_search, or ts_node, instead of reading entire files; Read with offset/limit works for small windows.",
		"- `tokensave recall <hash>` prints an original command output compressed earlier.",
	}, "\n")
}

func recordEvent(st *store.Store, hc BatchContext, kind, key, path string, ok bool, exitCode int, body string, rawBytes, returnedBytes int) {
	if st == nil {
		return
	}
	_, _ = st.AddEvent(store.Event{
		Project: hc.Project, Session: hc.Session, Agent: agentOf(hc), Kind: kind, Tool: hc.Tool,
		Key: key, Path: path, OK: ok, ExitCode: exitCode, Body: body, RawBytes: rawBytes, ReturnedBytes: returnedBytes,
	})
}

func agentOf(hc BatchContext) string {
	if hc.Agent != "" {
		return hc.Agent
	}
	return app.AgentName()
}

func isReadTool(tool string) bool {
	switch tool {
	case "read", "read_file", "view", "view_file", "read_many_files":
		return true
	}
	return false
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func short(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

func langFor(path string) (string, bool) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".pyi":
		return "code", true
	}
	return "", false
}
