// Package index implements output chunking and full-text retrieval over the
// FTS5 tables in the tokensave store (porter + trigram with RRF fusion).
package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"tokensave/internal/store"

	"tokensave/internal/filter"
)

const (
	DefaultChunkBytes = 4000
	DefaultInlineCap  = 16384
	RRFK              = 60.0
	SnippetMaxBytes   = 800
)

// Chunk is one slice of an indexed source.
type Chunk struct {
	Ord   int
	Text  string
	Bytes int
}

// ChunkText splits text into chunks of at most maxBytes, preferring paragraph
// and line boundaries.
func ChunkText(text string, maxBytes int) []Chunk {
	if maxBytes <= 0 {
		maxBytes = DefaultChunkBytes
	}
	if len(text) == 0 {
		return nil
	}
	if len(text) <= maxBytes {
		return []Chunk{{Ord: 0, Text: text, Bytes: len(text)}}
	}
	// Step 1: split into paragraphs (keep separators with the paragraph).
	var paras []string
	start := 0
	for i := 0; i+1 < len(text); i++ {
		if text[i] == '\n' && text[i+1] == '\n' {
			end := i + 2
			for end < len(text) && text[end] == '\n' {
				end++
			}
			paras = append(paras, text[start:end])
			start = end
			i = end - 1
		}
	}
	if start < len(text) {
		paras = append(paras, text[start:])
	}

	var parts []string
	for _, p := range paras {
		if len(p) <= maxBytes {
			parts = append(parts, p)
			continue
		}
		// split long paragraph by lines
		ls := strings.SplitAfter(p, "\n")
		for _, l := range ls {
			if len(l) <= maxBytes {
				parts = append(parts, l)
				continue
			}
			// hard split on rune boundary
			for len(l) > maxBytes {
				cut := maxBytes
				for cut > 0 && !utf8.RuneStart(l[cut]) {
					cut--
				}
				if cut == 0 {
					cut = maxBytes
				}
				parts = append(parts, l[:cut])
				l = l[cut:]
			}
			if l != "" {
				parts = append(parts, l)
			}
		}
	}

	var out []Chunk
	var sb strings.Builder
	flush := func() {
		if sb.Len() == 0 {
			return
		}
		out = append(out, Chunk{Ord: len(out), Text: sb.String(), Bytes: sb.Len()})
		sb.Reset()
	}
	for _, p := range parts {
		if sb.Len() > 0 && sb.Len()+len(p) > maxBytes {
			flush()
		}
		sb.WriteString(p)
		if sb.Len() >= maxBytes {
			flush()
		}
	}
	flush()
	return out
}

// IndexResult summarizes indexing of one source.
type IndexResult struct {
	SourceID int64  `json:"sourceId"`
	Label    string `json:"label"`
	Bytes    int    `json:"bytes"`
	Chunks   int    `json:"chunks"`
}

// IndexText stores content in the store and indexes it in both FTS tables.
func IndexText(st *store.Store, project, session, agent, kind, label, content string) (IndexResult, error) {
	label = filter.RedactSecrets(label)
	content = filter.RedactSecrets(content)
	chunks := ChunkText(content, DefaultChunkBytes)
	now := time.Now().Unix()
	st.Mu().Lock()
	defer st.Mu().Unlock()
	res, err := st.DB.Exec(`INSERT INTO sources(project,session,agent,kind,label,bytes,chunks,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		project, session, agent, kind, label, len(content), len(chunks), now)
	if err != nil {
		return IndexResult{}, err
	}
	id, _ := res.LastInsertId()
	for _, c := range chunks {
		if _, err := st.DB.Exec(`INSERT INTO chunks_fts(source_id,project,session,ord,title,body) VALUES(?,?,?,?,?,?)`,
			id, project, session, c.Ord, label, c.Text); err != nil {
			return IndexResult{}, err
		}
		if _, err := st.DB.Exec(`INSERT INTO chunks_tri(source_id,project,session,ord,body) VALUES(?,?,?,?,?)`,
			id, project, session, c.Ord, c.Text); err != nil {
			return IndexResult{}, err
		}
	}
	return IndexResult{SourceID: id, Label: label, Bytes: len(content), Chunks: len(chunks)}, nil
}

var ftsWordRe = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// Tokenize extracts lowercase search terms.
func Tokenize(q string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range ftsWordRe.FindAllString(q, -1) {
		t := strings.ToLower(m)
		if len([]rune(t)) < 2 || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= 24 {
			break
		}
	}
	return out
}

// BuildFTSQuery builds a safe FTS5 query: quoted terms OR-joined.
func BuildFTSQuery(tokens []string) string {
	parts := make([]string, 0, len(tokens))
	for _, t := range tokens {
		parts = append(parts, `"`+strings.ReplaceAll(t, `"`, `""`)+`"`)
	}
	return strings.Join(parts, " OR ")
}

