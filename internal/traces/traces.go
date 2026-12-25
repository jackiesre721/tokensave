// Package traces records one trace per tool call (messageable flow) and
// exports spans as OTLP/HTTP JSON when an OTLP endpoint is configured.
package traces

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"time"

	"tokensave/internal/app"
	"tokensave/internal/store"
)

// Meta identifies the trace (one tool call / one message step).
type Meta struct {
	TraceID   string
	Session   string
	Project   string
	Agent     string
	Tool      string
	CallID    string
	MessageID string
}

// Span is one timed step inside a trace.
type Span struct {
	TraceID      string
	SpanID       string
	ParentSpanID string
	Name         string
	StartNs      int64
	EndNs        int64
	Status       string
	Attrs        map[string]any
}

// DeriveTraceID returns a deterministic OTLP-compatible 32-hex trace id from
// agent/session/call, so the before, filter and after hook processes share it.
func DeriveTraceID(agent, session, callID string) string {
	if strings.TrimSpace(callID) == "" {
		return NewID(16)
	}
	sum := sha256.Sum256([]byte(agent + "|" + session + "|" + callID))
	return hex.EncodeToString(sum[:16])
}

// NewID returns n random bytes hex-encoded (16 bytes = 32 hex for trace ids,
// 8 bytes = 16 hex for span ids).
func NewID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (uint(i%8) * 8))
		}
	}
	return hex.EncodeToString(b)
}

// NewSpanID returns a 16-hex OTLP span id.
func NewSpanID() string { return NewID(8) }

// Record stores a span and merges trace metadata, then exports it over OTLP
// when TOKENSAVE_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_ENDPOINT is configured.
func Record(st *store.Store, m Meta, span Span) {
	if st == nil {
		return
	}
	if span.SpanID == "" {
		span.SpanID = NewSpanID()
	}
	if span.StartNs == 0 {
		span.StartNs = time.Now().UnixNano()
	}
	if span.EndNs < span.StartNs {
		span.EndNs = span.StartNs
	}
	attrs, _ := json.Marshal(span.Attrs)
	if attrs == nil {
		attrs = []byte("{}")
	}
	_, _ = st.DB.Exec(`INSERT INTO traces(trace_id,session,project,agent,tool,call_id,message_id,started_ns,ended_ns)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(trace_id) DO UPDATE SET
			session=CASE WHEN excluded.session<>'' THEN excluded.session ELSE traces.session END,
			project=CASE WHEN excluded.project<>'' THEN excluded.project ELSE traces.project END,
			agent=CASE WHEN excluded.agent<>'' THEN excluded.agent ELSE traces.agent END,
			tool=CASE WHEN excluded.tool<>'' THEN excluded.tool ELSE traces.tool END,
			call_id=CASE WHEN excluded.call_id<>'' THEN excluded.call_id ELSE traces.call_id END,
			message_id=CASE WHEN excluded.message_id<>'' THEN excluded.message_id ELSE traces.message_id END,
			started_ns=CASE WHEN traces.started_ns=0 OR excluded.started_ns<traces.started_ns THEN excluded.started_ns ELSE traces.started_ns END,
			ended_ns=CASE WHEN excluded.ended_ns>traces.ended_ns THEN excluded.ended_ns ELSE traces.ended_ns END`,
		m.TraceID, m.Session, m.Project, m.Agent, m.Tool, m.CallID, m.MessageID, span.StartNs, span.EndNs)
	_, _ = st.DB.Exec(`INSERT OR REPLACE INTO trace_spans(trace_id,span_id,parent_span_id,name,start_ns,end_ns,duration_ms,status,attrs)
		VALUES(?,?,?,?,?,?,?,?,?)`,
		m.TraceID, span.SpanID, span.ParentSpanID, span.Name, span.StartNs, span.EndNs,
		(span.EndNs-span.StartNs)/1_000_000, span.Status, string(attrs))
	if ep := OTLPEndpoint(); ep != "" {
		ExportOTLP(ep, m, span, attrs)
	}
}

// OTLPEnabled reports whether OTLP export is switched on. Export is opt-in
// for development: env TOKENSAVE_OTLP=1|0 overrides ~/.tokensave/config.json,
// and the default is off (no network calls from normal hook execution).
func OTLPEnabled() bool {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("TOKENSAVE_OTLP"))); v != "" {
		return v == "1" || v == "true" || v == "on" || v == "yes"
	}
	return app.LoadConfig().OTLP.Enabled
}

// OTLPEndpoint resolves the OTLP HTTP traces endpoint when export is enabled.
func OTLPEndpoint() string {
	if !OTLPEnabled() {
		return ""
	}
	if v := strings.TrimSpace(os.Getenv("TOKENSAVE_OTLP_ENDPOINT")); v != "" {
		return v
	}
	if v := strings.TrimSpace(app.LoadConfig().OTLP.Endpoint); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")); v != "" {
		v = strings.TrimRight(v, "/")
		if strings.HasSuffix(v, "/v1/traces") {
			return v
		}
		return v + "/v1/traces"
	}
	return ""
}
