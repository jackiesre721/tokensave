package index

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// CoverageDigest selects lines to maximize the number of distinct salient
// tokens (identifiers, numbers, error keywords) kept within budget. Unlike a
// fixed per-line score, the value of a line drops as its tokens are already
// covered by previously selected lines, so the digest favours information
// spread across the whole output.
var coverTokenRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{2,}|\d+(?:\.\d+)?`)

func coverTokens(line string) []string {
	ms := coverTokenRe.FindAllString(line, -1)
	if len(ms) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ms))
	out := make([]string, 0, len(ms))
	for _, t := range ms {
		t = strings.ToLower(t)
		if seen[t] || coverStop[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

var coverStop = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "return": true, "function": true, "const": true, "import": true,
	"export": true, "true": true, "false": true, "null": true, "undefined": true,
	"let": true, "var": true, "if": true, "else": true, "new": true, "await": true,
	"async": true, "string": true, "number": true, "boolean": true, "int": true,
}

type coverCand struct {
	chunk    int
	line     string
	seq      int
	tokens   []string
	critical bool
	decl     bool
	chosen   bool
}

var coverDeclRe = regexp.MustCompile(`^(?:\d+[:\-\t]\s*)?(?:export\s+|default\s+|async\s+|public\s+|private\s+|pub\s+)*(?:function|class|interface|type|enum|const|let|var|def|func|struct|impl|trait|fn|package)\b`)

// intentWords extracts meaningful keywords from the tool command / file path
// so the digest can prioritise lines relevant to what the agent asked for.
var intentWordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_$]{2,}`)
var intentStop = map[string]bool{
	"the": true, "and": true, "for": true, "cat": true, "sed": true, "awk": true,
	"grep": true, "head": true, "tail": true, "nl": true, "ls": true, "find": true,
	"cd": true, "rg": true, "wc": true, "sort": true, "uniq": true, "git": true,
	"users": true, "src": true, "perf": true, "dist": true, "node": true, "modules": true,
	"include": true, "exclude": true, "max": true, "min": true, "print": true,
}

func IntentWords(intent string) map[string]bool {
	out := map[string]bool{}
	for _, w := range intentWordRe.FindAllString(intent, -1) {
		lw := strings.ToLower(w)
		if intentStop[lw] || len(lw) < 4 || len(lw) > 40 {
			continue
		}
		// Pure numeric tokens (line ranges etc.) do not identify lines.
		if lw[0] >= '0' && lw[0] <= '9' {
			continue
		}
		out[lw] = true
	}
	return out
}

// CoverageDigest runs CoverageDigestWithIntent without command intent.
func CoverageDigest(chunks []Chunk, budgetBytes int) string {
	return CoverageDigestWithIntent(chunks, budgetBytes, "")
}

