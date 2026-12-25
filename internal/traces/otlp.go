package traces

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"tokensave/internal/app"
)

func otlpAttr(key string, value any) map[string]any {
	v := map[string]any{}
	switch t := value.(type) {
	case string:
		v["stringValue"] = t
	case bool:
		v["boolValue"] = t
	case int:
		v["intValue"] = itoa(int64(t))
	case int32:
		v["intValue"] = itoa(int64(t))
	case int64:
		v["intValue"] = itoa(t)
	case float32:
		v["doubleValue"] = float64(t)
	case float64:
		v["doubleValue"] = t
	default:
		b, _ := json.Marshal(t)
		v["stringValue"] = string(b)
	}
	return map[string]any{"key": key, "value": v}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// ExportOTLP sends one span to an OTLP/HTTP JSON endpoint (best-effort,
// short timeout; tracing must never block or break the agent).
func ExportOTLP(endpoint string, m Meta, span Span, attrsJSON []byte) {
	attrs := map[string]any{}
	_ = json.Unmarshal(attrsJSON, &attrs)
	spanAttrs := []map[string]any{
		otlpAttr("tokensave.trace_id", m.TraceID),
		otlpAttr("tokensave.session_id", m.Session),
		otlpAttr("tokensave.project", m.Project),
		otlpAttr("tokensave.agent", m.Agent),
		otlpAttr("tokensave.tool", m.Tool),
		otlpAttr("tokensave.call_id", m.CallID),
		otlpAttr("tokensave.message_id", m.MessageID),
	}
	for k, v := range attrs {
		_ = k
		_ = v
	}
	for _, k := range sortedKeys(attrs) {
		spanAttrs = append(spanAttrs, otlpAttr(k, attrs[k]))
	}
	status := map[string]any{"code": 1}
	if strings.EqualFold(span.Status, "error") {
		status["code"] = 2
	}
	payload := map[string]any{
		"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": []any{
				otlpAttr("service.name", "tokensave"),
				otlpAttr("service.version", app.Version),
			}},
			"scopeSpans": []any{map[string]any{
				"scope": map[string]any{"name": "tokensave", "version": app.Version},
				"spans": []any{map[string]any{
					"traceId":           m.TraceID,
					"spanId":            span.SpanID,
					"parentSpanId":      span.ParentSpanID,
					"name":              span.Name,
					"kind":              1,
					"startTimeUnixNano": itoa(span.StartNs),
					"endTimeUnixNano":   itoa(span.EndNs),
					"attributes":        spanAttrs,
					"status":            status,
				}},
			}},
		}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	client := &http.Client{Timeout: 400 * time.Millisecond}
	req, err := http.NewRequest("POST", endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// small maps; insertion sort avoids extra imports
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
