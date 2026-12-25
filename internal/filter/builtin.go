package filter

import (
	"fmt"
	"regexp"
	"strings"
)

func rx(p string) *regexp.Regexp { return regexp.MustCompile(p) }

func splitLines(raw string) []string {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.TrimRight(raw, "\n")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func capLines(lines []string, max int) []string {
	if len(lines) <= max {
		return lines
	}
	omitted := len(lines) - max
	head := max - 5
	if head < 1 {
		head = 1
	}
	out := append([]string{}, lines[:head]...)
	out = append(out, fmt.Sprintf("... (%d lines omitted)", omitted))
	out = append(out, lines[len(lines)-4:]...)
	return out
}

var envAssignRe = regexp.MustCompile(`^\s*[A-Za-z_][A-Za-z0-9_]*=`)

func stripEnvPrefix(cmd string) string {
	for {
		if m := envAssignRe.FindString(cmd); m != "" {
			cmd = cmd[len(m):]
			continue
		}
		break
	}
	return cmd
}

func buildBuiltins() []*Filter {
	var bs []*Filter
	add := func(name, desc, pattern string, fn func(string) string) {
		re := rx(pattern)
		bs = append(bs, &Filter{
			Name:        name,
			Description: desc,
			Match:       func(cmd string) bool { return re.MatchString(stripEnvPrefix(cmd)) },
			Apply:       fn,
		})
	}
	add("git-status", "Compact git status", `^git\s+(?:-\S+\s+)*status\b`, gitStatus)
	add("git-diff", "Compact git diff", `^git\s+(?:-\S+\s+)*diff\b`, gitDiff)
	add("git-log", "Compact git log", `^git\s+(?:-\S+\s+)*log\b`, func(s string) string {
		return gitLog(s, 20)
	})
	add("git-show", "Compact git show", `^git\s+(?:-\S+\s+)*show\b`, gitShow)
	add("go-test", "Compact go test output", `^go\s+test\b`, goTest)
	add("go-build", "Compact go build/vet output", `^go\s+(?:build|vet|install|generate)\b|^golangci-lint\b`, goBuild)
	add("grep", "Group and cap grep/rg matches", `^(?:grep|egrep|fgrep|rg|ag)\b`, grepFilter)
	add("ls", "Compact plain ls output", `^ls(?:\s|$)`, lsFilter)
	add("tree", "Cap tree output", `^tree\b`, func(s string) string {
		return strings.Join(capLines(splitLines(s), 80), "\n")
	})
	add("cargo", "Compact cargo build/test output", `^cargo\s+(?:build|check|test|clippy|run|bench|doc|nextest)\b`, cargoFilter)
	add("pytest", "Compact pytest output", `^(?:python3?\s+-m\s+)?pytest\b|^python3?\s+-m\s+pytest\b`, pytestFilter)
	add("js-test", "Compact JS test runner output", `^(?:npm|pnpm|yarn|bun)\s+(?:run\s+)?(?:test|vitest|jest)\b|^(?:npx\s+)?(?:vitest|jest)\b`, jsTestFilter)
	add("tsc", "Compact tsc output", `^(?:npx\s+)?tsc\b`, tscFilter)
	add("lint", "Compact linter output", `^(?:eslint|prettier|flake8|ruff|mypy|rubocop|stylelint)\b`, lintFilter)
	add("docker", "Trim docker build noise", `^docker\s+(?:build|buildx\s+build|compose\s+(?:build|up|logs))\b`, dockerFilter)
	add("curl", "Compact curl verbose output", `^curl\b`, curlFilter)
	return bs
}

// ---------- git ----------

var gitHintRe = regexp.MustCompile(`^\s*\((?:use|reset|run|merge|commit|stash|rebase)\b`)
var gitStatusFileRe = regexp.MustCompile(`^\s+(modified|new file|deleted|renamed|copied|typechange|both modified|both deleted|added by us|deleted by them|unmerged|untracked):?\s+(.+)$`)

func gitStatus(raw string) string {
	var out []string
	section := ""
	var flags []string
	for _, l := range splitLines(raw) {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "On branch "):
			section = ""
			out = append(out, "branch: "+strings.TrimPrefix(l, "On branch "))
		case strings.HasPrefix(l, "HEAD detached"):
			out = append(out, l)
		case strings.HasPrefix(l, "Your branch is up to date"):
			// drop
		case strings.HasPrefix(l, "Your branch is ahead") || strings.HasPrefix(l, "Your branch is behind") || strings.HasPrefix(l, "You have unmerged"):
			flags = append(flags, t)
		case strings.HasPrefix(l, "Changes to be committed"):
			section = "staged"
		case strings.HasPrefix(l, "Changes not staged"):
			section = "modified"
		case strings.HasPrefix(l, "Untracked files"):
			section = "untracked"
		case strings.HasPrefix(l, "Unmerged paths"):
			section = "conflict"
		case t == "" || gitHintRe.MatchString(l) || strings.HasPrefix(t, "no changes added") || strings.HasPrefix(t, "nothing added") || strings.HasPrefix(t, "nothing to commit") || strings.HasPrefix(t, "and "):
			continue
		case strings.HasPrefix(l, "\t") || strings.HasPrefix(l, "        ") || gitStatusFileRe.MatchString(l):
			if m := gitStatusFileRe.FindStringSubmatch(l); m != nil {
				code := map[string]string{"modified": "M", "new file": "A", "deleted": "D", "renamed": "R", "copied": "C", "untracked": "??", "unmerged": "U", "both modified": "UU", "typechange": "T"}[m[1]]
				if code == "" {
					code = "?"
				}
				if code == "??" || section == "" {
					out = append(out, code+" "+m[2])
				} else {
					out = append(out, code+" "+m[2])
				}
			} else {
				name := strings.TrimSpace(l)
				code := map[string]string{"staged": "A", "modified": "M", "untracked": "??", "conflict": "U"}[section]
				if code == "" {
					code = "?"
				}
				out = append(out, code+" "+name)
			}
		default:
			if t != "" && strings.Contains(l, "modified:") {
				out = append(out, t)
			} else if section == "" && t != "" && !strings.HasPrefix(t, "(") {
				out = append(out, t)
			}
		}
	}
	if len(out) == 0 {
		return "(clean)"
	}
	if len(out) > 40 {
		flags = append(flags, fmt.Sprintf("... (+%d more entries)", len(out)-40))
		out = out[:40]
	}
	if len(flags) > 0 {
		out = append(out, strings.Join(flags, "; "))
	}
	return strings.Join(out, "\n")
}

