// Package acp is a minimal conversation-folding kernel ported from
// billion-context: numbered message refs, compression blocks with summaries,
// protected-recent window, compressible range selection, and decompression.
//
// It is host-agnostic and stateless (state marshals to JSON, persisted per
// session in the acp_sessions table). AssignRefs numbers incoming messages
// monotonically (m00001, m00002, ...); ApplyCompression records which ref
// ranges a summary covers; Render replaces covered messages with summary
// blocks while keeping the protected recent window and the first user message.
package acp

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"tokensave/internal/store"
)

// Config mirrors the useful defaults from billion-context's kernel.
type Config struct {
	PreserveRecentMessages int `json:"preserveRecentMessages"`
	PreserveRecentTokens   int `json:"preserveRecentTokens"`
	MinCompressRange       int `json:"minCompressRange"` // tokens
	PromotionThreshold     int `json:"promotionThreshold"`
	MaxSummaryChars        int `json:"maxSummaryChars"`
}

func DefaultConfig() Config {
	return Config{PreserveRecentMessages: 3, PreserveRecentTokens: 5000, MinCompressRange: 1500, PromotionThreshold: 5, MaxSummaryChars: 20000}
}

// Message is a minimal chat message for the folding pipeline.
type Message struct {
	Ref     string `json:"ref"`
	Role    string `json:"role"` // user | assistant | tool
	Content string `json:"content"`
	Tokens  int    `json:"tokens,omitempty"`
}

// Block is a compressed conversation section.
type Block struct {
	BlockID          string   `json:"blockId"` // b0, b1, ...
	Topic            string   `json:"topic,omitempty"`
	Summary          string   `json:"summary"`
	StartRef         string   `json:"startRef"`
	EndRef           string   `json:"endRef"`
	CompressedTokens int      `json:"compressedTokens"`
	SummaryTokens    int      `json:"summaryTokens"`
	CreatedAt        int64    `json:"createdAt"`
	Active           bool     `json:"active"`
	Survived         int      `json:"survived"` // number of turns the block has been active
	PreviousSummary  string   `json:"previousSummary,omitempty"`
	Covered          []string `json:"covered,omitempty"` // refs covered when range is non-contiguous
}

// State is the serializable folding state of one conversation.
type State struct {
	NextRef          int      `json:"nextRef"`         // next ref number to assign
	NextBlock        int      `json:"nextBlock"`       // next block number
	Blocks           []Block  `json:"blocks"`          // creation order
	Refs             []string `json:"refs,omitempty"`  // known refs in order (for range math)
	TotalCompressed  int      `json:"totalCompressed"` // tokens folded by active blocks
	CompressionCount int      `json:"compressionCount"`
	Config           Config   `json:"config"`
	UpdatedAt        int64    `json:"updatedAt"`
}

var refRe = regexp.MustCompile(`^m(\d{5,})$`)

// IndexToRef converts a 0-based message index to a ref string.
func IndexToRef(i int) string { return fmt.Sprintf("m%05d", i+1) }

// RefToIndex converts a ref to its 0-based index; ok=false if malformed.
func RefToIndex(ref string) (int, bool) {
	m := refRe.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 0, false
	}
	return n - 1, true
}

// AssignRefs assigns refs to messages that don't have one yet and records
// them in state; existing refs are preserved (never reused).
func (s *State) AssignRefs(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		if m.Ref == "" {
			if s.NextRef < 1 {
				s.NextRef = 1
			}
			m.Ref = IndexToRef(s.NextRef - 1)
			s.NextRef++
			s.Refs = append(s.Refs, m.Ref)
		}
		if m.Tokens == 0 {
			m.Tokens = EstimateTokens(m.Content)
		}
		out[i] = m
	}
	s.touch()
	return out
}

