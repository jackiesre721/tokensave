package dashboard

import (
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"tokensave/internal/traces"
)

type traceMeta struct {
	TraceID   string `json:"traceId"`
	Session   string `json:"session"`
	Project   string `json:"project"`
	Agent     string `json:"agent"`
	Tool      string `json:"tool"`
	CallID    string `json:"callId"`
	MessageID string `json:"messageId"`
	StartedNs int64  `json:"-"`
	EndedNs   int64  `json:"-"`
}

type traceSpanItem struct {
	SpanID       string         `json:"spanId"`
	ParentSpanID string         `json:"parentSpanId,omitempty"`
	Name         string         `json:"name"`
	StartNs      int64          `json:"startNs"`
	EndNs        int64          `json:"endNs"`
	OffsetMs     float64        `json:"offsetMs"`
	DurationMs   int64          `json:"durationMs"`
	Status       string         `json:"status,omitempty"`
	SavedBytes   int            `json:"savedBytes"`
	SavedTokens  int            `json:"savedTokens"`
	Attrs        map[string]any `json:"attrs"`
}

type traceSummary struct {
	traceMeta
	StartedAt           string          `json:"startedAt"`
	DurationMs          int64           `json:"durationMs"`
	Status              string          `json:"status"`
	RawBytes            int             `json:"rawBytes"`
	OutputBytes         int             `json:"outputBytes"`
	SavedBytes          int             `json:"savedBytes"`
	SavedTokens         int             `json:"savedTokens"`
	SavedPct            float64         `json:"savedPct"`
	Mechanism           string          `json:"mechanism"`
	QualityScore        int             `json:"qualityScore"`
	QualitySalientPct   float64         `json:"qualitySalientPct"`
	QualityCriticalLost int             `json:"qualityCriticalLost"`
	SpanCount           int             `json:"spanCount"`
	Spans               []traceSpanItem `json:"spans,omitempty"`
}