var hunkRe = regexp.MustCompile(`^@@`)

func gitDiff(raw string) string {
	var out []string
	ctxRun := 0
	inHunk := false
	for _, l := range splitLines(raw) {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			out = append(out, l)
			ctxRun = 0
			inHunk = false
		case strings.HasPrefix(l, "@@"):
			out = append(out, l)
			ctxRun = 0
			inHunk = true
		case strings.HasPrefix(l, "index "), strings.HasPrefix(l, "--- "), strings.HasPrefix(l, "+++ "),
			strings.HasPrefix(l, "old mode"), strings.HasPrefix(l, "new mode"),
			strings.HasPrefix(l, "similarity index"):
			continue
		case strings.HasPrefix(l, "+") || strings.HasPrefix(l, "-"):
			out = append(out, l)
			ctxRun = 0
		default:
			if !inHunk {
				if strings.TrimSpace(l) != "" {
					out = append(out, l)
				}
				continue
			}
			// context line: keep only one line per run
			ctxRun++
			if ctxRun <= 1 {
				out = append(out, l)
			}
		}
	}
	if len(out) > 250 {
		omitted := len(out) - 245
		out = append(out[:240], fmt.Sprintf("... (%d diff lines omitted)", omitted))
	}
	return strings.Join(out, "\n")
}

var commitRe = regexp.MustCompile(`^commit ([0-9a-f]{7,40})`)
var commitHeaderRe = regexp.MustCompile(`(?m)^commit [0-9a-f]{7,40}`)

