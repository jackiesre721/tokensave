package index

import (
	"strconv"
	"strings"
	"testing"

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

func TestChunkText(t *testing.T) {
	para := strings.Repeat("word ", 300) // 1500 bytes
	text := para + "\n\n" + para + "\n\n" + para
	chunks := ChunkText(text, 1000)
	if len(chunks) < 3 {
		t.Fatalf("expected >=3 chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if c.Bytes > 1000 {
			t.Errorf("chunk %d too big: %d", i, c.Bytes)
		}
	}
	// hard split of a single huge line
	big := strings.Repeat("x", 2500)
	cs := ChunkText(big, 1000)
	if len(cs) != 3 {
		t.Fatalf("hard split: got %d", len(cs))
	}
}

func TestIndexSearchAndPick(t *testing.T) {
	st := testStore(t)
	content := strings.Repeat("Alpha beta gamma lorem ipsum dolor sit amet.\n", 80) +
		"\nThe secret launch code is ZEBRA-42 for project Falcon.\n" +
		strings.Repeat("delta epsilon zeta tail padding.\n", 80)
	src, err := IndexText(st, "proj", "sess1", "agent", "content", "notes.txt", content)
	if err != nil {
		t.Fatal(err)
	}
	if src.Chunks < 2 || src.SourceID == 0 {
		t.Fatalf("unexpected index result: %+v", src)
	}
	// exact token
	res, err := Search(st, SearchOpts{Queries: []string{"ZEBRA-42"}, Project: "proj", Session: "sess1", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Snippet, "ZEBRA-42") {
		t.Fatalf("exact search failed: %+v", res.Hits)
	}
	// substring (trigram) fallback with partial token
	res, _ = Search(st, SearchOpts{Queries: []string{"EBRA-4"}, Project: "proj", Session: "sess1", Limit: 5})
	if len(res.Hits) == 0 {
		t.Fatalf("substring/trigram search found nothing")
	}
	// source filter: matching "sN" must actually find the chunk (regression:
	// FTS5 source_id is UNINDEXED and compared as text, never matching ints),
	// and a non-matching id must return nothing.
	res, _ = Search(st, SearchOpts{Queries: []string{"Falcon"}, Project: "proj", Source: "s999", Limit: 5})
	if len(res.Hits) != 0 {
		t.Fatalf("source filter ignored: %+v", res.Hits)
	}
	res, _ = Search(st, SearchOpts{Queries: []string{"Falcon"}, Project: "proj", Source: "s" + strconv.FormatInt(src.SourceID, 10), Limit: 5})
	if len(res.Hits) == 0 || !strings.Contains(res.Hits[0].Snippet, "Falcon") {
		t.Fatalf("source filter with matching id failed: %+v", res.Hits)
	}
	// session isolation
	res, _ = Search(st, SearchOpts{Queries: []string{"ZEBRA-42"}, Project: "proj", Session: "other", Limit: 5})
	if len(res.Hits) != 0 {
		t.Fatalf("session filter ignored: %+v", res.Hits)
	}
	// PickByIntent selects the relevant chunk first
	chunks, _ := SourceChunks(st, src.SourceID)
	picked := PickByIntent(chunks, "secret launch code ZEBRA-42", 1000)
	if len(picked) == 0 || !strings.Contains(picked[0].Text, "ZEBRA-42") {
		t.Fatalf("PickByIntent picked wrong chunk: %+v", picked)
	}
	// Tokenize/BuildFTSQuery
	toks := Tokenize("ZEBRA-42, Falcon!")
	if len(toks) != 3 {
		t.Fatalf("tokens=%q", toks)
	}
}
