package dashboard

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"tokensave/internal/store"
	"tokensave/internal/traces"
)

// TestSummaryMetricDefinitions pins the dashboard's metric vocabulary so the
// meaning of each number cannot drift again:
//
//	headline        estimatedCumulativeSavedTokens = sum of channel cumulativeSavedTokens
//	compression     savingRatePct = one-shot saved bytes / processed raw bytes
//	saved share     cumulativeSavedPct = estimatedCumulativeSavedTokens / activeContextTokens
//	active total    activeContextTokens = context tokens sent after activation
//	whole session   totalTokens = entire session tokens (including before activation)
func TestSummaryMetricDefinitions(t *testing.T) {
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	ocDB := filepath.Join(t.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE session_message(session_id TEXT, type TEXT, time_created INTEGER, data TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE session_v2(id TEXT, tokens_input INTEGER, tokens_output INTEGER,
		tokens_reasoning INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, cost REAL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_v2 VALUES('ses_m',400,50,0,15600,0,0.3)`); err != nil {
		t.Fatal(err)
	}
	const baseMs = int64(1_700_000_000_000)
	tokJSON := `{"tokens":{"input":100,"cache":{"read":3900}},"cost":0.1}`
	// One request before activation (should not count in active window) and
	// three after it.
	for _, ts := range []int64{baseMs - 5000, baseMs + 5000, baseMs + 6000, baseMs + 9000} {
		if _, err := db.Exec(`INSERT INTO session_message VALUES('ses_m','assistant',?,?)`, ts, tokJSON); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	t.Setenv("TOKENSAVE_OPENCODE_DB", ocDB)
	t.Setenv("TOKENSAVE_CLAUDE_PROJECTS", t.TempDir())

	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Saved bytes 4000 -> 1000 tokens one-shot; ended before the 3 later requests.
	traces.Record(st, traces.Meta{TraceID: "tm", Session: "ses_m", Project: "p", Agent: "opencode", Tool: "shell"},
		traces.Span{Name: "hook.after", StartNs: (baseMs + 2000) * 1_000_000, EndNs: (baseMs + 3000) * 1_000_000,
			Attrs: map[string]any{"action": "replace", "input_bytes": 8000, "returned_bytes": 4000}})

	ts := httptest.NewServer(New(st).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/summary?project=p")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var d map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		t.Fatal(err)
	}
	num := func(k string) float64 {
		v, _ := d[k].(float64)
		return v
	}
	cum := num("estimatedCumulativeSavedTokens")
	active := num("activeContextTokens")
	pct := num("cumulativeSavedPct")
	if cum != 3000 || active != 12000 {
		t.Fatalf("cum=%v active=%v, want 3000/12000", cum, active)
	}
	if pct != round1(cum*100/active) {
		t.Fatalf("cumulativeSavedPct = %v, want saved/active = %v", pct, round1(cum*100/active))
	}
	var sum float64
	for _, item := range d["breakdown"].([]any) {
		b := item.(map[string]any)
		if v, ok := b["cumulativeSavedTokens"].(float64); ok {
			sum += v
		}
	}
	if sum != cum {
		t.Fatalf("channel cumulative sum %v != headline %v", sum, cum)
	}
	if num("totalTokens") < active {
		t.Fatalf("totalTokens %v < activeContextTokens %v", num("totalTokens"), active)
	}
}

func TestPageLabelsAreStable(t *testing.T) {
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ts := httptest.NewServer(New(st).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	page := string(b)
	for _, label := range []string{"累计节省 Token", "工具输出压缩率", "累计节省 ", "开启后总 Token", "会话总 Token"} {
		if !strings.Contains(page, label) {
			t.Fatalf("page missing label %q", label)
		}
	}
}
