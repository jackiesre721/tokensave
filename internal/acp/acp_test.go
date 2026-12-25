package acp

import (
	"fmt"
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

func TestRefsAndRender(t *testing.T) {
	if IndexToRef(0) != "m00001" || IndexToRef(41) != "m00042" {
		t.Fatal("IndexToRef")
	}
	if i, ok := RefToIndex("m00042"); !ok || i != 41 {
		t.Fatalf("RefToIndex=%d,%v", i, ok)
	}
	if _, ok := RefToIndex("bad"); ok {
		t.Fatal("bad ref accepted")
	}
	if EstimateTokens("hello world!!") < 2 || EstimateTokens("你好世界") != 4 {
		t.Fatalf("EstimateTokens: %d %d", EstimateTokens("hello world!!"), EstimateTokens("你好世界"))
	}

	s := &State{NextRef: 1, Config: DefaultConfig()}
	msgs := []Message{}
	for i := 0; i < 30; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, Message{Role: role, Content: fmt.Sprintf("msg-%02d ", i) + strings.Repeat("word ", 200)})
	}
	msgs = s.AssignRefs(msgs)
	if msgs[0].Ref != "m00001" || msgs[29].Ref != "m00030" {
		t.Fatalf("refs: %+v", msgs)
	}
	// protected: first user + last 3 + tail token window (last 19 msgs * 252 tok = 4788; next would exceed 5000)
	prot := s.ProtectedRefs(msgs)
	for _, r := range []string{"m00001", "m00012", "m00028", "m00029", "m00030"} {
		if !prot[r] {
			t.Errorf("%s should be protected", r)
		}
	}
	if prot["m00002"] {
		t.Errorf("m00002 should be compressible")
	}

	res := s.ApplyCompression([]Range{{StartRef: "m00002", EndRef: "m00006", Summary: "The assistant explained the token saving architecture in detail.", Topic: "architecture"}}, msgs)
	if len(res.BlocksCreated) != 1 || len(res.Errors) > 0 {
		t.Fatalf("res=%+v", res)
	}
	b := s.Blocks[0]
	if b.BlockID != "b0" || b.StartRef != "m00002" || b.EndRef != "m00006" || !b.Active {
		t.Fatalf("block=%+v", b)
	}
	// overlap deactivates older block
	res2 := s.ApplyCompression([]Range{{StartRef: "m00005", EndRef: "m00012", Summary: "Second summary covering overlapping messages in the range."}}, msgs)
	if len(res2.BlocksCreated) != 1 {
		t.Fatalf("second compress failed: %+v", res2)
	}
	if s.Blocks[0].Active {
		t.Fatal("overlapping block should be inactive")
	}
	// invalid ref
	if r := s.ApplyCompression([]Range{{StartRef: "m99999", EndRef: "m99998", Summary: strings.Repeat("x", 50)}}, msgs); len(r.Errors) == 0 {
		t.Fatal("expected error for bad range")
	}
	// too short summary
	if r := s.ApplyCompression([]Range{{StartRef: "m00002", EndRef: "m00003", Summary: "short"}}, msgs); len(r.Errors) == 0 {
		t.Fatal("expected error for short summary")
	}

	// Render folds covered non-protected messages
	out := s.Render(msgs)
	joined := ""
	folded := false
	for _, m := range out {
		joined += m.Content + "\n"
		if strings.Contains(m.Content, "Second summary covering") {
			folded = true
		}
	}
	if !folded {
		t.Fatalf("active summary missing: %s", joined[:200])
	}
	if strings.Contains(joined, msgs[5].Content) {
		t.Fatal("covered message leaked into render")
	}
	if !strings.Contains(joined, msgs[0].Content) || !strings.Contains(joined, msgs[29].Content) {
		t.Fatal("uncovered messages missing")
	}
	// protected msg inside covered range remains visible
	// (m00012 is in b1 [m00005..m00012] and m00012 is in the protected tail → raw m00012 must appear)
	if !strings.Contains(joined, msgs[11].Content) {
		t.Fatal("protected message inside covered range was folded away")
	}

	// survival promotion
	for i := 0; i < DefaultConfig().PromotionThreshold; i++ {
		s.AdvanceSurvival()
	}
	if s.Blocks[1].Survived < DefaultConfig().PromotionThreshold {
		t.Fatalf("survived=%d", s.Blocks[1].Survived)
	}

	// search
	hits := s.Search("overlapping messages")
	if len(hits) == 0 || hits[0].BlockID != "b1" {
		t.Fatalf("search=%+v", hits)
	}

	// persistence
	st := testStore(t)
	if err := s.Save(st, "sess"); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(st, "sess")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Blocks) != len(s.Blocks) || loaded.NextBlock != s.NextBlock || loaded.NextRef != s.NextRef {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", loaded, s)
	}
	// fresh state for unknown session
	fresh, _ := Load(st, "nope")
	if fresh == nil || len(fresh.Blocks) != 0 {
		t.Fatalf("fresh: %+v", fresh)
	}

	// deactivate restores raws
	if _, err := loaded.DeactivateBlock("b1"); err != nil {
		t.Fatal(err)
	}
	out2 := loaded.Render(msgs)
	j2 := ""
	for _, m := range out2 {
		j2 += m.Content + "\n"
	}
	if strings.Contains(j2, "Second summary covering") {
		t.Fatal("deactivated block still rendered")
	}
	if !strings.Contains(j2, msgs[5].Content) {
		t.Fatal("restored raw message missing")
	}
}
