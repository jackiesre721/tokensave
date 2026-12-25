package quality

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	raw := "FACT_PAYMENTS: retry maxAttempts=7 backoff=250ms\n" +
		"ERROR: connection refused port 6432 after timeout 45s\n" +
		strings.Repeat("- heartbeat ok latency=10ms\n", 40) +
		"FACT_AUTH: signing key rotates every 36 hours kid=key-2026-12\n"
	full := Check(raw, raw)
	if full.Score != 100 || full.CriticalLost != 0 || full.CriticalKept != 1 {
		t.Fatalf("identical should be 100: %+v", full)
	}
	digest := "- heartbeat ok latency=10ms\nFACT_PAYMENTS: retry maxAttempts=7 backoff=250ms\nFACT_AUTH: signing key rotates every 36 hours kid=key-2026-12\n"
	part := Check(raw, digest)
	if part.Score >= 100 || part.SalientKept == 0 {
		t.Fatalf("digest should lose something: %+v", part)
	}
	if part.CriticalLost != 1 {
		t.Fatalf("lost ERROR line must be counted: %+v", part)
	}
	if empty := Check(raw, ""); empty.Score != 0 || empty.CriticalLost != 1 {
		t.Fatalf("empty output: %+v", empty)
	}
}
