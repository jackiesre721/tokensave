// Package hooks implements the decision logic for the OpenCode and Claude
// Code hook protocols: command rewriting, large-read denial, and indexing /
// compaction of oversized tool outputs into retrieval chunks.
package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tokensave/internal/app"
	"tokensave/internal/filter"
	"tokensave/internal/index"
	"tokensave/internal/quality"
	"tokensave/internal/shell"
	"tokensave/internal/store"
	"tokensave/internal/traces"
)

const (
	// ReadDenyBytes is the size above which a whole-file read without
	// offset/limit is denied in favour of indexed access.
	ReadDenyBytes = 16384
	// PostIndexBytes is the size above which a tool output is chunk-indexed.
	// Lowered from 3072 to cover the many 1.4-3 KB outputs that otherwise pass
	// through untouched; validated on 30 real 1.4-2 KB OpenCode outputs
	// (evals/trace_quality_eval.py --corpus opencode): recovery accuracy 100%.
	PostIndexBytes = 1400
	// PostInlineBudget is the byte budget of intent-selected chunks shown inline.
	PostInlineBudget = 8000
)

// BatchContext carries per-call metadata resolved by the plugin/CLI.
type BatchContext struct {
	Project   string
	Root      string
	Agent     string
	Session   string
	Tool      string
	CallID    string
	MessageID string
	Args      map[string]any
	Text      string // for "after": the output text to inspect
	Event     string // before | after | system
	// IndexOnly stores the output for retrieval without claiming a replacement
	// (Claude Code PostToolUse cannot replace the tool output).
	IndexOnly bool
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

// envBound reads an integer tuning override in [lo, hi], or returns def.
func envBound(name string, def, lo, hi int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= lo && n <= hi {
			return n
		}
	}
	return def
}

// HandleBefore decides what to do before a tool executes. It returns one of:
// {"action":"allow"} / {"action":"rewrite","args":{...}} / {"action":"deny","reason":"..."}
func HandleBefore(st *store.Store, hc BatchContext) (result map[string]any) {
	start := time.Now()
	tid := traces.DeriveTraceID(agentOf(hc), hc.Session, hc.CallID)
	meta := traces.Meta{TraceID: tid, Session: hc.Session, Project: hc.Project, Agent: agentOf(hc), Tool: hc.Tool, CallID: hc.CallID, MessageID: hc.MessageID}
	extra := map[string]any{}
	defer func() {
		action, _ := result["action"].(string)
		if action == "" || action == "allow" {
			return
		}
		attrs := map[string]any{"action": action, "tool": hc.Tool}
		for k, v := range extra {
			attrs[k] = v
		}
		traces.Record(st, meta, traces.Span{Name: "hook.before", StartNs: start.UnixNano(), EndNs: time.Now().UnixNano(), Attrs: attrs})
	}()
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
				// Tag the wrapped runner with the trace id so its filter span
				// joins this tool-call trace; every wrapped run in a chain gets it.
				rew = strings.ReplaceAll(rew, "tokensave run ", "tokensave run --trace-id "+tid+" ")
				cp := copyMap(args)
				cp["command"] = rew
				extra["filter"] = true
				extra["command"] = short(cmd, 200)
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
				extra["denied_bytes"] = int(fi.Size())
				extra["saved_tokens"] = int(fi.Size()) / 4
				extra["path"] = rel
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
			extra["path"] = url
			recordEvent(st, hc, "decision", "deny-webfetch", url, false, 0, reason, 0, len(reason))
			return map[string]any{"action": "deny", "reason": reason}
		}
	}
	return map[string]any{"action": "allow"}
}