// SearchOpts controls Search.
type SearchOpts struct {
	Queries []string
	Project string
	Session string
	Source  string
	Limit   int
	Offset  int
	Sort    string // "relevance" | "time"
}

// Hit is one retrieved chunk.
type Hit struct {
	SourceID int64   `json:"source"`
	Session  string  `json:"session,omitempty"`
	Ord      int     `json:"ord"`
	Title    string  `json:"title"`
	Kind     string  `json:"kind,omitempty"`
	Snippet  string  `json:"snippet"`
	Score    float64 `json:"score"`
	Bytes    int     `json:"bytes"`
}

// SearchResult is the reply of Search.
type SearchResult struct {
	Hits    []Hit    `json:"hits"`
	Total   int      `json:"total"`
	More    bool     `json:"more"`
	Sources []string `json:"sources,omitempty"`
	TookMs  int64    `json:"tookMs"`
}

type chunkRow struct {
	sourceID int64
	session  string
	ord      int
	title    string
	kind     string
	body     string
	score    float64
	order    int
}

// Search runs hybrid BM25 (porter) + trigram retrieval fused with RRF.
func Search(st *store.Store, o SearchOpts) (SearchResult, error) {
	t0 := time.Now()
	if o.Limit <= 0 {
		o.Limit = 5
	}
	if o.Limit > 20 {
		o.Limit = 20
	}
	if o.Offset < 0 {
		o.Offset = 0
	}
	res := SearchResult{}
	// Source filter arrives as "sN" / "N"; compare as an integer id because
	// FTS5 UNINDEXED columns have no affinity and would never match a string.
	var sourceID int64
	if o.Source != "" {
		raw := strings.TrimPrefix(strings.TrimSpace(o.Source), "s")
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			res.TookMs = time.Since(t0).Milliseconds()
			return res, nil
		}
		sourceID = n
	}
	tokens := Tokenize(strings.Join(o.Queries, " "))
	if len(tokens) == 0 {
		res.TookMs = time.Since(t0).Milliseconds()
		return res, nil
	}
	fused := map[string]*chunkRow{}
	fuse := func(rows []chunkRow) {
		for rank, r := range rows {
			k := fmt.Sprintf("%d:%d", r.sourceID, r.ord)
			cur := fused[k]
			if cur == nil {
				rr := r
				cur = &rr
				cur.score = 0
				fused[k] = cur
			}
			cur.score += 1.0 / (RRFK + float64(rank+1))
		}
	}
	porter, err := queryPorter(st, o, tokens, 60, sourceID)
	if err != nil {
		return res, err
	}
	fuse(porter)
	tri, err := queryTrigram(st, o, tokens, 60, sourceID)
	if err == nil {
		fuse(tri)
	}
	if len(fused) == 0 {
		// last resort substring scan for short / CJK queries
		like, err := queryLike(st, o, tokens, 60, sourceID)
		if err == nil {
			fuse(like)
		}
	}
	rows := make([]*chunkRow, 0, len(fused))
	for _, r := range fused {
		rows = append(rows, r)
	}
	if o.Sort == "time" && o.Session != "" {
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].order > rows[j].order })
	} else {
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].score != rows[j].score {
				return rows[i].score > rows[j].score
			}
			return rows[i].sourceID > rows[j].sourceID
		})
	}
	res.Total = len(rows)
	if o.Offset >= len(rows) {
		res.TookMs = time.Since(t0).Milliseconds()
		return res, nil
	}
	end := o.Offset + o.Limit
	if end > len(rows) {
		end = len(rows)
	}
	for _, r := range rows[o.Offset:end] {
		res.Hits = append(res.Hits, Hit{
			SourceID: r.sourceID,
			Session:  r.session,
			Ord:      r.ord,
			Title:    r.title,
			Kind:     r.kind,
			Snippet:  snippet(r.body, tokens, SnippetMaxBytes),
			Score:    math.Round(r.score*10000) / 10000,
			Bytes:    len(r.body),
		})
	}
	res.More = end < len(rows)
	res.TookMs = time.Since(t0).Milliseconds()
	return res, nil
}

