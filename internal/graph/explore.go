package graph

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"tokensave/internal/store"
)

// LineRange is an inclusive 1-based line range shown for a file.
type LineRange struct {
	Start int    `json:"start"`
	End   int    `json:"end"`
	Label string `json:"label,omitempty"`
}

// ExploreFile describes what explore returned for one file.
type ExploreFile struct {
	Path      string      `json:"path"`
	Language  string      `json:"language"`
	Score     float64     `json:"score"`
	Lines     int         `json:"lines"`
	Ranges    []LineRange `json:"ranges"`
	Truncated bool        `json:"truncated,omitempty"`
}

// ExploreResult is the full explore reply.
type ExploreResult struct {
	Query          string        `json:"query"`
	Project        string        `json:"project"`
	TotalFiles     int           `json:"totalFiles"`
	CandidateFiles int           `json:"candidateFiles"`
	Files          []ExploreFile `json:"files"`
	Relations      []string      `json:"relations,omitempty"`
	OtherFiles     []string      `json:"otherFiles,omitempty"`
	Output         string        `json:"output"`
	Chars          int           `json:"chars"`
	BudgetChars    int           `json:"budgetChars"`
	Truncated      bool          `json:"truncated"`
	Notes          []string      `json:"notes,omitempty"`
}

type fileScore struct {
	path  string
	lang  string
	score float64
	seeds []Node
}

const maxNodePreviewLines = 80