func gitLog(raw string, max int) string {
	var out []string
	// `git log --oneline` (and similar compact formats) has no "commit <sha>"
	// header; keep its lines instead of reporting "(no commits)".
	if !commitHeaderRe.MatchString(raw) {
		for _, l := range splitLines(raw) {
			t := strings.TrimSpace(l)
			if t != "" {
				out = append(out, truncateRunes(t, 120))
			}
		}
		if len(out) > max {
			omitted := len(out) - max
			out = append(out[:max], fmt.Sprintf("... (%d commits omitted)", omitted))
		}
		return strings.Join(out, "\n")
	}
	hash := ""
	gotSubject := false
	for _, l := range splitLines(raw) {
		if m := commitRe.FindStringSubmatch(l); m != nil {
			if hash != "" && !gotSubject {
				out = append(out, hash)
			}
			hash = m[1][:min(7, len(m[1]))]
			gotSubject = false
			continue
		}
		if hash == "" || gotSubject {
			continue
		}
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "Author:") || strings.HasPrefix(t, "Date:") || strings.HasPrefix(t, "Merge:") || strings.HasPrefix(t, "AuthorDate:") || strings.HasPrefix(t, "CommitDate:") {
			continue
		}
		// skip decorations/date-only lines if custom format
		out = append(out, hash+" "+truncateRunes(t, 110))
		gotSubject = true
	}
	if hash != "" && !gotSubject {
		out = append(out, hash)
	}
	if len(out) == 0 {
		return strings.TrimSpace(raw)
	}
	if len(out) > max {
		omitted := len(out) - max
		out = append(out[:max], fmt.Sprintf("... (%d commits omitted)", omitted))
	}
	return strings.Join(out, "\n")
}

func gitShow(raw string) string {
	lines := splitLines(raw)
	// header: commit + subject (first 4-6 lines), then diff
	var out []string
	i := 0
	gotSubject := false
	for ; i < len(lines); i++ {
		l := lines[i]
		if strings.HasPrefix(l, "diff --git ") || strings.HasPrefix(l, "@@") {
			break
		}
		if m := commitRe.FindStringSubmatch(l); m != nil {
			out = append(out, m[1][:min(7, len(m[1]))])
			continue
		}
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "Author:") || strings.HasPrefix(t, "Date:") || strings.HasPrefix(t, "Merge:") {
			continue
		}
		if !gotSubject {
			out = append(out, " "+truncateRunes(t, 110))
			gotSubject = true
		} else if strings.HasPrefix(l, "    ") {
			out = append(out, truncateRunes(t, 110))
		}
	}
	if i < len(lines) {
		d := gitDiff(strings.Join(lines[i:], "\n"))
		if d != "" {
			out = append(out, d)
		}
	}
	return strings.Join(out, "\n")
}

// ---------- go ----------

var (
	goOKRe       = regexp.MustCompile(`^ok\s+(\S+)`)
	goPassRe     = regexp.MustCompile(`^--- PASS`)
	goPassTestRe = regexp.MustCompile(`^--- PASS: (\S+)`)
	goNoTestRe   = regexp.MustCompile(`^\?\s+(\S+)`)
	goSkipNoise  = regexp.MustCompile(`^(?:=== (?:RUN|PAUSE|CONT|NAME)\b|--- PASS|PASS$|ok\s+\S+)`)
	goFailLineRe = regexp.MustCompile(`^(?:--- )?FAIL\b|^FAIL\s|\[build failed\]|^#\s|panic:|fatal error:`)
)

