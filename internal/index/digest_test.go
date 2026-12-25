package index

import (
	"fmt"
	"strings"
	"testing"
)

func TestDigestChunksKeepsFactsAndShrinks(t *testing.T) {
	template := "- worker heartbeat ok latency=10ms pending=3 queue=demo-node-empty\n"
	chunks := []Chunk{
		{Ord: 0, Text: "REPORT\n" + strings.Repeat(template, 22) + "FACT_ALPHA: retry budget uses maxAttempts=7 and backoff=250ms.\n" + strings.Repeat(template, 5)},
		{Ord: 1, Text: "SECTION 02\n" + strings.Repeat(template, 24) + "FACT_BETA: failover timeout is 45 seconds on port 6432.\n"},
		{Ord: 2, Text: "SECTION 03\n" + strings.Repeat(template, 23) + "FACT_GAMMA: rollback requires migration 0042 behind ROLLBACK_SAFE.\n"},
		{Ord: 3, Text: "SECTION 04\n" + strings.Repeat(template, 24) + "FACT_DELTA: eviction uses LRU maxSize=4096 ttl=300s.\n"},
		{Ord: 4, Text: "SECTION 05\n" + strings.Repeat(template, 24) + "FACT_EPSILON: signing key rotates every 36 hours, kid=key-2026-12.\n"},
	}
	total := 0
	for _, c := range chunks {
		total += len(c.Text)
	}
	digest := DigestChunks(chunks, 1600)
	if len(digest) > 1600 {
		t.Fatalf("digest exceeds budget: %d", len(digest))
	}
	for _, fact := range []string{"FACT_ALPHA", "FACT_BETA", "FACT_GAMMA", "FACT_DELTA", "FACT_EPSILON"} {
		if !strings.Contains(digest, fact) {
			t.Fatalf("digest lost %s:\n%s", fact, digest)
		}
	}
	if len(digest) > total/5 {
		t.Fatalf("digest did not compress enough: %d of %d", len(digest), total)
	}
	if strings.Count(digest, "worker heartbeat") > 6 {
		t.Fatalf("digest keeps too many repeated template lines:\n%s", digest)
	}
	if !strings.Contains(digest, "--- chunk 2 (digest) ---") {
		t.Fatalf("digest missing chunk headers:\n%s", digest)
	}
}

func TestHasIntentMatch(t *testing.T) {
	chunks := []Chunk{{Text: "deploy rollback requires migration 0042"}, {Text: "cache LRU ttl"}}
	if !HasIntentMatch(chunks, "what is the rollback migration?") {
		t.Fatal("expected intent match on rollback")
	}
	if HasIntentMatch(chunks, "zebra llama") {
		t.Fatal("unexpected intent match")
	}
}

func TestDigestChunksSingleChunkClips(t *testing.T) {
	got := DigestChunks([]Chunk{{Text: strings.Repeat("abcdefghij", 50)}}, 60)
	if len(got) > 60 || !strings.HasSuffix(got, "…") {
		t.Fatalf("single chunk clip failed: %d %q", len(got), got)
	}
}

func TestCoverageDigestBeatsScoreAtSameBudget(t *testing.T) {
	var lines []string
	for i := 0; i < 160; i++ {
		switch i % 4 {
		case 0:
			lines = append(lines, fmt.Sprintf("handler_%d: request failed code=%d timeout after %dms", i, 500+i, 20+i))
		case 1:
			lines = append(lines, fmt.Sprintf("const option_%d = configure_%d(default_%d)", i, i*7, i))
		case 2:
			lines = append(lines, fmt.Sprintf("level=info service_%d rows=%d latency_ms=%d", i, i*13, 10+i))
		default:
			lines = append(lines, fmt.Sprintf("module_%d::component_%d rendered element_%d", i, i, i*3))
		}
	}
	text := strings.Join(lines, "\n")
	var chunks []Chunk
	for i := 0; i < len(lines); i += 30 {
		hi := i + 30
		if hi > len(lines) {
			hi = len(lines)
		}
		chunks = append(chunks, Chunk{Ord: i / 30, Text: strings.Join(lines[i:hi], "\n"), Bytes: len(strings.Join(lines[i:hi], "\n"))})
	}
	budget := len(text) / 2
	base := DigestChunks(chunks, budget)
	cov := CoverageDigest(chunks, budget)
	if cov == "" || len(cov) > budget {
		t.Fatalf("coverage digest invalid: %d bytes budget %d", len(cov), budget)
	}
	if len(cov) > len(base)+1024 {
		t.Fatalf("coverage digest too large: %d vs baseline %d", len(cov), len(base))
	}
	// Coverage selection should retain more distinct salient tokens.
	count := func(s string) int {
		seen := map[string]bool{}
		for _, w := range strings.Fields(s) {
			w = strings.Trim(w, ",()[]{};:")
			if len(w) >= 5 {
				seen[w] = true
			}
		}
		return len(seen)
	}
	if count(cov) < count(base) {
		t.Fatalf("coverage digest retains fewer distinct tokens: %d < %d", count(cov), count(base))
	}
}

func TestCoverageDigestWithIntentPrioritisesCommandTarget(t *testing.T) {
	var lines []string
	for i := 0; i < 200; i++ {
		lines = append(lines, fmt.Sprintf("handler_%d: processed item_%d with latency_%dms", i, i*3, i+7))
	}
	lines[120] = "const projectTree: Scenario = { id: \"projectTree\", run: expandAndScrollProjectTree };"
	text := strings.Join(lines, "\n")
	chunks := []Chunk{{Ord: 0, Text: text, Bytes: len(text)}}
	budget := len(text) / 3
	generic := CoverageDigest(chunks, budget)
	intent := CoverageDigestWithIntent(chunks, budget, `cd /Users/richie/openidea && grep -n "projectTree" -A90 perf/scenarios.ts`)
	if !strings.Contains(intent, "projectTree") {
		t.Fatalf("intent digest dropped the target line:\n%s", intent)
	}
	if len(generic) > 0 && strings.Contains(generic, "expandAndScrollProjectTree") && strings.Contains(generic, "Scenario") {
		t.Logf("generic digest also kept target (fine): %d bytes", len(generic))
	}
	if len(intent) > budget {
		t.Fatalf("intent digest exceeds budget: %d > %d", len(intent), budget)
	}
}