// EstimateTokens is the cheap local heuristic: ~4 bytes per token for ASCII,
// ~1 token per CJK rune. Same spirit as billion-context's estimate tokenizer.
func EstimateTokens(text string) int {
	ascii := 0
	other := 0
	for _, r := range text {
		if r < 128 {
			ascii++
		} else {
			other++
		}
	}
	t := (ascii+3)/4 + other
	if t == 0 && len(text) > 0 {
		t = 1
	}
	return t
}

// ProtectedRefs computes the refs that must not be folded: the last N
// messages plus a backward token window, including full tool exchanges.
func (s *State) ProtectedRefs(msgs []Message) map[string]bool {
	cfg := s.config()
	protected := map[string]bool{}
	if len(msgs) == 0 {
		return protected
	}
	// First user message is pinned unconditionally.
	for _, m := range msgs {
		if m.Role == "user" {
			protected[m.Ref] = true
			break
		}
	}
	start := len(msgs) - cfg.PreserveRecentMessages
	if start < 0 {
		start = 0
	}
	tok := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		tok += msgs[i].Tokens
		if tok > cfg.PreserveRecentTokens {
			if i+1 < start {
				start = i + 1
			}
			break
		}
		start = i
	}
	for i := start; i < len(msgs); i++ {
		protected[msgs[i].Ref] = true
	}
	// Close tool-call/result gaps: a protected tool result keeps its
	// immediately preceding assistant message protected too.
	for i := 1; i < len(msgs); i++ {
		if protected[msgs[i].Ref] && msgs[i].Role == "tool" && msgs[i-1].Role == "assistant" {
			protected[msgs[i-1].Ref] = true
		}
	}
	return protected
}

// Range is a request to fold startRef..endRef into one summary block.
type Range struct {
	StartRef string `json:"startRef"`
	EndRef   string `json:"endRef"`
	Summary  string `json:"summary"`
	Topic    string `json:"topic,omitempty"`
}

// ApplyResult reports what ApplyCompression did.
type ApplyResult struct {
	BlocksCreated    []Block  `json:"blocksCreated"`
	TokensCompressed int      `json:"tokensCompressed"`
	Errors           []string `json:"errors,omitempty"`
}

// ApplyCompression folds the given ranges into new blocks. Ranges are
// validated (ref format, summary length), active blocks covering overlapping
// refs are superseded, and covered refs recorded.
func (s *State) ApplyCompression(ranges []Range, msgs []Message) ApplyResult {
	cfg := s.config()
	res := ApplyResult{}
	byRef := map[string]Message{}
	for _, m := range msgs {
		byRef[m.Ref] = m
	}
	protected := s.ProtectedRefs(msgs)
	for _, rg := range ranges {
		si, ok1 := RefToIndex(rg.StartRef)
		ei, ok2 := RefToIndex(rg.EndRef)
		if !ok1 || !ok2 {
			res.Errors = append(res.Errors, fmt.Sprintf("invalid ref range %q..%q (expected mNNNNN)", rg.StartRef, rg.EndRef))
			continue
		}
		if si > ei {
			si, ei = ei, si
		}
		summary := strings.TrimSpace(rg.Summary)
		if len(summary) < 30 {
			res.Errors = append(res.Errors, fmt.Sprintf("%s..%s: summary too short (min 30 chars; must be self-contained)", rg.StartRef, rg.EndRef))
			continue
		}
		if len(summary) > cfg.MaxSummaryChars {
			summary = summary[:cfg.MaxSummaryChars] + "…"
		}
		if s.NextBlock == 0 && len(s.Blocks) == 0 {
			s.NextBlock = 0
		}
		// Collect covered refs from known messages; if messages aren't
		// supplied, enumerate by index.
		var covered []string
		tok := 0
		hasProtected := false
		if len(msgs) > 0 {
			for i := si; i <= ei && i < len(msgs); i++ {
				ref := msgs[i].Ref
				if protected[ref] && ref != msgs[0].Ref {
					hasProtected = true
				}
				covered = append(covered, ref)
				tok += msgs[i].Tokens
			}
		} else {
			for i := si; i <= ei; i++ {
				covered = append(covered, IndexToRef(i))
			}
			tok = (ei - si + 1) * 100
		}
		if len(covered) == 0 {
			res.Errors = append(res.Errors, fmt.Sprintf("%s..%s: no messages in range", rg.StartRef, rg.EndRef))
			continue
		}
		// Supersede active blocks whose ref space overlaps.
		for i := range s.Blocks {
			b := &s.Blocks[i]
			if b.Active && refSpansOverlap(b.StartRef, b.EndRef, covered[0], covered[len(covered)-1]) {
				b.Active = false
			}
		}
		blk := Block{
			BlockID:          fmt.Sprintf("b%d", s.NextBlock),
			Topic:            rg.Topic,
			Summary:          summary,
			StartRef:         covered[0],
			EndRef:           covered[len(covered)-1],
			CompressedTokens: tok,
			SummaryTokens:    EstimateTokens(summary),
			CreatedAt:        time.Now().Unix(),
			Active:           true,
			Covered:          covered,
		}
		s.NextBlock++
		s.Blocks = append(s.Blocks, blk)
		res.BlocksCreated = append(res.BlocksCreated, blk)
		res.TokensCompressed += tok
		if hasProtected {
			res.Errors = append(res.Errors, fmt.Sprintf("note: %s..%s overlaps protected recent messages; those refs remain pinned when rendered", rg.StartRef, rg.EndRef))
		}
	}
	s.CompressionCount += len(res.BlocksCreated)
	s.recomputeTotals()
	s.touch()
	return res
}

