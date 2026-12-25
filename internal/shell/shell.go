// Package shell rewrites shell commands so that recognized commands are run
// through tokensave for filtering.
package shell

import (
	"strings"

	"tokensave/internal/filter"
)

// SplitChain splits a command line on top-level &&, || and ; separators while
// respecting single quotes, double quotes and backslash escapes. The returned
// ops slice has len(segs)-1 entries.
func SplitChain(cmd string) (segs []string, ops []string) {
	var cur strings.Builder
	inS, inD, esc := false, false, false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			continue
		}
		if c == '\\' && !inS {
			cur.WriteByte(c)
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			cur.WriteByte(c)
			continue
		}
		if !inS && !inD {
			if c == ';' {
				segs = append(segs, strings.TrimSpace(cur.String()))
				ops = append(ops, ";")
				cur.Reset()
				continue
			}
			if (c == '&' || c == '|') && i+1 < len(cmd) && cmd[i+1] == c {
				segs = append(segs, strings.TrimSpace(cur.String()))
				ops = append(ops, cmd[i:i+2])
				cur.Reset()
				i++
				continue
			}
		}
		cur.WriteByte(c)
	}
	segs = append(segs, strings.TrimSpace(cur.String()))
	return segs, ops
}

// SplitFirstWord returns the first whitespace-delimited word and the rest.
func SplitFirstWord(s string) (string, string) {
	s = strings.TrimLeft(s, " \t")
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimLeft(s[i:], " \t")
}

// hasPipesOrRedirects reports whether a single command contains pipeline or
// redirection operators outside quotes.
func hasPipesOrRedirects(cmd string) bool {
	inS, inD, esc := false, false, false
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if esc {
			esc = false
			continue
		}
		if c == '\\' && !inS {
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			continue
		}
		if inS || inD {
			continue
		}
		switch c {
		case '|', '>', '<', '`', '$', '(', ')':
			return true
		case '&':
			if i+1 < len(cmd) && cmd[i+1] == '&' {
				return true
			}
		}
	}
	return false
}

// QuoteSingle quotes a string for POSIX shells using single quotes.
func QuoteSingle(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// prefixSplit separates harmless command prefixes (env assignments, sudo,
// time, command, exec, nohup, nice, env) from the actual command. It returns
// the prefix (with trailing space) and the core command.
func prefixSplit(cmd string) (prefix, core string) {
	rest := strings.TrimLeft(cmd, " \t")
	var pre strings.Builder
	for {
		w, after := SplitFirstWord(rest)
		if w == "" {
			return pre.String(), rest
		}
		// assignment
		if eq := strings.IndexByte(w, '='); eq > 0 && isIdent(w[:eq]) {
			pre.WriteString(w)
			pre.WriteByte(' ')
			rest = after
			continue
		}
		if w == "sudo" || w == "time" || w == "command" || w == "exec" || w == "nohup" || w == "nice" || w == "env" || w == "builtin" {
			pre.WriteString(w)
			pre.WriteByte(' ')
			rest = after
			// skip sudo flags
			if w == "sudo" {
				for strings.HasPrefix(rest, "-") {
					fw, after2 := SplitFirstWord(rest)
					pre.WriteString(fw)
					pre.WriteByte(' ')
					rest = after2
				}
			}
			continue
		}
		return pre.String(), rest
	}
}

func isIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// Rewrite rewrites a shell command line by wrapping recognized simple commands
// with `tokensave run '<cmd>'`. It returns the (possibly unchanged) command and
// whether a rewrite happened.
func Rewrite(cmd string) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" {
		return cmd, false
	}
	// already wrapped
	first, _ := SplitFirstWord(stripPrefixOnly(trimmed))
	base := first
	if i := strings.LastIndexByte(first, '/'); i >= 0 {
		base = first[i+1:]
	}
	if base == "tokensave" || base == "rtk" || base == "ts" {
		return cmd, false
	}
	if !strings.ContainsAny(trimmed, ";|&`\n") {
		if wrapped, ok := rewriteSingle(trimmed); ok {
			return wrapped, true
		}
		return cmd, false
	}
	segs, ops := SplitChain(trimmed)
	changed := false
	for i, s := range segs {
		if s == "" {
			continue
		}
		if w, ok := rewriteSingle(s); ok {
			segs[i] = w
			changed = true
		}
	}
	if !changed {
		return cmd, false
	}
	var b strings.Builder
	for i, s := range segs {
		if i > 0 {
			b.WriteString(" ")
			b.WriteString(ops[i-1])
			b.WriteString(" ")
		}
		b.WriteString(s)
	}
	return b.String(), true
}

func stripPrefixOnly(cmd string) string {
	_, core := prefixSplit(cmd)
	return core
}

func rewriteSingle(seg string) (string, bool) {
	if hasPipesOrRedirects(seg) {
		return seg, false
	}
	pre, core := prefixSplit(seg)
	if core == "" {
		return seg, false
	}
	// If the core itself still has chain separators (e.g. nested), skip.
	if strings.ContainsAny(core, ";|&\n") {
		return seg, false
	}
	fw, _ := SplitFirstWord(core)
	if strings.Contains(fw, "/") || strings.ContainsAny(fw, "='\"") {
		return seg, false
	}
	if filter.Lookup(core) == nil {
		return seg, false
	}
	return pre + "tokensave run " + QuoteSingle(core), true
}
