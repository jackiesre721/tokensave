package dashboard

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tokensave/internal/store"
	"tokensave/internal/traces"
)

func TestCumulativeEstimate(t *testing.T) {
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	// Fake OpenCode DB with assistant request timestamps (ms).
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
	// ses_test usage: context = 100+900=1000, output+reasoning = 50+10=60, cost $0.50.
	if _, err := db.Exec(`INSERT INTO session_v2 VALUES('ses_test',100,50,10,900,0,0.5)`); err != nil {
		t.Fatal(err)
	}
	const baseMs = int64(1_700_000_000_000)
	tokJSON := `{"tokens":{"input":100,"cache":{"read":400}},"cost":0.1}`
	for _, ts := range []int64{baseMs + 1000, baseMs + 5000, baseMs + 6000, baseMs + 9000} {
		if _, err := db.Exec(`INSERT INTO session_message VALUES('ses_test','assistant',?,?)`, ts, tokJSON); err != nil {
			t.Fatal(err)
		}
	}
	// A user message must not count as an LLM request.
	if _, err := db.Exec(`INSERT INTO session_message VALUES('ses_test','user',?,'{}')`, baseMs+5500); err != nil {
		t.Fatal(err)
	}
	db.Close()
	t.Setenv("TOKENSAVE_OPENCODE_DB", ocDB)

	// Fake Claude transcript for a second session: duplicate assistant lines
	// sharing requestId must count once.
	clDir := t.TempDir()
	t.Setenv("TOKENSAVE_CLAUDE_PROJECTS", clDir)
	projDir := filepath.Join(clDir, "-Users-test-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := `{"type":"assistant","timestamp":"2026-12-25T10:00:00.000Z","requestId":"r0","message":{"id":"m0","usage":{"input_tokens":100,"cache_read_input_tokens":400,"output_tokens":20}}}
{"type":"assistant","timestamp":"2026-12-25T10:00:00.000Z","requestId":"r0","message":{"id":"m0","usage":{"input_tokens":100,"cache_read_input_tokens":400,"output_tokens":20}}}
{"type":"assistant","timestamp":"2026-12-25T10:00:05.000Z","requestId":"r1","message":{"id":"m1","usage":{"input_tokens":50,"output_tokens":10}}}
{"type":"assistant","timestamp":"2026-12-25T10:00:10.000Z","requestId":"r2","message":{"id":"m2","usage":{"input_tokens":30,"cache_creation_input_tokens":70,"output_tokens":5}}}
{"type":"user","timestamp":"2026-12-25T10:00:11.000Z"}
`
	if err := os.WriteFile(filepath.Join(projDir, "claude-sess.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Trace 1: ended at 3000ms -> 3 OpenCode requests after it (5000,6000,9000).
	// saved = (16000-4000)/4 = 3000 tokens; cumulative = 3000 * 3 = 9000.
	traces.Record(st, traces.Meta{TraceID: "t1", Session: "ses_test", Project: "p", Agent: "opencode", Tool: "shell"},
		traces.Span{Name: "hook.after", StartNs: (baseMs + 2000) * 1_000_000, EndNs: (baseMs + 3000) * 1_000_000,
			Attrs: map[string]any{"action": "replace", "input_bytes": 16000, "returned_bytes": 4000}})
	// Trace 2: Claude session, ended 10:00:02Z -> 2 unique requests after r0.
	// saved = 800/4 = 200 tokens; cumulative = 200 * 2 = 400.
	endClaude, _ := time.Parse(time.RFC3339Nano, "2026-12-25T10:00:02.000Z")
	traces.Record(st, traces.Meta{TraceID: "t2", Session: "claude-sess", Project: "p", Agent: "claude-code", Tool: "Bash"},
		traces.Span{Name: "hook.after", StartNs: endClaude.Add(-2 * time.Second).UnixNano(), EndNs: endClaude.UnixNano(),
			Attrs: map[string]any{"action": "replace", "input_bytes": 1000, "returned_bytes": 200}})

	ts := httptest.NewServer(New(st).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/api/summary?project=p")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sum struct {
		SavedTokens                    int     `json:"savedTokens"`
		EstimatedCumulativeSavedTokens int64   `json:"estimatedCumulativeSavedTokens"`
		CumulativeMultiplier           float64 `json:"cumulativeMultiplier"`
		TotalTokens                    int64   `json:"totalTokens"`
		TotalContextTokens             int64   `json:"totalContextTokens"`
		EstimatedSavedCostUsd          float64 `json:"estimatedSavedCostUsd"`
		SessionCostUsd                 float64 `json:"sessionCostUsd"`
		ActiveCostUsd                  float64 `json:"activeCostUsd"`
		ActiveContextTokens            int64   `json:"activeContextTokens"`
		AddedContextTokens             int64   `json:"addedContextTokens"`
		ActiveSince                    string  `json:"activeSince"`
		Cumulative                     struct {
			Available       bool `json:"available"`
			MatchedSessions int  `json:"matchedSessions"`
			TotalSessions   int  `json:"totalSessions"`
		} `json:"cumulative"`
		Breakdown []struct {
			Stage                 string `json:"stage"`
			CumulativeSavedTokens int64  `json:"cumulativeSavedTokens"`
		} `json:"breakdown"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sum); err != nil {
		t.Fatal(err)
	}
	if sum.EstimatedCumulativeSavedTokens != 9400 {
		t.Fatalf("cumulative = %d, want 9400", sum.EstimatedCumulativeSavedTokens)
	}
	if !sum.Cumulative.Available || sum.Cumulative.MatchedSessions != 2 || sum.Cumulative.TotalSessions != 2 {
		t.Fatalf("cumulative session stats wrong: %+v", sum.Cumulative)
	}
	if sum.CumulativeMultiplier != 2.9 {
		t.Fatalf("multiplier = %v, want 2.9", sum.CumulativeMultiplier)
	}
	var chanCum int64
	for _, b := range sum.Breakdown {
		chanCum += b.CumulativeSavedTokens
		if b.Stage == "hook" && b.CumulativeSavedTokens != 9400 {
			t.Fatalf("hook channel cumulative = %d, want 9400", b.CumulativeSavedTokens)
		}
	}
	if chanCum != sum.EstimatedCumulativeSavedTokens {
		t.Fatalf("channel cumulative sum %d != headline %d", chanCum, sum.EstimatedCumulativeSavedTokens)
	}
	// OpenCode ses_test: 1000 context + 60 output; Claude: 650 context + 35 output.
	if sum.TotalContextTokens != 1650 || sum.TotalTokens != 1745 {
		t.Fatalf("total tokens = %d (context %d), want 1745 (1650)", sum.TotalTokens, sum.TotalContextTokens)
	}
	// Active window: OpenCode requests after first trace = 3 * 500 = 1500;
	// Claude requests at/after first trace = 500 + 50 + 100 = 650.
	if sum.ActiveContextTokens != 2150 {
		t.Fatalf("active context tokens = %d, want 2150", sum.ActiveContextTokens)
	}
	if sum.ActiveSince == "" {
		t.Fatalf("activeSince should be set")
	}
	// Active window cost: 3 OpenCode requests * $0.10 = $0.30, active context
	// 2150 tokens; estimated saving 9400 tokens -> 9400 * 0.30 / 2150 = $1.31.
	if sum.EstimatedSavedCostUsd != 1.31 || sum.ActiveCostUsd != 0.3 || sum.SessionCostUsd != 0.5 {
		t.Fatalf("saved cost = %v active %v session %v, want 1.31 / 0.3 / 0.5", sum.EstimatedSavedCostUsd, sum.ActiveCostUsd, sum.SessionCostUsd)
	}
}