func refSpansOverlap(aStart, aEnd, bStart, bEnd string) bool {
	as, _ := RefToIndex(aStart)
	ae, _ := RefToIndex(aEnd)
	bs, _ := RefToIndex(bStart)
	be, _ := RefToIndex(bEnd)
	return as <= be && bs <= ae
}

// AdvanceSurvival increments survived counts of active blocks and returns
// blocks that reached the promotion threshold (old generation).
func (s *State) AdvanceSurvival() []Block {
	cfg := s.config()
	var promoted []Block
	for i := range s.Blocks {
		b := &s.Blocks[i]
		if !b.Active {
			continue
		}
		b.Survived++
		if b.Survived >= cfg.PromotionThreshold {
			promoted = append(promoted, *b)
		}
	}
	s.touch()
	return promoted
}

// DeactivateBlock decompresses a block: it becomes inactive so its covered
// messages are re-emitted by Render.
func (s *State) DeactivateBlock(id string) (Block, error) {
	for i := range s.Blocks {
		if s.Blocks[i].BlockID == id {
			if !s.Blocks[i].Active {
				return s.Blocks[i], fmt.Errorf("block %s is already decompressed/inactive", id)
			}
			s.Blocks[i].Active = false
			s.recomputeTotals()
			s.touch()
			return s.Blocks[i], nil
		}
	}
	return Block{}, fmt.Errorf("block %q not found", id)
}

// Render replaces covered messages of active blocks with a summary message,
// keeping protected refs and messages not covered by any active block. The
// first user message stays first. Output messages get Ref "" for summaries
// (they are synthetic) and role "assistant".
func (s *State) Render(msgs []Message) []Message {
	protected := s.ProtectedRefs(msgs)
	folded := map[string]*Block{}
	for i := range s.Blocks {
		b := &s.Blocks[i]
		if !b.Active {
			continue
		}
		for _, ref := range b.Covered {
			if !protected[ref] {
				folded[ref] = b
			}
		}
	}
	var out []Message
	emitted := map[string]bool{}
	for _, m := range msgs {
		b, ok := folded[m.Ref]
		if !ok {
			out = append(out, m)
			continue
		}
		if emitted[b.BlockID] {
			continue
		}
		emitted[b.BlockID] = true
		var sb strings.Builder
		sb.WriteString("[Compressed conversation section] ")
		if b.Topic != "" {
			sb.WriteString("(" + b.Topic + ", " + b.StartRef + ".." + b.EndRef + ", block " + b.BlockID + ")\n")
		} else {
			sb.WriteString("(" + b.StartRef + ".." + b.EndRef + ", block " + b.BlockID + ")\n")
		}
		sb.WriteString(b.Summary)
		sb.WriteString("\n[Use ts_decompress({\"blockId\":\"" + b.BlockID + "\"}) to restore the original messages.]")
		out = append(out, Message{Role: "assistant", Content: sb.String(), Tokens: EstimateTokens(sb.String())})
	}
	return out
}