func goTest(raw string) string {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return ""
	}
	failed := false
	for _, l := range lines {
		if goFailLineRe.MatchString(l) {
			failed = true
			break
		}
	}
	if !failed {
		type okPkg struct {
			name  string
			tests []string
		}
		var pkgs []okPkg
		var noTests []string
		var pending []string
		for _, raw := range lines {
			l := strings.TrimSpace(raw)
			if strings.HasPrefix(l, "?") {
				if m := goNoTestRe.FindStringSubmatch(l); m != nil {
					noTests = append(noTests, m[1])
				}
				continue
			}
			if m := goPassTestRe.FindStringSubmatch(raw); m != nil {
				pending = append(pending, m[1])
				continue
			}
			if m := goOKRe.FindStringSubmatch(l); m != nil {
				pkgs = append(pkgs, okPkg{name: m[1], tests: pending})
				pending = nil
			}
		}
		if len(pkgs) == 0 {
			// e.g. `go test -run X` with all passing tests verbose; nothing useful
			return "ok"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "ok: %d packages passed", len(pkgs))
		if len(noTests) > 0 {
			fmt.Fprintf(&b, ", %d no test files", len(noTests))
		}
		// Keep the package -> test mapping so verbose runs remain answerable
		// without recall, while staying far smaller than the original log.
		const perPkgCap, totalNameCap = 12, 80
		namesLeft := totalNameCap
		pkgsLeft := 80
		for _, p := range pkgs {
			if pkgsLeft <= 0 {
				break
			}
			pkgsLeft--
			if len(p.tests) == 0 {
				fmt.Fprintf(&b, "\nok %s", p.name)
				continue
			}
			shown := p.tests
			omitted := 0
			if len(shown) > perPkgCap {
				omitted = len(shown) - perPkgCap
				shown = shown[:perPkgCap]
			}
			if namesLeft <= 0 {
				fmt.Fprintf(&b, "\nok %s (+%d tests)", p.name, len(shown)+omitted)
				continue
			}
			if len(shown) > namesLeft {
				omitted += len(shown) - namesLeft
				shown = shown[:namesLeft]
			}
			namesLeft -= len(shown)
			fmt.Fprintf(&b, "\nok %s: %s", p.name, strings.Join(shown, ", "))
			if omitted > 0 {
				fmt.Fprintf(&b, " (+%d more tests)", omitted)
			}
		}
		if len(noTests) > 0 {
			show := noTests
			if len(show) > 30 {
				show = show[:30]
			}
			for _, n := range show {
				fmt.Fprintf(&b, "\n? %s [no test files]", n)
			}
			if len(noTests) > len(show) {
				fmt.Fprintf(&b, "\n? (+%d more no-test packages omitted)", len(noTests)-len(show))
			}
		}
		return b.String()
	}
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, "--- PASS") || strings.HasPrefix(l, "=== RUN") || strings.HasPrefix(l, "=== PAUSE") || strings.HasPrefix(l, "=== CONT") || strings.HasPrefix(l, "=== NAME") || l == "PASS" || goOKRe.MatchString(l) {
			continue
		}
		out = append(out, truncateRunes(l, 220))
	}
	out = capLines(out, 140)
	return strings.Join(out, "\n")
}

func goBuild(raw string) string {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return "ok (no errors)"
	}
	seen := map[string]bool{}
	var out []string
	for _, l := range lines {
		t := strings.TrimRight(l, " \t")
		if strings.TrimSpace(t) == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, truncateRunes(t, 240))
	}
	if len(out) == 0 {
		return "ok (no errors)"
	}
	out = capLines(out, 80)
	return strings.Join(out, "\n")
}

// ---------- grep ----------

var grepLineRe = regexp.MustCompile(`^([^:\n]+?):(\d+)[:-](.*)$`)

const grepInlineBudget = 12000

var grepDefHeadRe = regexp.MustCompile(`^((?:export\s+)?(?:async\s+)?(?:def|class|function|interface|enum|struct|type)\s+[A-Za-z_$][\w$]*)`)

// compactGrepLine keeps the identifying part of code-definition lines (file,
// line and symbol name) and the full text of ordinary matches (truncated).
// This preserves every location and symbol name in large grep output while
// dropping parameter lists and bodies.
func compactGrepLine(content string) string {
	t := strings.TrimSpace(content)
	if strings.HasPrefix(t, "func ") {
		rest := t[5:]
		recv := ""
		if strings.HasPrefix(rest, "(") {
			if i := strings.Index(rest, ")"); i > 1 {
				recv = rest[:i+1] + " "
				rest = strings.TrimSpace(rest[i+1:])
			}
		}
		end := len(rest)
		for i, r := range rest {
			if r == '(' || r == '[' || r == ' ' || r == '\t' {
				end = i
				break
			}
		}
		if end > 0 {
			return "func " + recv + rest[:end]
		}
	}
	if m := grepDefHeadRe.FindString(t); m != "" {
		return m
	}
	return truncateRunes(t, 180)
}