// Explore finds the files and symbols relevant to a natural-language or
// symbol query and renders budgeted source code around them.
func Explore(st *store.Store, project, root, query string, maxFiles int) (ExploreResult, error) {
	if maxFiles <= 0 {
		maxFiles = 8
	}
	if maxFiles > 20 {
		maxFiles = 20
	}
	res := ExploreResult{Query: query, Project: project}
	q := strings.TrimSpace(query)
	if q == "" {
		res.Notes = append(res.Notes, "empty query")
		return res, nil
	}
	// Auto-index if this project has never been synced.
	if s, indexed, err := EnsureIndexed(st, project, root); err == nil && indexed {
		res.Notes = append(res.Notes, fmt.Sprintf("indexed project on demand: %d files, %d nodes", s.Files, s.TotalNodes))
	}
	totalFiles := 0
	st.DB.QueryRow(`SELECT COUNT(*) FROM gfiles WHERE project=?`, project).Scan(&totalFiles)
	res.TotalFiles = totalFiles
	if totalFiles == 0 {
		return res, nil
	}

	// Budgets (codegraph-like): small projects 18K total / 3.8K per file,
	// large projects 35K total / 7K per file.
	large := totalFiles > 150
	budget, perFile := 18000, 3800
	if large {
		budget, perFile = 35000, 7000
	}
	res.BudgetChars = budget

	tokens := SymbolTokens(q)
	rawTerms := strings.Fields(strings.ToLower(q))
	for i := range rawTerms {
		rawTerms[i] = strings.Trim(rawTerms[i], ".,;:!?\"'`()[]{}")
	}

	files := map[string]*fileScore{}
	ensure := func(path, lang string) *fileScore {
		f := files[path]
		if f == nil {
			f = &fileScore{path: path, lang: lang}
			files[path] = f
		}
		return f
	}

	// 1) symbol seeds via SearchSymbols (name + FTS)
	seedNodes, _ := SearchSymbols(st, project, q, "", 40)
	qLower := strings.ToLower(q)
	for _, n := range seedNodes {
		if n.Kind == KindFile {
			continue
		}
		ln := strings.ToLower(n.Name)
		sc := 3.0
		switch {
		case ln == qLower:
			sc = 14
		case strings.HasPrefix(ln, qLower):
			sc = 10
		case strings.Contains(ln, qLower):
			sc = 6
		default:
			for _, t := range tokens {
				if ln == t {
					sc = 9
				} else if strings.HasPrefix(ln, t) {
					sc = 6
				} else if strings.Contains(ln, t) {
					sc = 4
				}
			}
		}
		f := ensure(n.FilePath, n.Language)
		f.score += sc
		f.seeds = appendSeed(f.seeds, n)
	}

	// 2) path seeds
	rows, err := st.DB.Query(`SELECT path, language FROM gfiles WHERE project=?`, project)
	if err == nil {
		for rows.Next() {
			var p, lang string
			if rows.Scan(&p, &lang) != nil {
				continue
			}
			lp := strings.ToLower(p)
			base := strings.TrimSuffix(filepath.Base(lp), filepath.Ext(lp))
			bonus := 0.0
			if len(qLower) >= 2 && strings.Contains(lp, qLower) {
				bonus += 8
			}
			for _, t := range rawTerms {
				if len([]rune(t)) < 2 {
					continue
				}
				if strings.Contains(lp, t) {
					bonus += 4
				}
				if base == t {
					bonus += 8
				}
			}
			if bonus > 0 {
				f := ensure(p, lang)
				f.score += bonus
			}
		}
		rows.Close()
	}

	// 3) one-hop neighbor files of the strongest seeds (callers/callees)
	sort.SliceStable(seedNodes, func(i, j int) bool { return len(seedNodes[i].Name) < len(seedNodes[j].Name) })
	topSeeds := seedNodes
	if len(topSeeds) > 10 {
		topSeeds = topSeeds[:10]
	}
	for _, n := range topSeeds {
		rows, err := st.DB.Query(`SELECT source, target_name FROM gedges WHERE project=? AND (source=? OR target_name=?) AND kind IN ('calls','extends','implements') LIMIT 30`, project, n.ID, n.Name)
		if err != nil {
			continue
		}
		var ids []string
		for rows.Next() {
			var src, tn string
			if rows.Scan(&src, &tn) == nil {
				ids = append(ids, src)
				// target id by name
				if tn != n.Name {
					if t, ok := findNodeByName(st, project, tn); ok {
						ids = append(ids, t.ID)
					}
				}
			}
		}
		rows.Close()
		for _, id := range ids {
			if id == n.ID || id == "" {
				continue
			}
			// skip call-edge sources that are actually target_name matches? get node
			nb, ok := getNodeByID(st, project, id)
			if !ok || nb.Kind == KindFile || nb.FilePath == n.FilePath {
				continue
			}
			f := ensure(nb.FilePath, nb.Language)
			f.score += 1.0
		}
	}

	// Rank candidate files.
	cands := make([]*fileScore, 0, len(files))
	for _, f := range files {
		if f.score > 0 {
			cands = append(cands, f)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return len(cands[i].path) < len(cands[j].path)
	})
	res.CandidateFiles = len(cands)
	if len(cands) == 0 {
		return res, nil
	}
	if len(cands) > maxFiles {
		for _, f := range cands[maxFiles:] {
			res.OtherFiles = append(res.OtherFiles, f.path)
			if len(res.OtherFiles) >= 8 {
				break
			}
		}
		cands = cands[:maxFiles]
	}

	var out strings.Builder
	used := 0
	remainingBudget := func() int { return budget - used }

	for _, f := range cands {
		if remainingBudget() <= 400 {
			res.Truncated = true
			break
		}
		abs := filepath.Join(root, filepath.FromSlash(f.path))
		data, err := os.ReadFile(abs)
		if err != nil {
			res.Notes = append(res.Notes, "unreadable: "+f.path)
			continue
		}
		lines := splitLinesKeep(string(data))
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		n := len(lines)

		var ranges []LineRange
		// Seed node ranges first (capped preview). Seeds are in relevance order,
		// so the per-file budget goes to the best matches before top-of-file fill.
		seeds := f.seeds
		if len(seeds) > 6 {
			seeds = seeds[:6]
		}
		for _, s := range seeds {
			st0 := s.StartLine - 2
			if st0 < 1 {
				st0 = 1
			}
			en := s.EndLine
			if en > n {
				en = n
			}
			if en-st0+1 > maxNodePreviewLines {
				en = st0 + maxNodePreviewLines - 1
				if en > n {
					en = n
				}
			}
			if en >= st0 {
				ranges = append(ranges, LineRange{Start: st0, End: en, Label: s.Name})
			}
		}
		// Header snippet (imports + leading declarations such as const/type
		// blocks) if not already covered at the top. Keeping declarations in
		// view avoids "mystery constant" answers after ranges are omitted.
		headerEnd := 40
		if headerEnd > n {
			headerEnd = n
		}
		coveredTop := false
		for _, r := range ranges {
			if r.Start <= 3 {
				coveredTop = true
			}
		}
		if !coveredTop && len(ranges) < 6 {
			ranges = append(ranges, LineRange{Start: 1, End: headerEnd, Label: "header"})
		}
		if len(ranges) == 0 {
			// path-only match: show the first lines
			end := 50
			if end > n {
				end = n
			}
			ranges = append(ranges, LineRange{Start: 1, End: end, Label: "match"})
		}
		// merge overlapping / close ranges
		sort.SliceStable(ranges, func(i, j int) bool { return ranges[i].Start < ranges[j].Start })
		merged := []LineRange{}
		for _, r := range ranges {
			if r.Start < 1 {
				r.Start = 1
			}
			if r.End > n {
				r.End = n
			}
			if r.End < r.Start {
				continue
			}
			if len(merged) > 0 && r.Start <= merged[len(merged)-1].End+10 {
				if r.End > merged[len(merged)-1].End {
					merged[len(merged)-1].End = r.End
				}
				continue
			}
			merged = append(merged, r)
		}
		ranges = merged

		// Render with per-file and global budgets.
		var fb strings.Builder
		fileBudget := perFile
		if remainingBudget() < fileBudget {
			fileBudget = remainingBudget()
		}
		header := fmt.Sprintf("\n### %s (%d lines, score %.1f)\n", f.path, n, f.score)
		ef := ExploreFile{Path: f.path, Language: f.lang, Score: f.score, Lines: n}
		truncatedFile := false
		prevEnd := 0
		for _, r := range ranges {
			if fb.Len()+headerBudgetMargin > fileBudget {
				truncatedFile = true
				break
			}
			if prevEnd > 0 && r.Start > prevEnd+1 {
				fb.WriteString(fmt.Sprintf("// ... (lines %d-%d omitted; use ts_node \"%s:%d\")\n", prevEnd+1, r.Start-1, f.path, prevEnd+1))
			}
			chunkHeader := fmt.Sprintf("```%s\n", fenceLang(f.lang))
			if fb.Len()+len(chunkHeader) > fileBudget-60 {
				truncatedFile = true
				break
			}
			fb.WriteString(chunkHeader)
			written := 0
			truncatedRange := false
			for ln := r.Start; ln <= r.End; ln++ {
				text := lines[ln-1]
				if fb.Len()+len(text)+1 > fileBudget-40 {
					truncatedRange = true
					truncatedFile = true
					break
				}
				fb.WriteString(text)
				fb.WriteByte('\n')
				written++
			}
			if truncatedRange {
				fb.WriteString(fmt.Sprintf("// ... (%d more lines not shown; use ts_node \"%s:%d\")\n", r.End-(r.Start+written-1), f.path, r.Start+written))
			}
			fb.WriteString("```\n")
			// record actually shown range
			shownEnd := r.Start + max(written, 0) - 1
			ef.Ranges = append(ef.Ranges, LineRange{Start: r.Start, End: shownEnd, Label: r.Label})
			if truncatedRange {
				break
			}
			prevEnd = r.End
		}
		if fb.Len() == 0 {
			continue
		}
		out.WriteString(header)
		out.WriteString(fb.String())
		used = out.Len()
		ef.Truncated = truncatedFile
		if truncatedFile {
			res.Truncated = true
		}
		res.Files = append(res.Files, ef)
	}

	// Relations summary for top seeds.
	relSeen := map[string]bool{}
	for _, n := range topSeeds {
		key := n.FilePath + ":" + n.Name
		if relSeen[key] {
			continue
		}
		relSeen[key] = true
		callers, _ := Callers(st, project, n.QualifiedName, 5)
		callees, _ := Callees(st, project, n.QualifiedName, 5)
		var names []string
		for _, c := range callees {
			if c.Node.Kind != "unresolved" {
				names = append(names, c.Node.Name)
			}
		}
		if len(names) > 5 {
			names = names[:5]
		}
		rel := fmt.Sprintf("- %s (%s) %s:%d — callers: %d; calls: %s", n.Name, n.Kind, n.FilePath, n.StartLine, len(callers), strings.Join(names, ", "))
		if len(callers) > 0 {
			var cn []string
			for i, c := range callers {
				if i >= 3 {
					break
				}
				cn = append(cn, c.Node.Name)
			}
			rel += " (e.g. " + strings.Join(cn, ", ") + ")"
		}
		res.Relations = append(res.Relations, rel)
	}
	if len(res.Relations) > 0 && out.Len()+600 < budget {
		var rb strings.Builder
		rb.WriteString("\n## Relations\n")
		for _, r := range res.Relations {
			if rb.Len() > 900 {
				break
			}
			rb.WriteString(r)
			rb.WriteByte('\n')
		}
		out.WriteString(rb.String())
		used = out.Len()
	}
	if len(res.OtherFiles) > 0 {
		out.WriteString("\nOther relevant files: " + strings.Join(res.OtherFiles, ", ") + "\n")
	}
	res.Output = strings.TrimLeft(out.String(), "\n")
	res.Chars = len(res.Output)
	return res, nil
}

const headerBudgetMargin = 80

func fenceLang(lang string) string {
	switch lang {
	case "typescript":
		return "ts"
	case "javascript":
		return "js"
	case "python":
		return "py"
	case "go":
		return "go"
	}
	return ""
}

func appendSeed(seeds []Node, n Node) []Node {
	for _, s := range seeds {
		if s.ID == n.ID {
			return seeds
		}
	}
	return append(seeds, n)
}

var _ = headerBudgetMargin