// Search blocks by token overlap (simple lexical ranking).
func (s *State) Search(query string) []Block {
	toks := tokenize(query)
	if len(toks) == 0 {
		return nil
	}
	type scored struct {
		b Block
		n int
	}
	var list []scored
	for _, b := range s.Blocks {
		hay := strings.ToLower(b.Topic + " " + b.Summary)
		n := 0
		for _, t := range toks {
			if strings.Contains(hay, t) {
				n++
			}
		}
		if n > 0 {
			list = append(list, scored{b, n})
		}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].n > list[j].n })
	out := make([]Block, 0, len(list))
	for _, x := range list {
		out = append(out, x.b)
	}
	return out
}

// Status summarizes folding state.
type Status struct {
	ActiveBlocks    int `json:"activeBlocks"`
	TotalBlocks     int `json:"totalBlocks"`
	TotalCompressed int `json:"totalCompressedTokens"`
	Compressions    int `json:"compressions"`
	NextRef         int `json:"nextRef"`
}

func (s *State) Status() Status {
	st := Status{TotalBlocks: len(s.Blocks), TotalCompressed: s.TotalCompressed, Compressions: s.CompressionCount, NextRef: s.NextRef}
	for _, b := range s.Blocks {
		if b.Active {
			st.ActiveBlocks++
		}
	}
	return st
}

// Save persists state for a session.
func (s *State) Save(st *store.Store, session string) error {
	if st == nil {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return st.SaveACP(session, string(b))
}

// Load reads state for a session (empty state if none).
func Load(st *store.Store, session string) (*State, error) {
	s := &State{}
	if st != nil {
		raw, err := st.LoadACP(session)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), s); err != nil {
				return nil, err
			}
		}
	}
	if s.NextRef < 1 {
		s.NextRef = 1
	}
	if s.Config.PreserveRecentMessages == 0 {
		s.Config = DefaultConfig()
	}
	return s, nil
}

func (s *State) config() Config {
	c := s.Config
	d := DefaultConfig()
	if c.PreserveRecentMessages <= 0 {
		c.PreserveRecentMessages = d.PreserveRecentMessages
	}
	if c.PreserveRecentTokens <= 0 {
		c.PreserveRecentTokens = d.PreserveRecentTokens
	}
	if c.MinCompressRange <= 0 {
		c.MinCompressRange = d.MinCompressRange
	}
	if c.PromotionThreshold <= 0 {
		c.PromotionThreshold = d.PromotionThreshold
	}
	if c.MaxSummaryChars <= 0 {
		c.MaxSummaryChars = d.MaxSummaryChars
	}
	return c
}

func (s *State) recomputeTotals() {
	t := 0
	for _, b := range s.Blocks {
		if b.Active {
			t += b.CompressedTokens
		}
	}
	s.TotalCompressed = t
}

func (s *State) touch() { s.UpdatedAt = time.Now().Unix() }

func tokenize(q string) []string {
	fields := regexp.MustCompile(`[\p{L}\p{N}_]+`).FindAllString(strings.ToLower(q), -1)
	var out []string
	seen := map[string]bool{}
	for _, f := range fields {
		if len(f) >= 2 && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// ErrNoMessages is returned by helpers when input is empty.
var ErrNoMessages = errors.New("no messages")
