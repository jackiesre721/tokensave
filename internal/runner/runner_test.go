package runner

import (
	"strings"
	"testing"

	"tokensave/internal/filter"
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

func TestFilterLookup(t *testing.T) {
	if filter.Lookup("git status") == nil {
		t.Fatal("expected git status to match a filter")
	}
	if filter.Lookup("seq 1 10") != nil {
		t.Fatal("seq should not match a filter")
	}
}

func TestRunTruncateAndRecall(t *testing.T) {
	st := testStore(t)
	res := Run(st, "seq 1 4000", Options{Project: "p", Agent: "test", MaxInline: 1200, RecallMin: 500})
	if !res.Truncated {
		t.Fatalf("expected truncation, out=%d", res.OutBytes)
	}
	if res.RecallHash == "" || !strings.Contains(res.Output, "tokensave recall "+res.RecallHash) {
		t.Fatalf("missing recall hint in output:\n%s", res.Output[len(res.Output)-200:])
	}
	if res.OutBytes > 1400 {
		t.Fatalf("output too big: %d", res.OutBytes)
	}
	cmd, body, err := st.GetRecall(res.RecallHash)
	if err != nil {
		t.Fatal(err)
	}
	if cmd != "seq 1 4000" || !strings.Contains(body, "4000") {
		t.Fatalf("recall body wrong: cmd=%q len=%d", cmd, len(body))
	}
	g, _ := st.Gain("p")
	if g.Commands != 1 || g.RawBytes <= g.OutBytes {
		t.Fatalf("gain not recorded: %+v", g)
	}
}

func TestRunFilterNeverWorse(t *testing.T) {
	st := testStore(t)
	// A filter applies only on match; unmatched command passes through.
	res := Run(st, "printf 'hello\\n'", Options{Project: "p", NoHistory: true})
	if res.ExitCode != 0 || strings.TrimSpace(res.Output) != "hello" {
		t.Fatalf("unexpected: %+v", res)
	}
	if res.FilterName != "" {
		t.Fatalf("unexpected filter %q", res.FilterName)
	}
	// Explicit filter on non-matching input must not produce a worse/empty output.
	res2 := Run(st, "printf 'x\\n'", Options{Project: "p", FilterName: "go-test", NoHistory: true})
	if strings.TrimSpace(res2.Output) != "x" {
		t.Fatalf("explicit filter broke output: %q", res2.Output)
	}
}