func queryPorter(st *store.Store, o SearchOpts, tokens []string, limit int, sourceID int64) ([]chunkRow, error) {
	q := BuildFTSQuery(tokens)
	sqlStr := `SELECT f.source_id, f.session, f.ord, f.title, COALESCE(s.kind,''), f.body, bm25(chunks_fts, 4.0, 1.0)
		FROM chunks_fts f LEFT JOIN sources s ON s.id = f.source_id
		WHERE chunks_fts MATCH ?`
	args := []any{q}
	if o.Project != "" {
		sqlStr += ` AND f.project=?`
		args = append(args, o.Project)
	}
	if o.Session != "" {
		sqlStr += ` AND f.session=?`
		args = append(args, o.Session)
	}
	if sourceID > 0 {
		sqlStr += ` AND f.source_id=?`
		args = append(args, sourceID)
	}
	sqlStr += ` ORDER BY bm25(chunks_fts, 4.0, 1.0) LIMIT ?`
	args = append(args, limit)
	return queryChunkRows(st, sqlStr, args...)
}

func queryTrigram(st *store.Store, o SearchOpts, tokens []string, limit int, sourceID int64) ([]chunkRow, error) {
	// only terms with >=3 runes work for trigram
	var terms []string
	for _, t := range tokens {
		if utf8.RuneCountInString(t) >= 3 {
			terms = append(terms, t)
		}
	}
	if len(terms) == 0 {
		return nil, nil
	}
	q := BuildFTSQuery(terms)
	sqlStr := `SELECT f.source_id, f.session, f.ord, COALESCE(s.label,''), COALESCE(s.kind,''), f.body, bm25(chunks_tri)
		FROM chunks_tri f LEFT JOIN sources s ON s.id = f.source_id
		WHERE chunks_tri MATCH ?`
	args := []any{q}
	if o.Project != "" {
		sqlStr += ` AND f.project=?`
		args = append(args, o.Project)
	}
	if o.Session != "" {
		sqlStr += ` AND f.session=?`
		args = append(args, o.Session)
	}
	if sourceID > 0 {
		sqlStr += ` AND f.source_id=?`
		args = append(args, sourceID)
	}
	sqlStr += ` ORDER BY bm25(chunks_tri) LIMIT ?`
	args = append(args, limit)
	return queryChunkRows(st, sqlStr, args...)
}

func queryLike(st *store.Store, o SearchOpts, tokens []string, limit int, sourceID int64) ([]chunkRow, error) {
	conds := make([]string, 0, len(tokens))
	args := []any{}
	for _, t := range tokens {
		esc := strings.NewReplacer(`%`, `\%`, `_`, `\_`).Replace(t)
		conds = append(conds, `f.body LIKE ? ESCAPE '\'`)
		args = append(args, "%"+esc+"%")
	}
	sqlStr := `SELECT f.source_id, f.session, f.ord, f.title, COALESCE(s.kind,''), f.body, 0
		FROM chunks_fts f LEFT JOIN sources s ON s.id = f.source_id
		WHERE (` + strings.Join(conds, " OR ") + `)`
	if o.Project != "" {
		sqlStr += ` AND f.project=?`
		args = append(args, o.Project)
	}
	if o.Session != "" {
		sqlStr += ` AND f.session=?`
		args = append(args, o.Session)
	}
	if sourceID > 0 {
		sqlStr += ` AND f.source_id=?`
		args = append(args, sourceID)
	}
	sqlStr += ` LIMIT ?`
	args = append(args, limit)
	return queryChunkRows(st, sqlStr, args...)
}

func queryChunkRows(st *store.Store, q string, args ...any) ([]chunkRow, error) {
	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chunkRow
	for rows.Next() {
		var r chunkRow
		var src any
		if err := rows.Scan(&src, &r.session, &r.ord, &r.title, &r.kind, &r.body, &r.score); err != nil {
			return nil, err
		}
		r.sourceID = toInt64(src)
		out = append(out, r)
	}
	return out, rows.Err()
}

