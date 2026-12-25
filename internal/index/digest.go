package index

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Digest limits and heuristics. A digest is an extractive preview used when
// a large output has no keyword overlap with the command that produced it:
// instead of showing only the first chunk, show representative unique lines
// from every chunk so facts spread across the output stay visible.
const (
	DigestLineMax    = 240
	digestHeaderCost = 28
	digestReserve    = 140
)

var (
	digestDigitsRe = regexp.MustCompile(`\d+`)
	digestSpaceRe  = regexp.MustCompile(`\s+`)
	digestUpperRe  = regexp.MustCompile(`[A-Z]{2,}`)
	digestHintRe   = regexp.MustCompile(`(?i)\b(?:error|warn|fail(?:ed|ure)?|panic|fatal|exception|timeout|denied|retry|budget|flag|policy|limit|max|min|ttl|port|key|token|secret|timeout)\b`)
)

// HasIntentMatch reports whether any intent token appears in the chunks.
// When false, chunk selection cannot rank chunks by relevance and callers
// should use DigestChunks instead of dumping the first chunks only.
func HasIntentMatch(chunks []Chunk, intent string) bool {
	if len(chunks) == 0 {
		return false
	}
	tokens := Tokenize(intent)
	if len(tokens) == 0 {
		return false
	}
	for _, c := range chunks {
		lower := strings.ToLower(c.Text)
		for _, t := range tokens {
			if strings.Contains(lower, t) {
				return true
			}
		}
	}
	return false
}

type digestCandidate struct {
	line  string
	score float64
	seq   int
}

func digestSkeleton(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = digestDigitsRe.ReplaceAllString(s, "#")
	s = digestSpaceRe.ReplaceAllString(s, " ")
	return s
}

func digestLineScore(line string, unique bool, first bool) float64 {
	score := 1.0
	n := utf8.RuneCountInString(line)
	if n >= 12 {
		score += 0.5
	}
	if strings.ContainsAny(line, "0123456789") {
		score += 1.2
	}
	if digestUpperRe.MatchString(line) {
		score += 1.0
	}
	if strings.ContainsAny(line, "=:") {
		score += 0.8
	}
	if digestHintRe.MatchString(line) {
		score += 1.5
	}
	if unique {
		score += 0.7
	}
	if first {
		score += 0.8
	}
	return score
}

func digestClip(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	if maxBytes <= len(ellipsis) {
		return s[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		return s[:maxBytes]
	}
	return s[:cut] + ellipsis
}

// DigestChunks returns an extractive digest of all chunks within budgetBytes.
// Repeated line templates (only digits differ) are collapsed; per-chunk unique
// lines with numbers, uppercase identifiers, key=value pairs or error-like
// words are preferred, taking the best line of every chunk first so later
// chunks are not starved by the head of the output.
func collapseExactRuns(text string) string {
	lines := strings.Split(text, "\n")
	if len(lines) < 2 {
		return text
	}
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && lines[j] == lines[i] {
			j++
		}
		if j-i > 1 && strings.TrimSpace(lines[i]) != "" {
			out = append(out, fmt.Sprintf("%s  (×%d)", lines[i], j-i))
		} else {
			out = append(out, lines[i])
		}
		i = j
	}
	return strings.Join(out, "\n")
}