func grepFilter(raw string) string {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return ""
	}
	type fileGroup struct {
		file  string
		lines []string
		total int
	}
	var order []string
	groups := map[string]*fileGroup{}
	unparsed := 0
	for _, l := range lines {
		m := grepLineRe.FindStringSubmatch(l)
		if m == nil {
			unparsed++
			continue
		}
		f, ln, content := m[1], m[2], m[3]
		// context line uses '-' separator: keep only if file already grouped
		if strings.Contains(l[:len(f)+len(ln)+1], "-") && !strings.HasPrefix(l, f+":") {
			continue
		}
		g := groups[f]
		if g == nil {
			g = &fileGroup{file: f}
			groups[f] = g
			order = append(order, f)
		}
		g.total++
		g.lines = append(g.lines, fmt.Sprintf("  %s: %s", ln, compactGrepLine(content)))
	}
	if len(order) == 0 {
		return strings.Join(capLines(lines, 60), "\n")
	}
	var b strings.Builder
	omittedFiles := []string{}
	omittedMatches := 0
	truncated := false
	for _, f := range order {
		g := groups[f]
		header := fmt.Sprintf("%s (%d matches)", g.file, g.total)
		if truncated || b.Len()+len(header)+1 > grepInlineBudget {
			truncated = true
			omittedFiles = append(omittedFiles, fmt.Sprintf("%s(%d)", g.file, g.total))
			omittedMatches += g.total
			continue
		}
		b.WriteString(header)
		b.WriteByte('\n')
		fileOmitted := 0
		for _, ln := range g.lines {
			if b.Len()+len(ln)+1 > grepInlineBudget {
				truncated = true
				fileOmitted++
				continue
			}
			b.WriteString(ln)
			b.WriteByte('\n')
		}
		if fileOmitted > 0 {
			fmt.Fprintf(&b, "  ... (+%d more matches omitted)\n", fileOmitted)
			omittedMatches += fileOmitted
		}
	}
	if omittedMatches > 0 || len(omittedFiles) > 0 {
		fmt.Fprintf(&b, "... (%d files / %d matches omitted; use tokensave recall for full output)\n", len(omittedFiles), omittedMatches)
		if len(omittedFiles) > 0 {
			list := strings.Join(omittedFiles, ", ")
			if len(list) > 400 {
				list = truncateRunes(list, 400)
			}
			fmt.Fprintf(&b, "omitted: %s\n", list)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---------- ls ----------

func lsFilter(raw string) string {
	lines := splitLines(raw)
	if len(lines) == 0 {
		return ""
	}
	// long listing: keep but cap
	if strings.HasPrefix(lines[0], "total ") || (len(lines[0]) > 0 && strings.Contains("dl-bcps", string(lines[0][0])) && len(lines[0]) > 20) {
		out := lines
		if len(out) > 60 {
			out = append(out[:55], fmt.Sprintf("... (%d lines omitted)", len(out)-55))
		}
		return strings.Join(out, "\n")
	}
	var names []string
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		names = append(names, t)
	}
	if len(names) > 60 {
		more := len(names) - 60
		names = append(names[:60], fmt.Sprintf("... (+%d more)", more))
	}
	return strings.Join(names, " ")
}

// ---------- cargo / python / js ----------

var cargoNoiseRe = regexp.MustCompile(`^\s*(?:Compiling|Checking|Downloading|Downloaded|Updating|Adding|Blocking|Locking|Fresh|Finished|Doc-tests|Running|Packaging|Uploading|Building)\b`)

func cargoFilter(raw string) string {
	var out []string
	keepDetail := false
	for _, l := range splitLines(raw) {
		t := strings.TrimSpace(l)
		if strings.Contains(t, "test result:") {
			out = append(out, t)
			keepDetail = false
			continue
		}
		if strings.HasPrefix(t, "failures:") || strings.HasPrefix(t, "---- ") || (strings.HasPrefix(t, "error") || strings.HasPrefix(t, "warning")) {
			keepDetail = true
		}
		if cargoNoiseRe.MatchString(t) && !strings.Contains(t, "Running") {
			continue
		}
		if keepDetail || strings.HasPrefix(t, "error") || strings.HasPrefix(t, "warning") || strings.HasPrefix(t, "FAILED") || strings.HasPrefix(t, "test ") || t == "" {
			if strings.HasPrefix(t, "test ") && strings.HasSuffix(t, "... ok") {
				continue
			}
			out = append(out, truncateRunes(t, 220))
		} else if strings.Contains(t, "error") || strings.Contains(t, "FAILED") {
			out = append(out, truncateRunes(t, 220))
		}
	}
	if len(out) == 0 {
		return "ok (no errors)"
	}
	return strings.Join(capLines(out, 100), "\n")
}

var pytestKeepRe = regexp.MustCompile(`^(?:FAILED|ERROR|E\s{2,}|_{3,}|=+.*(?:failed|passed|error|skipped).*|.*\b(?:AssertionError|Error|Exception)\b)`)

func pytestFilter(raw string) string {
	var out []string
	for _, l := range splitLines(raw) {
		if pytestKeepRe.MatchString(strings.TrimSpace(l)) || strings.HasPrefix(l, "E ") || strings.HasPrefix(l, "> ") {
			out = append(out, truncateRunes(l, 220))
		}
	}
	if len(out) == 0 {
		return "pytest: ok"
	}
	return strings.Join(capLines(out, 80), "\n")
}

var jsTestKeepRe = regexp.MustCompile(`(?:FAIL|✕|✗|✘|●|Error:|error:|Expected|Received|Tests:|Test Suites:|Snapshots:|Time:|failed|passed|AssertionError|Cannot find|FAILED)`)
var jsTestDropRe = regexp.MustCompile(`^(?:PASS|✓|√|ok\b)|^\s*$`)

func jsTestFilter(raw string) string {
	var out []string
	for _, l := range splitLines(raw) {
		t := strings.TrimSpace(l)
		if t == "" || jsTestDropRe.MatchString(t) {
			continue
		}
		if jsTestKeepRe.MatchString(t) || strings.HasPrefix(t, "at ") {
			out = append(out, truncateRunes(t, 220))
		}
	}
	if len(out) == 0 {
		return "js test: ok"
	}
	return strings.Join(capLines(out, 70), "\n")
}

var tscErrRe = regexp.MustCompile(`error TS\d+|:\d+:\d+ - error`)

func tscFilter(raw string) string {
	var out []string
	for _, l := range splitLines(raw) {
		if tscErrRe.MatchString(l) {
			out = append(out, truncateRunes(strings.TrimSpace(l), 220))
		}
	}
	if len(out) == 0 {
		if strings.TrimSpace(raw) == "" {
			return "tsc: ok (0 errors)"
		}
		return strings.Join(capLines(splitLines(raw), 40), "\n")
	}
	if len(out) > 60 {
		out = capLines(out, 60)
	}
	return strings.Join(out, "\n")
}

var lintIssueRe = regexp.MustCompile(`:\d+:\d*:?\s|error|warning|Error|Warning|✖|problem|Problem`)

func lintFilter(raw string) string {
	var out []string
	for _, l := range splitLines(raw) {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if lintIssueRe.MatchString(t) {
			out = append(out, truncateRunes(t, 220))
		}
	}
	if len(out) == 0 {
		return "lint: ok"
	}
	return strings.Join(capLines(out, 60), "\n")
}

var dockerNoiseRe = regexp.MustCompile(`(?:^|[#\s])(?:[0-9.]+ ?(?:MB|GB|kB|KB))|extracting|Downloading|Waiting|Pull complete|Already exists|sha256:|^\s*$|^#[0-9]+ (?:sha256|extracting|naming|exporting|writing|load|sending|done)`)
var dockerKeepRe = regexp.MustCompile(`ERROR|error|failed|FAIL|WARN|warning|Successfully|Started|Created|Exited|healthy|unhealthy|Step \d+/\d+`)

func dockerFilter(raw string) string {
	var out []string
	for _, l := range splitLines(raw) {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if dockerKeepRe.MatchString(t) && !strings.Contains(t, "sha256:") {
			out = append(out, truncateRunes(t, 220))
		} else if strings.HasPrefix(t, "#") && dockerNoiseRe.MatchString(t) {
			continue
		}
	}
	if len(out) == 0 {
		return "docker: done"
	}
	return strings.Join(capLines(out, 50), "\n")
}

var curlVerboseRe = regexp.MustCompile(`^(?:\*|<|>)\s`)

func curlFilter(raw string) string {
	var out []string
	for _, l := range splitLines(raw) {
		if curlVerboseRe.MatchString(l) {
			continue
		}
		out = append(out, l)
	}
	if len(out) > 120 {
		out = capLines(out, 120)
	}
	return strings.Join(out, "\n")
}