func toInt64(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case string:
		var n int64
		fmt.Sscanf(t, "%d", &n)
		return n
	case []byte:
		var n int64
		fmt.Sscanf(string(t), "%d", &n)
		return n
	}
	return 0
}

// snippet centers around the first matching token, byte-capped.
func snippet(body string, tokens []string, maxBytes int) string {
	lower := strings.ToLower(body)
	pos := -1
	for _, t := range tokens {
		if i := strings.Index(lower, t); i >= 0 && (pos < 0 || i < pos) {
			pos = i
		}
	}
	if pos < 0 || len(body) <= maxBytes {
		return clip(body, maxBytes)
	}
	half := maxBytes / 2
	s := pos - half
	if s < 0 {
		s = 0
	}
	for s > 0 && !utf8.RuneStart(body[s]) {
		s--
	}
	e := s + maxBytes
	if e >= len(body) {
		e = len(body)
	} else {
		for e > s && !utf8.RuneStart(body[e]) {
			e--
		}
	}
	out := body[s:e]
	if s > 0 {
		out = "…" + out
	}
	if e < len(body) {
		out = out + "…"
	}
	return out
}

func clip(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// PickByIntent selects the most intent-relevant chunks within budgetBytes,
// ordered by their original Ord so the result reads coherently. The first
// chunk is always included.
func PickByIntent(chunks []Chunk, intent string, budgetBytes int) []Chunk {
	if len(chunks) == 0 {
		return nil
	}
	if budgetBytes <= 0 {
		budgetBytes = 8000
	}
	if len(chunks) == 1 || intent == "" {
		var out []Chunk
		used := 0
		for _, c := range chunks {
			if used > 0 && used+c.Bytes > budgetBytes {
				break
			}
			out = append(out, c)
			used += c.Bytes
		}
		return out
	}
	tokens := Tokenize(intent)
	type scored struct {
		idx   int
		score float64
	}
	sc := make([]scored, 0, len(chunks))
	for i, c := range chunks {
		lower := strings.ToLower(c.Text)
		s := 0.0
		for _, t := range tokens {
			n := strings.Count(lower, t)
			if n > 0 {
				s += 1 + math.Log2(float64(n)+1)
			}
		}
		if i == 0 {
			s += 0.01 // tie-break to include head
		}
		sc = append(sc, scored{i, s})
	}
	sort.SliceStable(sc, func(a, b int) bool { return sc[a].score > sc[b].score })
	chosen := map[int]bool{}
	used := 0
	for k, s := range sc {
		if k > 0 && s.score <= 0 {
			break
		}
		if used+chunks[s.idx].Bytes > budgetBytes && used > 0 {
			if k > 0 {
				continue
			}
		}
		chosen[s.idx] = true
		used += chunks[s.idx].Bytes
	}
	if len(chosen) == 0 {
		chosen[0] = true
	}
	var out []Chunk
	for i, c := range chunks {
		if chosen[i] {
			out = append(out, c)
		}
	}
	return out
}

// MarshalHits is a small helper for JSON replies.
func MarshalHits(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// CountChunks returns (sources, chunks) totals.
func CountChunks(st *store.Store) (int, int) {
	var s, c int
	st.DB.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&s)
	st.DB.QueryRow(`SELECT COUNT(*) FROM chunks_fts`).Scan(&c)
	return s, c
}

// LookupSource returns source metadata or sql.ErrNoRows.
func LookupSource(st *store.Store, id int64) (label, kind string, n int, err error) {
	e := st.DB.QueryRow(`SELECT label, kind, chunks FROM sources WHERE id=?`, id).Scan(&label, &kind, &n)
	if e == sql.ErrNoRows {
		return "", "", 0, e
	}
	return
}

// SourceChunks loads all chunks of a source ordered by ord.
func SourceChunks(st *store.Store, id int64) ([]Chunk, error) {
	rows, err := st.DB.Query(`SELECT ord, body FROM chunks_fts WHERE source_id=? ORDER BY ord`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chunk
	for rows.Next() {
		var c Chunk
		if err := rows.Scan(&c.Ord, &c.Text); err != nil {
			return nil, err
		}
		c.Bytes = len(c.Text)
		out = append(out, c)
	}
	return out, rows.Err()
}