func DigestChunks(chunks []Chunk, budgetBytes int) string {
	if len(chunks) == 0 || budgetBytes <= 0 {
		return ""
	}
	// Collapse consecutive identical lines into one line with a (×N) count so
	// repeated log noise does not consume budget while the count is preserved.
	for i := range chunks {
		chunks[i].Text = collapseExactRuns(chunks[i].Text)
	}
	if len(chunks) == 1 {
		if len(chunks[0].Text) <= budgetBytes {
			return chunks[0].Text
		}
		// Split a single large chunk into virtual sub-chunks so the digest
		// can sample representative lines spread across the whole output
		// instead of only keeping its head.
		text := chunks[0].Text
		parts := 4
		if len(text) < budgetBytes*3 {
			parts = 2
		}
		sub := make([]Chunk, 0, parts)
		lines := strings.Split(text, "\n")
		per := (len(lines) + parts - 1) / parts
		for i := 0; i < parts; i++ {
			lo, hi := i*per, (i+1)*per
			if lo >= len(lines) {
				break
			}
			if hi > len(lines) {
				hi = len(lines)
			}
			sub = append(sub, Chunk{Ord: i, Text: strings.Join(lines[lo:hi], "\n")})
		}
		if len(sub) <= 1 {
			return digestClip(text, budgetBytes)
		}
		chunks = sub
	}

	// Count line templates across the whole output.
	freq := map[string]int{}
	for _, c := range chunks {
		for _, raw := range strings.Split(c.Text, "\n") {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			freq[digestSkeleton(t)]++
		}
	}

	// How many lines sharing one template to keep: enough samples to show
	// variation (log levels, ids, durations) without repeating the template
	// to death.
	maxSkelKeep := budgetBytes / (DigestLineMax + 1) * 2
	if maxSkelKeep < 3 {
		maxSkelKeep = 3
	}
	if maxSkelKeep > 16 {
		maxSkelKeep = 16
	}
	skelStep := map[string]int{}
	skelOcc := map[string]int{}
	for sk, n := range freq {
		if n > maxSkelKeep {
			skelStep[sk] = (n + maxSkelKeep - 1) / maxSkelKeep
		} else {
			skelStep[sk] = 1
		}
	}

	all := make([][]digestCandidate, len(chunks))
	seenLine := map[string]bool{}
	for ci, c := range chunks {
		first := true
		seq := 0
		for _, raw := range strings.Split(c.Text, "\n") {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			sk := digestSkeleton(t)
			isFirst := first
			first = false
			// Empty and trivial punctuation lines add no value.
			if len(t) < 2 || t == "}" || t == "{" || t == ");" {
				continue
			}
			// Sample repeated templates evenly across the whole output.
			occ := skelOcc[sk]
			skelOcc[sk]++
			if skelStep[sk] > 1 && occ%skelStep[sk] != 0 {
				continue
			}
			if seenLine[t] {
				continue
			}
			seenLine[t] = true
			line := digestClip(t, DigestLineMax)
			if line == "" {
				continue
			}
			sc := digestLineScore(t, freq[sk] == 1, isFirst)
			all[ci] = append(all[ci], digestCandidate{line: line, score: sc, seq: seq})
			seq++
		}
		sort.SliceStable(all[ci], func(a, b int) bool {
			if all[ci][a].score != all[ci][b].score {
				return all[ci][a].score > all[ci][b].score
			}
			return all[ci][a].seq < all[ci][b].seq
		})
	}

	chosen := make([][]digestCandidate, len(chunks))
	used := 0
	maxRank := 0
	for _, cs := range all {
		if len(cs) > maxRank {
			maxRank = len(cs)
		}
	}
	// Round-robin by rank so every chunk gets its best line before any chunk
	// gets a second line, until the byte budget is exhausted.
	for rank := 0; rank < maxRank; rank++ {
		for ci := range chunks {
			if rank >= len(all[ci]) {
				continue
			}
			c := all[ci][rank]
			cost := len(c.line) + 1
			if len(chosen[ci]) == 0 {
				cost += digestHeaderCost
			}
			if used+cost > budgetBytes-digestReserve {
				continue
			}
			chosen[ci] = append(chosen[ci], c)
			used += cost
		}
	}

	var b strings.Builder
	for ci, c := range chunks {
		if len(chosen[ci]) == 0 {
			continue
		}
		// Restore original order within each chunk for readability.
		sort.SliceStable(chosen[ci], func(a, b int) bool {
			return chosen[ci][a].seq < chosen[ci][b].seq
		})
		fmt.Fprintf(&b, "--- chunk %d (digest) ---\n", c.Ord)
		for _, line := range chosen[ci] {
			if b.Len()+len(line.line)+1 > budgetBytes {
				break
			}
			b.WriteString(line.line)
			b.WriteByte('\n')
		}
	}
	if b.Len() > budgetBytes {
		return digestClip(b.String(), budgetBytes)
	}
	return strings.TrimRight(b.String(), "\n")
}
