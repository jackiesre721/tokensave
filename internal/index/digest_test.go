package index

import (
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
