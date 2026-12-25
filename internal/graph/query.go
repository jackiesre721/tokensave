package graph

import (
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"tokensave/internal/store"
)

// NodeResult is a node plus optional source code.
type NodeResult struct {
	Node
	Code    string `json:"code,omitempty"`
	Callers int    `json:"callers,omitempty"`
	Callees int    `json:"callees,omitempty"`
}

// Call is one caller/callee relation.
type Call struct {
	Node     Node   `json:"node"`
	ViaName  string `json:"viaName,omitempty"`
	EdgeKind string `json:"edgeKind"`
	Line     int    `json:"line"`
}

// ImpactItem is one node reached while walking reverse call edges.
type ImpactItem struct {
	Node  Node   `json:"node"`
	Depth int    `json:"depth"`
	Via   string `json:"via,omitempty"`
}

// FileInfo is a row of the indexed files table.
type FileInfo struct {
	Path     string `json:"path"`
	Language string `json:"language"`
	Size     int64  `json:"size"`
	Nodes    int    `json:"nodes"`
	Edges    int    `json:"edges"`
}

var symWordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// SymbolTokens extracts identifier tokens from a query.
func SymbolTokens(q string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range symWordRe.FindAllString(q, -1) {
		m = strings.ToLower(m)
		if len(m) < 2 || seen[m] {
			continue
		}
		seen[m] = true
		out = append(out, m)
	}
	// include split camel parts of original
	for _, m := range symWordRe.FindAllString(q, -1) {
		parts := strings.Fields(splitCamel(m))
		for _, p := range parts {
			p = strings.ToLower(p)
			if len(p) >= 2 && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}

func scanNodes(rows *sql.Rows) ([]Node, error) {
	var out []Node
	for rows.Next() {
		var n Node
		var exp int
		if err := rows.Scan(&n.ID, &n.Kind, &n.Name, &n.QualifiedName, &n.FilePath, &n.Language, &n.StartLine, &n.EndLine, &n.Signature, &n.Docstring, &exp); err != nil {
			return nil, err
		}
		n.IsExported = exp != 0
		out = append(out, n)
	}
	return out, rows.Err()
}

const nodeCols = `id, kind, name, qualified_name, file_path, language, start_line, end_line, COALESCE(signature,''), COALESCE(docstring,''), COALESCE(is_exported,0)`

const nodeColsG = `g.id, g.kind, g.name, g.qualified_name, g.file_path, g.language, g.start_line, g.end_line, COALESCE(g.signature,''), COALESCE(g.docstring,''), COALESCE(g.is_exported,0)`

// SearchSymbols finds symbols by name / qualified name / FTS.
func SearchSymbols(st *store.Store, project, query, kind string, limit int) ([]Node, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	scores := map[string]float64{}
	nodes := map[string]Node{}
	consider := func(n Node, score float64) {
		if s, ok := scores[n.ID]; !ok || score > s {
			scores[n.ID] = score
		}
		nodes[n.ID] = n
	}
	kindClause := ""
	args := []any{project}
	if kind != "" {
		kindClause = ` AND kind=?`
		args = append(args, kind)
	}

	// 1) direct name lookups
	nameArgs := append(append([]any{}, args...), q, q, "%"+q+"%", "%"+q+"%")
	rows, err := st.DB.Query(`SELECT `+nodeCols+` FROM gnodes WHERE project=?`+kindClause+` AND (lower(name)=lower(?) OR lower(qualified_name)=lower(?) OR lower(name) LIKE lower(?) OR lower(qualified_name) LIKE lower(?)) LIMIT 80`,
		nameArgs...)
	if err == nil {
		ns, _ := scanNodes(rows)
		rows.Close()
		lq := strings.ToLower(q)
		for _, n := range ns {
			ln, lqn := strings.ToLower(n.Name), strings.ToLower(n.QualifiedName)
			sc := 0.0
			switch {
			case ln == lq:
				sc = 100
			case lqn == lq || strings.HasSuffix(lqn, "."+lq):
				sc = 90
			case strings.HasPrefix(ln, lq):
				sc = 70
			case strings.Contains(ln, lq):
				sc = 50
			default:
				sc = 30
			}
			if kind != "" && n.Kind != kind {
				continue
			}
			// Prefer an exact case-sensitive name match over e.g. a lowercase
			// method with the same lowercased name so ranking is deterministic.
			if n.Name == q {
				sc += 5
			}
			consider(n, sc)
		}
	}

	// 2) FTS on tokens (camelCase split)
	tokens := SymbolTokens(q)
	if len(tokens) > 0 {
		ftsQ := BuildFTSQuery(tokens)
		ftsKind := ""
		if kind != "" {
			ftsKind = ` AND g.kind=?`
		}
		ftsArgs := []any{project, ftsQ}
		if kind != "" {
			ftsArgs = append(ftsArgs, kind)
		}
		rows, err := st.DB.Query(`SELECT `+nodeColsG+`
			FROM gnodes_fts JOIN gnodes g ON g.id=gnodes_fts.id AND g.project=gnodes_fts.project
			WHERE gnodes_fts.project=? AND gnodes_fts MATCH ?`+ftsKind+` LIMIT 60`, ftsArgs...)
		if err == nil {
			ns, _ := scanNodes(rows)
			rows.Close()
			for i, n := range ns {
				base := 20.0
				if i < 3 {
					base = 25.0
				}
				consider(n, base)
			}
		}
	}
	list := make([]Node, 0, len(nodes))
	for _, n := range nodes {
		list = append(list, n)
	}
	sort.SliceStable(list, func(i, j int) bool {
		si, sj := scores[list[i].ID], scores[list[j].ID]
		if si != sj {
			return si > sj
		}
		// prefer non-file nodes and shorter names
		if (list[i].Kind == KindFile) != (list[j].Kind == KindFile) {
			return list[j].Kind == KindFile
		}
		if len(list[i].Name) != len(list[j].Name) {
			return len(list[i].Name) < len(list[j].Name)
		}
		// Deterministic tie-breakers: map iteration order above is random.
		if list[i].FilePath != list[j].FilePath {
			return list[i].FilePath < list[j].FilePath
		}
		if list[i].StartLine != list[j].StartLine {
			return list[i].StartLine < list[j].StartLine
		}
		if list[i].QualifiedName != list[j].QualifiedName {
			return list[i].QualifiedName < list[j].QualifiedName
		}
		return list[i].ID < list[j].ID
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func kindArgs(kind string) []any {
	if kind == "" {
		return nil
	}
	return []any{kind}
}

func BuildFTSQuery(tokens []string) string {
	parts := make([]string, 0, len(tokens))
	for _, t := range tokens {
		parts = append(parts, `"`+strings.ReplaceAll(t, `"`, `""`)+`"`)
	}
	return strings.Join(parts, " OR ")
}

// resolveSymbolIds returns ids of nodes matching a symbol reference (id,
// qualified name, or bare name).
func resolveSymbolIds(st *store.Store, project, symbol string) ([]string, error) {
	rows, err := st.DB.Query(`SELECT id FROM gnodes WHERE project=? AND (id=? OR qualified_name=? OR name=?)`, project, symbol, symbol, symbol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func getNodeByID(st *store.Store, project, id string) (Node, bool) {
	var n Node
	var exp int
	err := st.DB.QueryRow(`SELECT `+nodeCols+` FROM gnodes WHERE project=? AND id=?`, project, id).
		Scan(&n.ID, &n.Kind, &n.Name, &n.QualifiedName, &n.FilePath, &n.Language, &n.StartLine, &n.EndLine, &n.Signature, &n.Docstring, &exp)
	if err != nil {
		return n, false
	}
	n.IsExported = exp != 0
	return n, true
}

// Callers returns nodes that call/reference the given symbol.
func Callers(st *store.Store, project, symbol string, limit int) ([]Call, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	ids, err := resolveSymbolIds(st, project, symbol)
	if err != nil {
		return nil, err
	}
	bare := symbol
	if i := strings.LastIndexByte(bare, '.'); i >= 0 {
		bare = bare[i+1:]
	}
	queryIds := append([]string{symbol, bare}, ids...)
	ph := make([]string, len(queryIds))
	for i := range queryIds {
		ph[i] = "?"
	}
	// build args explicitly: project + ids (for target IN) + ids (for target_name IN) + limit
	callArgs := []any{project}
	callArgs = append(callArgs, queryIdsAsAny(queryIds)...)
	callArgs = append(callArgs, queryIdsAsAny(queryIds)...)
	callArgs = append(callArgs, limit)
	rows, err := st.DB.Query(`SELECT DISTINCT source, kind, line, COALESCE(target_name,'') FROM gedges
		WHERE project=? AND kind IN ('calls','extends','implements','instantiates','references')
		AND (target IN (`+strings.Join(ph, ",")+`) OR target_name IN (`+strings.Join(ph, ",")+`)) LIMIT ?`,
		callArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Call
	seen := map[string]bool{}
	for rows.Next() {
		var src, kind, tname string
		var line int
		if err := rows.Scan(&src, &kind, &line, &tname); err != nil {
			continue
		}
		if seen[src] {
			continue
		}
		n, ok := getNodeByID(st, project, src)
		if !ok || n.Kind == KindFile {
			// include file-level? skip files
			continue
		}
		seen[src] = true
		out = append(out, Call{Node: n, ViaName: tname, EdgeKind: kind, Line: line})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func queryIdsAsAny(ids []string) []any {
	out := make([]any, len(ids))
	for i, s := range ids {
		out[i] = s
	}
	return out
}

// Callees returns symbols called by the given symbol.
func Callees(st *store.Store, project, symbol string, limit int) ([]Call, error) {
	if limit <= 0 {
		limit = 25
	}
	if limit > 100 {
		limit = 100
	}
	ids, err := resolveSymbolIds(st, project, symbol)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	ph := make([]string, len(ids))
	args := []any{project}
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	rows, err := st.DB.Query(`SELECT COALESCE(target_name,''), MIN(line) FROM gedges WHERE project=? AND kind='calls' AND source IN (`+strings.Join(ph, ",")+`) GROUP BY target_name ORDER BY MIN(line) LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		return nil, err
	}
	type pair struct {
		name string
		line int
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.name, &p.line); err == nil && p.name != "" {
			pairs = append(pairs, p)
		}
	}
	rows.Close()
	var out []Call
	for _, p := range pairs {
		// resolve target node: prefer non-file node in same project; prefer exported or same file
		tn, ok := findNodeByName(st, project, p.name)
		if !ok {
			out = append(out, Call{Node: Node{Name: p.name, Kind: "unresolved"}, ViaName: p.name, EdgeKind: EdgeCalls, Line: p.line})
			continue
		}
		out = append(out, Call{Node: tn, ViaName: p.name, EdgeKind: EdgeCalls, Line: p.line})
	}
	return out, nil
}

func findNodeByName(st *store.Store, project, name string) (Node, bool) {
	var n Node
	var exp int
	err := st.DB.QueryRow(`SELECT `+nodeCols+` FROM gnodes WHERE project=? AND name=? AND kind != 'file' ORDER BY CASE kind WHEN 'function' THEN 0 WHEN 'method' THEN 1 ELSE 2 END, is_exported DESC, length(file_path) LIMIT 1`, project, name).
		Scan(&n.ID, &n.Kind, &n.Name, &n.QualifiedName, &n.FilePath, &n.Language, &n.StartLine, &n.EndLine, &n.Signature, &n.Docstring, &exp)
	if err != nil {
		return n, false
	}
	n.IsExported = exp != 0
	return n, true
}

// Impact walks reverse call edges from symbol up to depth levels.
func Impact(st *store.Store, project, symbol string, depth int) ([]ImpactItem, error) {
	if depth <= 0 {
		depth = 2
	}
	if depth > 4 {
		depth = 4
	}
	ids, err := resolveSymbolIds(st, project, symbol)
	if err != nil {
		return nil, err
	}
	var out []ImpactItem
	seen := map[string]bool{}
	type frontierItem struct {
		id   string
		name string
	}
	var frontier []frontierItem
	for _, id := range ids {
		if n, ok := getNodeByID(st, project, id); ok {
			if !seen[n.ID] {
				seen[n.ID] = true
				frontier = append(frontier, frontierItem{n.ID, n.Name})
			}
		}
	}
	rootNames := map[string]bool{}
	for _, f := range frontier {
		rootNames[f.name] = true
	}
	for d := 1; d <= depth && len(frontier) > 0 && len(out) < 60; d++ {
		var next []frontierItem
		for _, f := range frontier {
			names := []string{f.name, f.id}
			rows, err := st.DB.Query(`SELECT DISTINCT source, COALESCE(target_name,'') FROM gedges WHERE project=? AND kind IN ('calls','extends','implements','instantiates','references') AND (target=? OR target_name=?)`,
				project, f.id, f.name)
			if err != nil {
				continue
			}
			type srcRow struct{ src, tname string }
			var srcs []srcRow
			for rows.Next() {
				var r srcRow
				if rows.Scan(&r.src, &r.tname) == nil {
					srcs = append(srcs, r)
				}
			}
			rows.Close()
			_ = names
			for _, r := range srcs {
				if seen[r.src] {
					continue
				}
				n, ok := getNodeByID(st, project, r.src)
				if !ok || n.Kind == KindFile {
					continue
				}
				seen[n.ID] = true
				out = append(out, ImpactItem{Node: n, Depth: d, Via: f.name})
				next = append(next, frontierItem{n.ID, n.Name})
				if len(out) >= 60 {
					break
				}
			}
		}
		frontier = next
	}
	return out, nil
}

// GetNode fetches a node by id, qualified name or bare name, optionally
// including its source code read from root.
func GetNode(st *store.Store, project, root, ref string, includeCode bool) (NodeResult, error) {
	var n Node
	var exp int
	err := st.DB.QueryRow(`SELECT `+nodeCols+` FROM gnodes WHERE project=? AND (id=? OR qualified_name=? OR name=?) ORDER BY CASE kind WHEN 'file' THEN 1 ELSE 0 END, is_exported DESC LIMIT 1`,
		project, ref, ref, ref).
		Scan(&n.ID, &n.Kind, &n.Name, &n.QualifiedName, &n.FilePath, &n.Language, &n.StartLine, &n.EndLine, &n.Signature, &n.Docstring, &exp)
	if err != nil {
		return NodeResult{}, err
	}
	n.IsExported = exp != 0
	res := NodeResult{Node: n}
	if includeCode {
		res.Code = readLines(filepath.Join(root, filepath.FromSlash(n.FilePath)), n.StartLine, n.EndLine, 12000)
	}
	res.Callers = countEdges(st, project, n, true)
	res.Callees = countEdges(st, project, n, false)
	return res, nil
}

func countEdges(st *store.Store, project string, n Node, reverse bool) int {
	var cnt int
	if reverse {
		st.DB.QueryRow(`SELECT COUNT(DISTINCT source) FROM gedges WHERE project=? AND kind IN ('calls','extends','implements','instantiates','references') AND (target=? OR target_name=?)`, project, n.ID, n.Name).Scan(&cnt)
	} else {
		st.DB.QueryRow(`SELECT COUNT(DISTINCT target_name) FROM gedges WHERE project=? AND kind='calls' AND source=?`, project, n.ID).Scan(&cnt)
	}
	return cnt
}

func readLines(path string, start, end, maxBytes int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := splitLinesKeep(string(b))
	if start < 1 {
		start = 1
	}
	if end > len(lines) {
		end = len(lines)
	}
	if end < start {
		return ""
	}
	if end-start > 200 {
		end = start + 199
	}
	var sb strings.Builder
	for i := start; i <= end; i++ {
		line := lines[i-1]
		if sb.Len()+len(line)+1 > maxBytes {
			sb.WriteString("\n// ... truncated (use ts_node with a smaller symbol or read the file)")
			break
		}
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// Files lists indexed files ordered by node count.
func Files(st *store.Store, project string, limit int) ([]FileInfo, error) {
	if limit <= 0 {
		limit = 60
	}
	rows, err := st.DB.Query(`SELECT path, language, COALESCE(size,0), COALESCE(nodes,0), COALESCE(edges,0) FROM gfiles WHERE project=? ORDER BY nodes DESC, path LIMIT ?`, project, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FileInfo
	for rows.Next() {
		var f FileInfo
		if err := rows.Scan(&f.Path, &f.Language, &f.Size, &f.Nodes, &f.Edges); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Status describes the graph index for a project.
type Status struct {
	Project   string         `json:"project"`
	Root      string         `json:"root"`
	Files     int            `json:"files"`
	Nodes     int            `json:"nodes"`
	Edges     int            `json:"edges"`
	Languages map[string]int `json:"languages"`
	LastSync  string         `json:"lastSync,omitempty"`
	Indexed   bool           `json:"indexed"`
}

// GetStatus returns graph statistics.
func GetStatus(st *store.Store, project, root string) Status {
	s := Status{Project: project, Root: root, Languages: map[string]int{}}
	st.DB.QueryRow(`SELECT COUNT(*) FROM gfiles WHERE project=?`, project).Scan(&s.Files)
	st.DB.QueryRow(`SELECT COUNT(*) FROM gnodes WHERE project=?`, project).Scan(&s.Nodes)
	st.DB.QueryRow(`SELECT COUNT(*) FROM gedges WHERE project=?`, project).Scan(&s.Edges)
	rows, err := st.DB.Query(`SELECT language, COUNT(*) FROM gfiles WHERE project=? GROUP BY language`, project)
	if err == nil {
		for rows.Next() {
			var l string
			var c int
			if rows.Scan(&l, &c) == nil {
				s.Languages[l] = c
			}
		}
		rows.Close()
	}
	st.DB.QueryRow(`SELECT value FROM gmeta WHERE project=? AND key='last_sync'`, project).Scan(&s.LastSync)
	s.Indexed = s.Files > 0
	return s
}
