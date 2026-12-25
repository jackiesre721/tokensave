// Package filter implements command-output compression.
// The TOML rules under rules/ are ported from rtk (Apache-2.0, see THIRD_PARTY_LICENSES_rtk.txt);
// builtin Go filters cover commands that rtk implements in Rust.
package filter

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

//go:embed rules/*.toml
var ruleFS embed.FS

type ReplaceRule struct {
	Pattern     string `toml:"pattern"`
	Replacement string `toml:"replacement"`
}

type MatchOutputRule struct {
	Pattern string `toml:"pattern"`
	Message string `toml:"message"`
	Unless  string `toml:"unless"`
}

type rawFilter struct {
	Description        string            `toml:"description"`
	MatchCommand       string            `toml:"match_command"`
	ExcludeCommand     string            `toml:"exclude_command"`
	StripANSI          bool              `toml:"strip_ansi"`
	Replace            []ReplaceRule     `toml:"replace"`
	MatchOutput        []MatchOutputRule `toml:"match_output"`
	StripLinesMatching []string          `toml:"strip_lines_matching"`
	KeepLinesMatching  []string          `toml:"keep_lines_matching"`
	TruncateLinesAt    *int              `toml:"truncate_lines_at"`
	HeadLines          *int              `toml:"head_lines"`
	TailLines          *int              `toml:"tail_lines"`
	MaxLines           *int              `toml:"max_lines"`
	OnEmpty            string            `toml:"on_empty"`
	FilterStderr       bool              `toml:"filter_stderr"`
}

type rawFile struct {
	Filters map[string]rawFilter `toml:"filters"`
}

type compiledTOML struct {
	name        string
	description string
	match       *regexp.Regexp
	exclude     *regexp.Regexp
	stripANSI   bool
	replace     []compiledReplace
	matchOut    []compiledMatchOut
	strip       []*regexp.Regexp
	keep        []*regexp.Regexp
	truncAt     int
	head        int
	tail        int
	max         int
	onEmpty     string
}

type compiledReplace struct {
	re   *regexp.Regexp
	repl string
}

type compiledMatchOut struct {
	re      *regexp.Regexp
	unless  *regexp.Regexp
	message string
}

// Filter is a named output compressor.
type Filter struct {
	Name        string
	Description string
	Match       func(cmd string) bool
	Apply       func(raw string) string
	// FilterStderr indicates the filter wants stderr merged into stdout (TOML filter_stderr).
	FilterStderr bool
}

var (
	loadOnce sync.Once
	tomlList []*compiledTOML
	builtins []*Filter
)

func load() {
	loadOnce.Do(func() {
		entries, err := ruleFS.ReadDir("rules")
		if err == nil {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".toml") {
					names = append(names, e.Name())
				}
			}
			sort.Strings(names)
			for _, n := range names {
				data, err := ruleFS.ReadFile(filepath.Join("rules", n))
				if err != nil {
					continue
				}
				var rf rawFile
				if _, err := toml.Decode(string(data), &rf); err != nil {
					continue
				}
				fnames := make([]string, 0, len(rf.Filters))
				for k := range rf.Filters {
					fnames = append(fnames, k)
				}
				sort.Strings(fnames)
				for _, k := range fnames {
					raw := rf.Filters[k]
					c, err := compile(k, raw)
					if err != nil {
						continue
					}
					tomlList = append(tomlList, c)
				}
			}
		}
		builtins = buildBuiltins()
	})
}

func compile(name string, r rawFilter) (*compiledTOML, error) {
	c := &compiledTOML{name: name, description: r.Description, stripANSI: r.StripANSI, onEmpty: r.OnEmpty}
	var err error
	c.match, err = regexp.Compile(r.MatchCommand)
	if err != nil {
		return nil, err
	}
	if r.ExcludeCommand != "" {
		if c.exclude, err = regexp.Compile(r.ExcludeCommand); err != nil {
			return nil, err
		}
	}
	for _, rr := range r.Replace {
		re, err := regexp.Compile(rr.Pattern)
		if err != nil {
			return nil, err
		}
		// rtk (Rust regex) uses $1 / ${1}; Go uses the same syntax.
		c.replace = append(c.replace, compiledReplace{re: re, repl: rr.Replacement})
	}
	for _, mo := range r.MatchOutput {
		re, err := regexp.Compile(mo.Pattern)
		if err != nil {
			return nil, err
		}
		cm := compiledMatchOut{re: re, message: mo.Message}
		if mo.Unless != "" {
			if cm.unless, err = regexp.Compile(mo.Unless); err != nil {
				return nil, err
			}
		}
		c.matchOut = append(c.matchOut, cm)
	}
	for _, p := range r.StripLinesMatching {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		c.strip = append(c.strip, re)
	}
	for _, p := range r.KeepLinesMatching {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, err
		}
		c.keep = append(c.keep, re)
	}
	if r.TruncateLinesAt != nil {
		c.truncAt = *r.TruncateLinesAt
	}
	if r.HeadLines != nil {
		c.head = *r.HeadLines
	}
	if r.TailLines != nil {
		c.tail = *r.TailLines
	}
	if r.MaxLines != nil {
		c.max = *r.MaxLines
	}
	return c, nil
}