func attrInt(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		n, _ := v.Int64()
		return int(n)
	}
	return 0
}
func attrFloat(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		f, _ := v.Float64()
		return f
	}
	return 0
}
func attrStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func (s *Server) loadTraceSpans(traceID string) []traceSpanItem {
	rows, err := s.ST.DB.Query(`SELECT span_id, COALESCE(parent_span_id,''), name, start_ns, end_ns,
		COALESCE(duration_ms,0), COALESCE(status,''), COALESCE(attrs,'{}')
		FROM trace_spans WHERE trace_id=? ORDER BY start_ns ASC`, traceID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []traceSpanItem
	for rows.Next() {
		var it traceSpanItem
		var attrsJSON string
		if err := rows.Scan(&it.SpanID, &it.ParentSpanID, &it.Name, &it.StartNs, &it.EndNs, &it.DurationMs, &it.Status, &attrsJSON); err != nil {
			continue
		}
		it.Attrs = map[string]any{}
		_ = json.Unmarshal([]byte(attrsJSON), &it.Attrs)
		out = append(out, it)
	}
	return out
}

func summarizeTrace(m traceMeta, spans []traceSpanItem) traceSummary {
	t := traceSummary{traceMeta: m, SpanCount: len(spans), Spans: spans, QualityScore: -1}
	if m.StartedNs > 0 {
		t.StartedAt = time.Unix(0, m.StartedNs).UTC().Format(time.RFC3339Nano)
	}
	if m.EndedNs > m.StartedNs {
		t.DurationMs = (m.EndedNs - m.StartedNs) / 1_000_000
	}
	for i := range spans {
		if spans[i].StartNs >= m.StartedNs {
			spans[i].OffsetMs = float64(spans[i].StartNs-m.StartedNs) / 1e6
		}
		if spans[i].DurationMs == 0 && spans[i].EndNs >= spans[i].StartNs {
			spans[i].DurationMs = (spans[i].EndNs - spans[i].StartNs) / 1_000_000
		}
		switch spans[i].Name {
		case "filter.run":
			spans[i].SavedBytes = attrInt(spans[i].Attrs, "raw_bytes") - attrInt(spans[i].Attrs, "output_bytes")
		case "hook.after":
			spans[i].SavedBytes = attrInt(spans[i].Attrs, "input_bytes") - attrInt(spans[i].Attrs, "returned_bytes")
		case "hook.before":
			if attrStr(spans[i].Attrs, "action") == "deny" {
				spans[i].SavedBytes = attrInt(spans[i].Attrs, "denied_bytes")
			}
		}
		spans[i].SavedTokens = spans[i].SavedBytes / 4
		if attrStr(spans[i].Attrs, "quality_metric") == "text-retention-v2" {
			q := attrInt(spans[i].Attrs, "quality_score")
			if t.QualityScore < 0 || q < t.QualityScore {
				t.QualityScore = q
				t.QualitySalientPct = attrFloat(spans[i].Attrs, "quality_salient_pct")
			}
			t.QualityCriticalLost += attrInt(spans[i].Attrs, "quality_critical_lost")
		}
	}
	t.Spans = spans

	var filterRaw, filterOut int
	var filterNames []string
	hadFilter := false
	afterAction := ""
	afterInput, afterOutput := 0, 0
	deniedBytes := 0
	mechs := []string{}
	status := "ok"
	for _, sp := range spans {
		switch sp.Name {
		case "filter.run":
			hadFilter = true
			filterRaw += attrInt(sp.Attrs, "raw_bytes")
			filterOut += attrInt(sp.Attrs, "output_bytes")
			if f := attrStr(sp.Attrs, "filter"); f != "" {
				filterNames = append(filterNames, f)
			}
			if attrInt(sp.Attrs, "exit_code") != 0 {
				status = "error"
			}
		case "hook.after":
			afterAction = attrStr(sp.Attrs, "action")
			afterInput = attrInt(sp.Attrs, "input_bytes")
			afterOutput = attrInt(sp.Attrs, "returned_bytes")
		case "hook.before":
			if attrStr(sp.Attrs, "action") == "deny" {
				status = "denied"
				deniedBytes = attrInt(sp.Attrs, "denied_bytes")
			}
		}
	}

	raw, out := 0, 0
	switch {
	case hadFilter:
		raw, out = filterRaw, filterOut
		if len(filterNames) > 0 {
			mechs = append(mechs, "filter:"+strings.Join(filterNames, "+"))
		} else {
			mechs = append(mechs, "filter")
		}
		if afterAction == "replace" && afterOutput > 0 {
			out = afterOutput
			mechs = append(mechs, "after-replace")
		}
	case afterInput > 0:
		raw = afterInput
		if afterOutput > 0 {
			out = afterOutput
			if afterAction == "replace" || afterOutput != afterInput {
				mechs = append(mechs, "after-replace")
			} else {
				mechs = append(mechs, "indexed-only")
			}
		} else {
			out = afterInput
			mechs = append(mechs, "indexed-only")
		}
	case deniedBytes > 0:
		raw, out = deniedBytes, 0
		mechs = append(mechs, "deny")
	}
	// Keep signed savings so an increase is visible (never clamped to zero):
	// a positive number means saved tokens, a negative number means increase.
	t.RawBytes, t.OutputBytes = raw, out
	t.SavedBytes = raw - out
	t.SavedTokens = t.SavedBytes / 4
	if raw > 0 {
		t.SavedPct = float64(t.SavedBytes) * 100 / float64(raw)
	}
	t.Mechanism = strings.Join(mechs, " → ")
	t.Status = status
	return t
}

func (s *Server) queryTraces(project string, limit int) ([]traceSummary, error) {
	q := `SELECT trace_id, COALESCE(session,''), COALESCE(project,''), COALESCE(agent,''), COALESCE(tool,''),
		COALESCE(call_id,''), COALESCE(message_id,''), COALESCE(started_ns,0), COALESCE(ended_ns,0) FROM traces`
	args := []any{}
	if project != "" {
		q += ` WHERE project=?`
		args = append(args, project)
	}
	q += ` ORDER BY started_ns DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.ST.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []traceSummary{}
	for rows.Next() {
		var m traceMeta
		if err := rows.Scan(&m.TraceID, &m.Session, &m.Project, &m.Agent, &m.Tool, &m.CallID, &m.MessageID, &m.StartedNs, &m.EndedNs); err != nil {
			continue
		}
		spans := s.loadTraceSpans(m.TraceID)
		out = append(out, summarizeTrace(m, spans))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedNs > out[j].StartedNs })
	return out, nil
}

func (s *Server) handleTraces(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	limit := parseLimit(r, 50, 200)
	traces, err := s.queryTraces(project, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	// Omit spans from list responses; /api/traces/{id} returns the detail.
	direction := strings.TrimSpace(r.URL.Query().Get("direction"))
	out := traces[:0]
	for i := range traces {
		traces[i].Spans = nil
		switch direction {
		case "saving":
			if traces[i].SavedBytes <= 0 {
				continue
			}
		case "increase":
			if traces[i].SavedBytes >= 0 {
				continue
			}
		}
		out = append(out, traces[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"traces": out, "otlpEndpoint": otlpConfiguredEndpoint()})
}

func (s *Server) handleTracesCSV(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	limit := parseLimit(r, 500, 2000)
	items, err := s.queryTraces(project, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename=tokensave-traces.csv")
	w.Header().Set("Cache-Control", "no-store")
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"trace_id", "started_at", "project", "session", "agent", "tool", "call_id", "message_id",
		"raw_bytes", "output_bytes", "saved_bytes", "saved_tokens", "saved_pct", "mechanism", "status", "duration_ms", "spans"})
	for _, t := range items {
		_ = cw.Write([]string{
			t.TraceID, t.StartedAt, t.Project, t.Session, t.Agent, t.Tool, t.CallID, t.MessageID,
			itoa64(int64(t.RawBytes)), itoa64(int64(t.OutputBytes)), itoa64(int64(t.SavedBytes)),
			itoa64(int64(t.SavedTokens)), strconv.FormatFloat(t.SavedPct, 'f', 1, 64), t.Mechanism, t.Status,
			itoa64(t.DurationMs), itoa64(int64(t.SpanCount)),
		})
	}
	cw.Flush()
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

func (s *Server) handleTraceDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/traces/")
	id = strings.Trim(id, "/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "trace not found"})
		return
	}
	var m traceMeta
	err := s.ST.DB.QueryRow(`SELECT trace_id, COALESCE(session,''), COALESCE(project,''), COALESCE(agent,''), COALESCE(tool,''),
		COALESCE(call_id,''), COALESCE(message_id,''), COALESCE(started_ns,0), COALESCE(ended_ns,0) FROM traces WHERE trace_id=?`, id).
		Scan(&m.TraceID, &m.Session, &m.Project, &m.Agent, &m.Tool, &m.CallID, &m.MessageID, &m.StartedNs, &m.EndedNs)
	if err == sql.ErrNoRows {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "trace not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	spans := s.loadTraceSpans(m.TraceID)
	writeJSON(w, http.StatusOK, map[string]any{"trace": summarizeTrace(m, spans)})
}

func otlpConfiguredEndpoint() string { return traces.OTLPEndpoint() }

/*
	// Avoid importing internal/traces just for one env lookup; mirrors its rules.
	if v := strings.TrimSpace(osGetenv("TOKENSAVE_OTLP_ENDPOINT")); v != "" {
		return v
	}
	if v := strings.TrimSpace(osGetenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")); v != "" {
		return v
	}
	if v := strings.TrimSpace(osGetenv("OTEL_EXPORTER_OTLP_ENDPOINT")); v != "" {
		v = strings.TrimRight(v, "/")
		if strings.HasSuffix(v, "/v1/traces") {
			return v
		}
		return v + "/v1/traces"
	}
	return ""
}
*/