// CoverageDigestWithIntent returns an extractive digest within budgetBytes
// that maximises distinct salient-token coverage, boosting lines that match
// keywords from the tool command / path (the agent's intent).
func CoverageDigestWithIntent(chunks []Chunk, budgetBytes int, intent string) string {
	if len(chunks) == 0 || budgetBytes <= 0 {
		return ""
	}
	intentWords := IntentWords(intent)
	for i := range chunks {
		chunks[i].Text = collapseExactRuns(chunks[i].Text)
	}
	const headerCost = 28
	const reserve = 140
	avail := budgetBytes - reserve
	if avail < 200 {
		return ""
	}
	// Build candidates with the same template sampling as DigestChunks.
	freq := map[string]int{}
	for _, c := range chunks {
		for _, raw := range strings.Split(c.Text, "\n") {
			t := strings.TrimSpace(raw)
			if t != "" {
				freq[digestSkeleton(t)]++
			}
		}
	}
	maxSkelKeep := budgetBytes / (DigestLineMax + 1) * 2
	if maxSkelKeep < 3 {
		maxSkelKeep = 3
	}
	if maxSkelKeep > 40 {
		maxSkelKeep = 40
	}
	step := map[string]int{}
	occ := map[string]int{}
	for sk, n := range freq {
		if n > maxSkelKeep {
			step[sk] = (n + maxSkelKeep - 1) / maxSkelKeep
		} else {
			step[sk] = 1
		}
	}
	cands := []*coverCand{}
	byChunk := make([][]int, len(chunks))
	seenLine := map[string]bool{}
	seenSkel := map[string]int{}
	for ci, c := range chunks {
		seq := 0
		for _, raw := range strings.Split(c.Text, "\n") {
			t := strings.TrimSpace(raw)
			if t == "" || len(t) < 2 || t == "}" || t == "{" || t == ");" {
				continue
			}
			sk := digestSkeleton(t)
			o := occ[sk]
			occ[sk]++
			if step[sk] > 1 && o%step[sk] != 0 {
				continue
			}
			if seenLine[t] || seenSkel[sk] >= maxSkelKeep {
				continue
			}
			seenLine[t] = true
			seenSkel[sk]++
			line := digestClip(t, DigestLineMax)
			if line == "" {
				continue
			}
			crit := strings.Contains(t, "error") || strings.Contains(t, "Error") || strings.Contains(t, "FAIL") || strings.Contains(t, "fail") || strings.Contains(t, "panic") || strings.Contains(t, "warn") || strings.Contains(t, "timeout")
			c := &coverCand{chunk: ci, line: line, seq: seq, tokens: coverTokens(line), critical: crit, decl: coverDeclRe.MatchString(t)}
			seq++
			cands = append(cands, c)
			byChunk[ci] = append(byChunk[ci], len(cands)-1)
		}
	}
	if len(cands) == 0 {
		return ""
	}
	covered := map[string]bool{}
	chosen := make([]*coverCand, 0, 64)
	used := 0
	add := func(c *coverCand) bool {
		cost := len(c.line) + 1
		if len(chosen) > 0 && used+cost > avail {
			return false
		}
		c.chosen = true
		used += cost
		chosen = append(chosen, c)
		for _, t := range c.tokens {
			covered[t] = true
		}
		return true
	}
	gainOf := func(c *coverCand) float64 {
		g := 0.0
		for _, t := range c.tokens {
			if !covered[t] {
				w := 1.0
				if len(t) >= 6 {
					w = 1.4
				}
				g += w
			}
		}
		if c.critical {
			g *= 2
		}
		if c.decl {
			g *= 1.25
		}
		if len(intentWords) > 0 {
			hits := 0
			for _, t := range c.tokens {
				if intentWords[t] {
					hits++
				}
			}
			if hits > 0 {
				boost := 1.5 + 0.5*float64(hits)
				if boost > 3 {
					boost = 3
				}
				g *= boost
			}
		}
		return g
	}
	// Pass 1: guarantee each chunk gets its best line if it fits.
	for ci := range chunks {
		best := -1
		bestG := -1.0
		for _, idx := range byChunk[ci] {
			c := cands[idx]
			if g := gainOf(c); g > bestG {
				bestG, best = g, idx
			}
		}
		if best >= 0 && bestG > 0 {
			add(cands[best])
		}
	}
	// Pass 2: greedy max marginal coverage per byte.
	for {
		best := -1
		bestVal := 0.0
		for i, c := range cands {
			if c.chosen {
				continue
			}
			cost := len(c.line) + 1 + headerCost
			if used+cost > avail {
				continue
			}
			g := gainOf(c)
			if g <= 0 {
				continue
			}
			v := g / float64(cost)
			if v > bestVal {
				bestVal, best = v, i
			}
		}
		if best < 0 {
			break
		}
		add(cands[best])
	}
	if len(chosen) == 0 {
		return ""
	}
	// Group by chunk, restore original order, render.
	perChunk := make([][]*coverCand, len(chunks))
	for _, c := range chosen {
		perChunk[c.chunk] = append(perChunk[c.chunk], c)
	}
	var b strings.Builder
	for ci, cs := range perChunk {
		if len(cs) == 0 {
			continue
		}
		sort.SliceStable(cs, func(i, j int) bool { return cs[i].seq < cs[j].seq })
		fmt.Fprintf(&b, "--- chunk %d (digest) ---\n", chunks[ci].Ord)
		for _, c := range cs {
			if b.Len()+len(c.line)+1 > budgetBytes {
				break
			}
			b.WriteString(c.line)
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