func (c *compiledTOML) apply(raw string) string {
	lines := strings.Split(raw, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r")
	}
	if c.stripANSI {
		for i := range lines {
			lines[i] = StripANSI(lines[i])
		}
	}
	for i := range lines {
		for _, rr := range c.replace {
			lines[i] = rr.re.ReplaceAllString(lines[i], rr.repl)
		}
	}
	if len(c.matchOut) > 0 {
		blob := strings.Join(lines, "\n")
		for _, mo := range c.matchOut {
			if mo.re.MatchString(blob) {
				if mo.unless != nil && mo.unless.MatchString(blob) {
					continue
				}
				return mo.message
			}
		}
	}
	if len(c.strip) > 0 {
		out := lines[:0]
		for _, l := range lines {
			drop := false
			for _, re := range c.strip {
				if re.MatchString(l) {
					drop = true
					break
				}
			}
			if !drop {
				out = append(out, l)
			}
		}
		lines = out
	} else if len(c.keep) > 0 {
		out := lines[:0]
		for _, l := range lines {
			for _, re := range c.keep {
				if re.MatchString(l) {
					out = append(out, l)
					break
				}
			}
		}
		lines = out
	}
	if c.truncAt > 0 {
		for i, l := range lines {
			if utf8.RuneCountInString(l) > c.truncAt {
				lines[i] = truncateRunes(l, c.truncAt)
			}
		}
	}
	total := len(lines)
	if c.head > 0 && c.tail > 0 && total > c.head+c.tail {
		out := append([]string{}, lines[:c.head]...)
		out = append(out, fmt.Sprintf("... (%d lines omitted)", total-c.head-c.tail))
		out = append(out, lines[total-c.tail:]...)
		lines = out
	} else if c.head > 0 && total > c.head {
		lines = append(append([]string{}, lines[:c.head]...), fmt.Sprintf("... (%d lines omitted)", total-c.head))
	} else if c.tail > 0 && total > c.tail {
		omitted := total - c.tail
		lines = append([]string{fmt.Sprintf("... (%d lines omitted)", omitted)}, lines[omitted:]...)
	}
	if c.max > 0 && len(lines) > c.max {
		dropped := len(lines) - c.max
		lines = append(append([]string{}, lines[:c.max]...), fmt.Sprintf("... (%d lines truncated)", dropped))
	}
	res := strings.Join(lines, "\n")
	if strings.TrimSpace(res) == "" && c.onEmpty != "" {
		return c.onEmpty
	}
	return res
}

// Lookup returns the first filter matching cmd (builtins first, then TOML rules).
func Lookup(cmd string) *Filter {
	load()
	norm := NormalizeCommand(cmd)
	if norm == "" {
		return nil
	}
	for _, b := range builtins {
		if b.Match(norm) {
			return b
		}
	}
	for _, c := range tomlList {
		if c.exclude != nil && c.exclude.MatchString(norm) {
			continue
		}
		if c.match.MatchString(norm) {
			cc := c
			name := cc.name
			return &Filter{
				Name:        name,
				Description: cc.description,
				Match:       func(string) bool { return true },
				Apply:       cc.apply,
			}
		}
	}
	return nil
}

// ByName returns the filter registered under name (builtin or TOML), or nil.
func ByName(name string) *Filter {
	load()
	for _, b := range builtins {
		if b.Name == name {
			return b
		}
	}
	for _, c := range tomlList {
		if c.name == name {
			cc := c
			return &Filter{
				Name:        cc.name,
				Description: cc.description,
				Match:       func(string) bool { return true },
				Apply:       cc.apply,
			}
		}
	}
	return nil
}

// NormalizeCommand strips leading env assignments and common wrappers (sudo, env, time)
// so matching sees the real command.
func NormalizeCommand(cmd string) string {
	s := strings.TrimSpace(cmd)
	for {
		// leading VAR=VAL
		i := strings.IndexAny(s, " \t")
		if i > 0 && isEnvAssign(s[:i]) {
			s = strings.TrimSpace(s[i+1:])
			continue
		}
		if strings.HasPrefix(s, "sudo ") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "sudo "))
			continue
		}
		if strings.HasPrefix(s, "time ") {
			s = strings.TrimSpace(strings.TrimPrefix(s, "time "))
			continue
		}
		break
	}
	return s
}

func isEnvAssign(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i, r := range tok[:eq] {
		if i == 0 {
			if !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
				return false
			}
		} else if !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// ANSI regexp: CSI sequences, OSC sequences and single-char escapes.
var ansiRe = regexp.MustCompile("\x1b(?:\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[@-Z\\\\-_])")

func StripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

// CleanOutput applies lossless cleanup to command/tool output: ANSI stripping,
// JSON compaction (pretty-printed JSON is equivalent to its compact form),
// newline normalization, trailing-whitespace removal and collapsing runs of
// blank lines. It never drops non-whitespace content.
func CleanOutput(s string) string {
	if s == "" {
		return s
	}
	out := StripANSI(s)
	if strings.ContainsAny(out, "\r") {
		out = strings.ReplaceAll(out, "\r\n", "\n")
		out = strings.ReplaceAll(out, "\r", "\n")
	}
	// Pretty-printed JSON: compact without changing any key/value.
	trimmed := strings.TrimSpace(out)
	if len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[') {
		var buf bytes.Buffer
		if json.Compact(&buf, []byte(trimmed)) == nil && buf.Len() < len(out) {
			out = buf.String()
			if strings.HasSuffix(trimmed, "\n") {
				out += "\n"
			}
		}
	}
	lines := strings.Split(out, "\n")
	res := make([]string, 0, len(lines))
	blank := 0
	for _, l := range lines {
		l = strings.TrimRight(l, " \t")
		if l == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		res = append(res, l)
	}
	cleaned := strings.Join(res, "\n")
	if len(cleaned) == 0 {
		return out
	}
	return cleaned
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max]) + "…"
}

// Names lists loaded filter names (useful for diagnostics).
func Names() []string {
	load()
	var out []string
	for _, b := range builtins {
		out = append(out, b.Name)
	}
	for _, t := range tomlList {
		out = append(out, t.name)
	}
	return out
}