// HandleAfter compacts/indexes oversized tool output. It returns
// {"action":"allow"} or {"action":"replace","output":"...","context":"..."}.
func HandleAfter(st *store.Store, hc BatchContext) map[string]any {
	start := time.Now()
	analyzeStart := start.UnixNano()
	tool := strings.ToLower(hc.Tool)
	rawText := hc.Text
	// Lossless cleanup first: ANSI/CRLF/trailing spaces, pretty JSON compaction,
	// blank-line runs. shrinks the output without dropping content.
	text := filter.CleanOutput(rawText)
	if len(text) < envBound("TOKENSAVE_POST_BYTES", PostIndexBytes, 200, 100000) {
		return map[string]any{"action": "allow"}
	}
	switch tool {
	case "bash", "shell", "command", "execute_command", "terminal", "execute", "read", "read_file", "webfetch", "web_fetch", "grep", "glob", "task":
		// handled below
	default:
		return map[string]any{"action": "allow"}
	}
	if st == nil {
		return map[string]any{"action": "allow"}
	}
	label := filter.RedactSecrets(str(hc.Args, "command", "filePath", "file_path", "path", "url"))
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
	sid := fmt.Sprintf("s%d", src.SourceID)
	if hc.IndexOnly {
		// Silent indexing only: the original output stays in the host context,
		// so record zero savings (the source is still searchable).
		returned := len(rawText)
		recordEvent(st, hc, "index", sid, label, true, 0, "indexed "+itoa(src.Bytes)+" bytes into "+itoa(src.Chunks)+" chunks", returned, returned)
		q := quality.Check(rawText, rawText)
		attrs := map[string]any{
			"action": "index", "tool": hc.Tool, "source_id": sid, "input_bytes": returned, "returned_bytes": returned,
			"saved_bytes": 0, "saved_tokens": 0, "digest": false, "indexed_bytes": src.Bytes, "chunks": src.Chunks,
		}
		for k, v := range q.Attrs() {
			attrs[k] = v
		}
		tid := traces.DeriveTraceID(agentOf(hc), hc.Session, hc.CallID)
		traces.Record(st, traces.Meta{TraceID: tid, Session: hc.Session, Project: hc.Project, Agent: agentOf(hc), Tool: hc.Tool, CallID: hc.CallID, MessageID: hc.MessageID},
			traces.Span{Name: "hook.after", StartNs: analyzeStart, EndNs: time.Now().UnixNano(), Attrs: attrs})
		return map[string]any{"action": "allow"}
	}
	chunks, _ := index.SourceChunks(st, src.SourceID)
	// Scale the inline budget with the input so mid-sized outputs (4-8 KB,
	// typical of git/log/test commands during normal development) still get
	// compressed instead of passing through untouched because the default
	// budget is larger than the original.
	inlineBudget := PostInlineBudget
	// Coverage-maximizing digest keeps more distinct information per byte than
	// the previous sampler: on the real openidea trace corpus, 38% of input
	// scores higher than the old digest at 50% while returning ~26% fewer
	// bytes. Scale the budget accordingly.
	// TOKENSAVE_DIGEST_PCT overrides the 38% budget for offline tuning
	// (evals/trace_quality_eval.py sweeps it against real trace replays).
	pct := envBound("TOKENSAVE_DIGEST_PCT", 38, 10, 90)
	if target := len(text) * pct / 100; target < inlineBudget {
		inlineBudget = target
	}
	if minBudget := envBound("TOKENSAVE_MIN_BUDGET", 800, 200, 8000); inlineBudget < minBudget {
		inlineBudget = minBudget
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[tokensave] output indexed as source %s · %d bytes · %d chunks\n", sid, src.Bytes, src.Chunks)
	// If the command text has no keyword overlap with the output (e.g. a
	// script producing a mixed report/log), intent ranking cannot pick chunks;
	// inject an extractive digest of all chunks instead of only chunk 0.
	addDigest := func() bool {
		if digest := index.CoverageDigestWithIntent(chunks, inlineBudget-180, intent); digest != "" {
			fmt.Fprintf(&b, "[tokensave] digest (representative lines from every chunk; use ts_search for exact context)\n%s\n", digest)
			return true
		}
		return false
	}
	// Chunks are ~4 KB each, so intent-picked whole chunks cannot shrink a
	// mid-sized output; use the extractive digest whenever the scaled budget
	// is below the default inline budget.
	digestUsed := false
	if inlineBudget < PostInlineBudget || len(chunks) == 1 || !index.HasIntentMatch(chunks, intent) {
		digestUsed = addDigest()
	}
	if !digestUsed {
		selected := index.PickByIntent(chunks, intent, inlineBudget)
		emitted := 0
		for _, c := range selected {
			if b.Len()+len(c.Text) > inlineBudget+400 {
				continue
			}
			fmt.Fprintf(&b, "--- chunk %d ---\n%s\n", c.Ord, c.Text)
			emitted++
		}
		if emitted == 0 {
			digestUsed = addDigest()
		}
	}
	fmt.Fprintf(&b, "more: ts_search({queries:[intent], source:%q})", sid)
	out := b.String()
	res := map[string]any{"action": "allow"}
	returned := len(text)
	if len(out) < len(text) {
		res = map[string]any{"action": "replace", "output": out, "context": out}
		returned = len(out)
	} else {
		// Never add context when compression would not shrink the output:
		// keep the original tool result as-is (the source stays searchable
		// via ts_search without spending extra tokens on a pointer).
		out = rawText
		returned = len(rawText)
	}
	recordEvent(st, hc, "index", sid, label, true, 0, "indexed "+itoa(src.Bytes)+" bytes into "+itoa(src.Chunks)+" chunks", len(rawText), returned)
	action, _ := res["action"].(string)
	tid := traces.DeriveTraceID(agentOf(hc), hc.Session, hc.CallID)
	saved := 0
	if returned < len(rawText) {
		saved = len(rawText) - returned
	}
	delivered := rawText
	if action == "replace" {
		delivered = out
	}
	q := quality.Check(rawText, delivered)
	attrs := map[string]any{
		"action": action, "tool": hc.Tool, "source_id": sid, "input_bytes": len(rawText), "returned_bytes": returned,
		"saved_bytes": saved, "saved_tokens": saved / 4, "digest": digestUsed, "indexed_bytes": src.Bytes, "chunks": src.Chunks,
	}
	for k, v := range q.Attrs() {
		attrs[k] = v
	}
	traces.Record(st, traces.Meta{TraceID: tid, Session: hc.Session, Project: hc.Project, Agent: agentOf(hc), Tool: hc.Tool, CallID: hc.CallID, MessageID: hc.MessageID},
		traces.Span{Name: "hook.after", StartNs: analyzeStart, EndNs: time.Now().UnixNano(), Attrs: attrs})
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
