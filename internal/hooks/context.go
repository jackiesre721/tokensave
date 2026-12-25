package hooks

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"tokensave/internal/filter"
	"tokensave/internal/index"
	"tokensave/internal/quality"
	"tokensave/internal/store"
	"tokensave/internal/traces"
)

// ContextItem is one historical tool result sent from the OpenCode plugin's
// context hook. The plugin passes only uncompressed, large tool results; the
// returned output replaces the result in the outgoing model request (the
// persisted transcript is untouched).
type ContextItem struct {
	ID    string `json:"id"`
	Tool  string `json:"tool"`
	Text  string `json:"text"`
	Label string `json:"label"`
	Bytes int    `json:"bytes,omitempty"`
}

// ContextRequest is the batch payload for `tokensave hook opencode context`.
type ContextRequest struct {
	Session    string        `json:"session"`
	Directory  string        `json:"directory"`
	Agent      string        `json:"agent"`
	Items      []ContextItem `json:"items"`
	Reasonings []ContextItem `json:"reasonings"`
}

// HandleContext compresses large historical tool outputs that were persisted
// before tokensave was active (or bypassed the after hook). Each unique output
// is indexed once so the model can recover the full text via ts_search, and a
// normal hook.after trace is recorded so dashboard savings include this lane.
func HandleContext(st *store.Store, req ContextRequest) map[string]any {
	result := map[string]any{}
	items := map[string]any{}
	result["items"] = items
	if st == nil || (len(req.Items) == 0 && len(req.Reasonings) == 0) {
		return result
	}
	root := absRoot(req.Directory)
	project := projectName(root)
	if req.Session != "" {
		// The context hook payload may carry no project directory (plugin setup
		// ctx has none in OpenCode v2); resolve attribution from prior traces or
		// events of the same session instead of the process cwd.
		var p string
		if st.DB.QueryRow(`SELECT project FROM traces WHERE session=? AND project<>'' GROUP BY project ORDER BY COUNT(*) DESC LIMIT 1`, req.Session).Scan(&p) == nil && p != "" {
			project = p
		} else if st.DB.QueryRow(`SELECT project FROM events WHERE session=? AND project<>'' GROUP BY project ORDER BY COUNT(*) DESC LIMIT 1`, req.Session).Scan(&p) == nil && p != "" {
			project = p
		}
	}
	agent := req.Agent
	if agent == "" {
		agent = "opencode"
	}
	threshold := envBound("TOKENSAVE_POST_BYTES", PostIndexBytes, 200, 100000)
	pct := envBound("TOKENSAVE_DIGEST_PCT", 38, 10, 90)
	minBudget := envBound("TOKENSAVE_MIN_BUDGET", 600, 200, 8000)

	for _, it := range req.Items {
		raw := it.Text
		if len(raw) < threshold || strings.Contains(raw, "[tokensave] output indexed as source") ||
			strings.Contains(raw, "[tokensave] output compressed (source") {
			continue
		}
		text := filter.CleanOutput(raw)
		if len(text) < threshold {
			continue
		}
		label := filter.RedactSecrets(strings.TrimSpace(it.Label))
		if label == "" {
			label = it.Tool + " output"
		}
		content := filter.RedactSecrets(text)
		id := it.ID
		if id == "" {
			sum := sha1.Sum([]byte(raw))
			id = hex.EncodeToString(sum[:8])
		}
		// Reuse an existing source when the same historical output was already
		// indexed (e.g. plugin restart), avoiding duplicate storage.
		var sourceID int64
		if err := st.DB.QueryRow(`SELECT id FROM sources WHERE project=? AND session=? AND label=? AND bytes=? ORDER BY id LIMIT 1`,
			project, req.Session, label, len(content)).Scan(&sourceID); err != nil {
			src, err := index.IndexText(st, project, req.Session, agent, "cmd", label, content)
			if err != nil {
				continue
			}
			sourceID = src.SourceID
		}
		chunks, _ := index.SourceChunks(st, sourceID)
		if len(chunks) == 0 {
			continue
		}
		inlineBudget := PostInlineBudget
		if target := len(content) * pct / 100; target < inlineBudget {
			inlineBudget = target
		}
		if inlineBudget < minBudget {
			inlineBudget = minBudget
		}
		digest := index.CoverageDigestWithIntent(chunks, inlineBudget-180, label)
		if digest == "" {
			continue
		}
		sid := fmt.Sprintf("s%d", sourceID)
		out := fmt.Sprintf("[tokensave] output compressed (source %s, full text searchable via ts_search)\n%s", sid, digest)
		if len(out) >= len(raw) {
			continue
		}
		items[id] = map[string]any{"action": "replace", "output": out, "source": sid}

		// Record one-shot saving once per output (deterministic trace/span id).
		tid := traces.DeriveTraceID(agent, req.Session, "ctx:"+id)
		spanID := "ctx-" + id
		var exists int
		if st.DB.QueryRow(`SELECT 1 FROM trace_spans WHERE trace_id=? AND span_id=?`, tid, spanID).Scan(&exists) == nil {
			continue
		}
		hc := BatchContext{Project: project, Root: root, Agent: agent, Session: req.Session, Tool: it.Tool, CallID: id}
		returned := len(out)
		saved := len(raw) - returned
		if saved < 0 {
			saved = 0
		}
		recordEvent(st, hc, "index", sid, label, true, 0,
			"compressed historical output into "+itoa(len(chunks))+" chunks", len(raw), returned)
		q := quality.Check(raw, out)
		attrs := map[string]any{
			"action": "replace", "tool": it.Tool, "source_id": sid, "input_bytes": len(raw), "returned_bytes": returned,
			"saved_bytes": saved, "saved_tokens": saved / 4, "digest": true, "context_compress": true,
			"indexed_bytes": len(content), "chunks": len(chunks),
		}
		for k, v := range q.Attrs() {
			attrs[k] = v
		}
		now := time.Now()
		traces.Record(st, traces.Meta{TraceID: tid, Session: req.Session, Project: project, Agent: agent, Tool: it.Tool, CallID: id},
			traces.Span{SpanID: spanID, Name: "hook.after", StartNs: now.UnixNano(), EndNs: time.Now().UnixNano(), Attrs: attrs})
	}
	// Old assistant reasoning parts (stripped by the plugin from outgoing
	// requests) are recorded as savings without indexing: reasoning is not
	// needed for later turns and is not recoverable via ts_search.
	for _, r := range req.Reasonings {
		if r.Bytes <= 0 || r.ID == "" {
			continue
		}
		tid := traces.DeriveTraceID(agent, req.Session, "reason:"+r.ID)
		spanID := "reason-" + r.ID
		var exists int
		if st.DB.QueryRow(`SELECT 1 FROM trace_spans WHERE trace_id=? AND span_id=?`, tid, spanID).Scan(&exists) == nil {
			continue
		}
		hc := BatchContext{Project: project, Root: root, Agent: agent, Session: req.Session, Tool: "reasoning", CallID: r.ID}
		recordEvent(st, hc, "index", "context", "reasoning", true, 0, "stripped historical reasoning", r.Bytes, 0)
		attrs := map[string]any{
			"action": "replace", "tool": "reasoning", "input_bytes": r.Bytes, "returned_bytes": 0,
			"saved_bytes": r.Bytes, "saved_tokens": r.Bytes / 4, "digest": true, "context_compress": true,
			"reasoning_strip": true, "quality_score": 100, "quality_salient_pct": 100,
		}
		now := time.Now()
		traces.Record(st, traces.Meta{TraceID: tid, Session: req.Session, Project: project, Agent: agent, Tool: "reasoning", CallID: r.ID},
			traces.Span{SpanID: spanID, Name: "hook.after", StartNs: now.UnixNano(), EndNs: time.Now().UnixNano(), Attrs: attrs})
	}
	return result
}
