// Package quality computes a deterministic information-retention score for a
// compressed output relative to its raw input. It is a heuristic proxy used
// in traces (not an LLM answer-quality judge): how many salient tokens and
// critical lines from the raw output survive in the delivered text.
package quality

import (
	"math"
	"regexp"
	"sort"
	"strings"
)

// Report is the quality measurement of one compression step.
type Report struct {
	Score         int     `json:"quality_score"`
	SalientTotal  int     `json:"quality_salient_total"`
	SalientKept   int     `json:"quality_salient_kept"`
	SalientPct    float64 `json:"quality_salient_pct"`
	CriticalTotal int     `json:"quality_critical_total"`
	CriticalKept  int     `json:"quality_critical_kept"`
	CriticalLost  int     `json:"quality_critical_lost"`
	CriticalPct   float64 `json:"quality_critical_pct"`
}

var (
	tokenRe    = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]{3,}|\d+(?:\.\d+)?`)
	criticalRe = regexp.MustCompile(`(?i)\b(?:error|failed|failure|panic|fatal|exception|denied|timeout|warning|warn)\b`)
	spaceRe    = regexp.MustCompile(`\s+`)
)

var stopwords = map[string]bool{
	"true": true, "false": true, "null": true, "none": true, "with": true, "from": true, "that": true, "this": true,
	"have": true, "will": true, "been": true, "were": true, "they": true, "their": true, "there": true, "here": true,
	"each": true, "also": true, "into": true, "only": true, "when": true, "then": true, "than": true, "more": true,
	"most": true, "some": true, "such": true, "your": true, "about": true, "after": true, "before": true, "other": true,
	"using": true, "used": true, "returns": true, "line": true, "lines": true, "file": true, "files": true,
	"http": true, "https": true, "status": true, "case": true, "package": true, "import": true, "const": true, "type": true,
	"func": true, "return": true, "string": true, "int64": true, "bool": true, "any": true, "for": true, "and": true,
	"not": true, "but": true, "are": true, "was": true, "use": true, "can": true, "may": true, "new": true,
}

func normLine(s string) string {
	return strings.ToLower(strings.TrimSpace(spaceRe.ReplaceAllString(s, " ")))
}

func sampleEvenly(items []string, max int) []string {
	if len(items) <= max {
		return items
	}
	out := make([]string, 0, max)
	for i := 0; i < max; i++ {
		out = append(out, items[i*len(items)/max])
	}
	return out
}

// Check measures how much of raw's salient tokens and critical lines are
// still visible (substring match) in delivered.
func Check(raw, delivered string) Report {
	r := Report{Score: 100}
	if strings.TrimSpace(raw) == "" {
		return r
	}
	lowerOut := strings.ToLower(delivered)
	if strings.TrimSpace(delivered) == "" {
		lowerOut = ""
	}

	// Salient tokens: identifiers >=4 chars and numbers, stopwords removed,
	// deterministic order, sampled evenly if very many.
	seen := map[string]bool{}
	var toks []string
	for _, m := range tokenRe.FindAllString(raw, -1) {
		t := strings.ToLower(m)
		if seen[t] || stopwords[t] {
			continue
		}
		seen[t] = true
		toks = append(toks, t)
	}
	sort.Strings(toks)
	toks = sampleEvenly(toks, 160)
	r.SalientTotal = len(toks)
	for _, t := range toks {
		kept := strings.Contains(lowerOut, t)
		// Filtered/hashed forms: a long token (e.g. a 40-char git commit hash)
		// shortened to its first 7 chars still counts as retained.
		if !kept && len(t) >= 12 && strings.Contains(lowerOut, t[:7]) {
			kept = true
		}
		if kept {
			r.SalientKept++
		}
	}
	if r.SalientTotal > 0 {
		r.SalientPct = float64(r.SalientKept) * 100 / float64(r.SalientTotal)
	}

	// Critical lines: lines mentioning error/fail/panic/deny/timeout/warn.
	seenLine := map[string]bool{}
	var crit []string
	for _, line := range strings.Split(raw, "\n") {
		t := strings.TrimSpace(line)
		if len(t) < 8 || !criticalRe.MatchString(t) {
			continue
		}
		// Code definitions that happen to mention an error return type are
		// not error/log lines; only count real diagnostics/log lines.
		low := strings.ToLower(t)
		if strings.Contains(low, "func ") || strings.Contains(low, "def ") || strings.Contains(low, "class ") || strings.Contains(low, "type ") {
			continue
		}
		n := normLine(t)
		if seenLine[n] {
			continue
		}
		seenLine[n] = true
		crit = append(crit, n)
	}
	sort.Strings(crit)
	crit = sampleEvenly(crit, 60)
	r.CriticalTotal = len(crit)
	for _, line := range crit {
		probe := line
		if len(probe) > 70 {
			probe = probe[:70]
		}
		if strings.Contains(lowerOut, probe) {
			r.CriticalKept++
		}
	}
	r.CriticalLost = r.CriticalTotal - r.CriticalKept
	if r.CriticalTotal > 0 {
		r.CriticalPct = float64(r.CriticalKept) * 100 / float64(r.CriticalTotal)
	}

	score := r.SalientPct
	if r.CriticalTotal > 0 {
		score = 0.7*r.SalientPct + 0.3*r.CriticalPct
	}
	if r.SalientTotal == 0 && r.CriticalTotal == 0 {
		// Nothing extractable: judge by empty vs non-empty.
		if strings.TrimSpace(delivered) == "" && strings.TrimSpace(raw) != "" {
			score = 0
		} else {
			score = 100
		}
	}
	if strings.TrimSpace(delivered) == "" {
		score = 0
	}
	r.Score = int(math.Round(score))
	if r.Score < 0 {
		r.Score = 0
	} else if r.Score > 100 {
		r.Score = 100
	}
	return r
}

// Attrs flattens a report into trace span attributes.
func (r Report) Attrs() map[string]any {
	return map[string]any{
		"quality_score":          r.Score,
		"quality_salient_pct":    math.Round(r.SalientPct*10) / 10,
		"quality_salient_total":  r.SalientTotal,
		"quality_salient_kept":   r.SalientKept,
		"quality_critical_total": r.CriticalTotal,
		"quality_critical_kept":  r.CriticalKept,
		"quality_critical_lost":  r.CriticalLost,
		"quality_metric":         "text-retention-v2",
	}
}
