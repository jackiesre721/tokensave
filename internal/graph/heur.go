package graph

import (
	"regexp"
	"strings"
)

var jsKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true,
	"function": true, "typeof": true, "await": true, "new": true, "delete": true, "void": true,
	"throw": true, "super": true, "import": true, "constructor": true, "else": true, "do": true,
	"try": true, "finally": true, "case": true, "yield": true, "in": true, "of": true, "with": true,
	"this": true, "setTimeout": false, "require": true,
}

var (
	reJSClass     = regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:abstract\s+)?class\s+([A-Za-z_$][\w$]*)(?:\s*<[^>]*>)?(?:\s+extends\s+([A-Za-z_$][\w$.]*))?(?:\s+implements\s+([\w$.,\s]+))?`)
	reJSInterface = regexp.MustCompile(`^\s*(?:export\s+)?interface\s+([A-Za-z_$][\w$]*)(?:\s*<[^>]*>)?(?:\s+extends\s+([\w$.,\s]+))?`)
	reJSTypeAlias = regexp.MustCompile(`^\s*(?:export\s+)?type\s+([A-Za-z_$][\w$]*)(?:\s*<[^>]*>)?\s*=`)
	reJSEnum      = regexp.MustCompile(`^\s*(?:export\s+)?(?:const\s+)?enum\s+([A-Za-z_$][\w$]*)`)
	reJSFunc      = regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)\s*(?:<[^>]*>)?\s*\(`)
	reJSArrow     = regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=\s*(?:async\s+)?(?:\([^)]*\)|[A-Za-z_$][\w$]*)\s*(?::[^=]+)?=>`)
	reJSVar       = regexp.MustCompile(`^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*(?::[^=]+)?=`)
	reJSMethod    = regexp.MustCompile(`^\s*(?:public\s+|private\s+|protected\s+|static\s+|async\s+|readonly\s+|override\s+|declare\s+|abstract\s+|get\s+|set\s+)*([A-Za-z_$][\w$]*)\s*(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^={;]+)?\s*\{`)
	reJSCall      = regexp.MustCompile(`([A-Za-z_$][\w$]*(?:\.[A-Za-z_$][\w$]*)*)\s*\(`)
	reJSImport    = regexp.MustCompile(`(?:import\s+(?:[^'"]*?\s+from\s+)?|require\(\s*|import\(\s*)['"]([^'"]+)['"]`)
)

// cleanJSLines blanks out string literals and comments while preserving line
// structure and character offsets.
func cleanJSLines(lines []string) []string {
	out := make([]string, len(lines))
	inBlock := false
	inTemplate := false
	for li, line := range lines {
		b := []byte(line)
		var sb strings.Builder
		i := 0
		quote := byte(0)
		for i < len(b) {
			c := b[i]
			if inBlock {
				if c == '*' && i+1 < len(b) && b[i+1] == '/' {
					inBlock = false
					sb.WriteString("  ")
					i += 2
					continue
				}
				sb.WriteByte(' ')
				i++
				continue
			}
			if quote != 0 {
				if c == '\\' && i+1 < len(b) {
					sb.WriteString("  ")
					i += 2
					continue
				}
				if c == quote {
					quote = 0
					sb.WriteByte(c)
					i++
					continue
				}
				sb.WriteByte(' ')
				i++
				continue
			}
			if c == '/' && i+1 < len(b) && b[i+1] == '/' {
				sb.WriteString(strings.Repeat(" ", len(b)-i))
				break
			}
			if c == '/' && i+1 < len(b) && b[i+1] == '*' {
				inBlock = true
				sb.WriteString("  ")
				i += 2
				continue
			}
			if c == '\'' || c == '"' || c == '`' {
				quote = c
				sb.WriteByte(c)
				i++
				continue
			}
			sb.WriteByte(c)
			i++
		}
		out[li] = sb.String()
	}
	_ = inTemplate
	return out
}

func blockEnd(cleaned []string, depthEnd []int, i int) int {
	if !strings.Contains(cleaned[i], "{") && !strings.Contains(cleaned[i], ":") {
		return i
	}
	if !strings.Contains(cleaned[i], "{") {
		return i
	}
	d0 := 0
	// depth before line i
	d0 = depthAtStart(cleaned, i)
	for j := i; j < len(cleaned); j++ {
		if depthEnd[j] <= d0 {
			return j
		}
	}
	return len(cleaned) - 1
}

func depthAtStart(cleaned []string, idx int) int {
	d := 0
	for i := 0; i < idx; i++ {
		d += strings.Count(cleaned[i], "{") - strings.Count(cleaned[i], "}")
		if d < 0 {
			d = 0
		}
	}
	return d
}

// ParseTSJS parses TypeScript/JavaScript heuristically.
func ParseTSJS(path, src, lang string) *ParsedFile {
	pf := &ParsedFile{Path: path, Language: lang}
	lines := splitLinesKeep(src)
	cleaned := cleanJSLines(lines)
	n := len(lines)
	depthEnd := make([]int, n)
	{
		d := 0
		for i, l := range cleaned {
			d += strings.Count(l, "{") - strings.Count(l, "}")
			if d < 0 {
				d = 0
			}
			depthEnd[i] = d
		}
	}
	// parent relation for contains edges between class and method
	type classScope struct {
		id         string
		start, end int
		bodyDepth  int
		name       string
	}
	var classes []classScope
	seen := map[string]bool{}
	add := func(nd Node) Node {
		if !seen[nd.ID] {
			seen[nd.ID] = true
			pf.Nodes = append(pf.Nodes, nd)
		}
		return nd
	}
	addExtends := func(id, line string, ln int, exprs string) {
		for _, e := range strings.Split(exprs, ",") {
			e = strings.TrimSpace(e)
			e = strings.SplitN(e, "<", 2)[0]
			if i := strings.LastIndexByte(e, '.'); i >= 0 {
				e = e[i+1:]
			}
			if e != "" && regexp.MustCompile(`^[A-Za-z_$][\w$]*$`).MatchString(e) {
				pf.Edges = append(pf.Edges, Edge{Source: id, Kind: EdgeExtends, Line: ln, FilePath: path, TargetName: e})
			}
		}
	}

	for i := 0; i < n; i++ {
		line := lines[i]
		cl := cleaned[i]
		if strings.TrimSpace(cl) == "" {
			continue
		}
		if m := reJSClass.FindStringSubmatch(line); m != nil {
			name := m[1]
			d0 := depthAtStart(cleaned, i)
			end := blockEnd(cleaned, depthEnd, i)
			bodyDepth := d0 + 1
			if !strings.Contains(cl, "{") {
				// `class X extends Y` then brace on next line
				for j := i + 1; j < n && j < i+3; j++ {
					if strings.Contains(cleaned[j], "{") {
						end = blockEnd(cleaned, depthEnd, j)
						break
					}
				}
			}
			id := NodeID(path, KindClass, name)
			doc := jsDocAbove(lines, i)
			add(Node{ID: id, Kind: KindClass, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(cleanSig(line), 160), Docstring: doc, IsExported: isJSExported(line)})
			if m[2] != "" {
				addExtends(id, line, i+1, m[2])
			}
			if m[3] != "" {
				for _, im := range strings.Split(m[3], ",") {
					im = strings.TrimSpace(im)
					if im != "" {
						pf.Edges = append(pf.Edges, Edge{Source: id, Kind: EdgeImplements, Line: i + 1, FilePath: path, TargetName: im})
					}
				}
			}
			classes = append(classes, classScope{id: id, start: i, end: end, bodyDepth: bodyDepth, name: name})
			// methods directly in class body
			for j := i + 1; j < end; j++ {
				if depthAtStart(cleaned, j) != bodyDepth {
					continue
				}
				mc := reJSMethod.FindStringSubmatch(cleaned[j])
				if mc == nil || jsKeywords[mc[1]] {
					continue
				}
				mname := mc[1]
				mend := blockEnd(cleaned, depthEnd, j)
				// skip single-line calls/ifs: a method must have `{` as last non-space char or return type
				trimmed := strings.TrimSpace(cleaned[j])
				if !strings.HasSuffix(trimmed, "{") {
					continue
				}
				qn := name + "." + mname
				mid := NodeID(path, KindMethod, qn)
				add(Node{ID: mid, Kind: KindMethod, Name: mname, QualifiedName: qn, FilePath: path, Language: lang,
					StartLine: j + 1, EndLine: mend + 1, Signature: trunc(cleanSig(lines[j]), 180), Docstring: jsDocAbove(lines, j),
					IsExported: isJSExported(line)})
				pf.Edges = append(pf.Edges, Edge{Source: id, Target: mid, Kind: EdgeContains, Line: j + 1, FilePath: path, TargetName: mname})
			}
			i = end
			continue
		}
		if m := reJSInterface.FindStringSubmatch(line); m != nil {
			name := m[1]
			d0 := depthAtStart(cleaned, i)
			end := blockEnd(cleaned, depthEnd, i)
			id := NodeID(path, KindInterface, name)
			add(Node{ID: id, Kind: KindInterface, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(cleanSig(line), 160), Docstring: jsDocAbove(lines, i), IsExported: isJSExported(line)})
			if m[2] != "" {
				addExtends(id, line, i+1, m[2])
			}
			_ = d0
			i = end
			continue
		}
		if m := reJSTypeAlias.FindStringSubmatch(line); m != nil {
			name := m[1]
			id := NodeID(path, KindTypeAlias, name)
			add(Node{ID: id, Kind: KindTypeAlias, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: i + 1, Signature: trunc(cleanSig(line), 160), Docstring: jsDocAbove(lines, i), IsExported: isJSExported(line)})
			continue
		}
		if m := reJSEnum.FindStringSubmatch(line); m != nil {
			name := m[1]
			d0 := depthAtStart(cleaned, i)
			end := blockEnd(cleaned, depthEnd, i)
			id := NodeID(path, KindEnum, name)
			add(Node{ID: id, Kind: KindEnum, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(cleanSig(line), 160), Docstring: jsDocAbove(lines, i), IsExported: isJSExported(line)})
			_ = d0
			i = end
			continue
		}
		if m := reJSFunc.FindStringSubmatch(line); m != nil {
			name := m[1]
			d0 := depthAtStart(cleaned, i)
			end := blockEnd(cleaned, depthEnd, i)
			id := NodeID(path, KindFunction, name)
			add(Node{ID: id, Kind: KindFunction, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(sigHeader(cleaned, lines, i, end), 180), Docstring: jsDocAbove(lines, i), IsExported: isJSExported(line)})
			_ = d0
			i = end
			continue
		}
		if m := reJSArrow.FindStringSubmatch(line); m != nil {
			name := m[1]
			end := i
			if strings.Contains(cleaned[i], "{") {
				end = blockEnd(cleaned, depthEnd, i)
			}
			id := NodeID(path, KindFunction, name)
			add(Node{ID: id, Kind: KindFunction, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(cleanSig(line), 180), Docstring: jsDocAbove(lines, i), IsExported: isJSExported(line)})
			if end > i {
				i = end
			}
			continue
		}
		if m := reJSVar.FindStringSubmatch(line); m != nil {
			name := m[1]
			kind := KindVariable
			if strings.HasPrefix(strings.TrimSpace(line), "const ") || strings.HasPrefix(strings.TrimSpace(line), "export const ") {
				kind = KindConstant
			}
			id := NodeID(path, kind, name)
			add(Node{ID: id, Kind: kind, Name: name, QualifiedName: name, FilePath: path, Language: lang,
				StartLine: i + 1, EndLine: i + 1, Signature: trunc(cleanSig(line), 140), Docstring: jsDocAbove(lines, i), IsExported: isJSExported(line)})
			continue
		}
	}
	_ = classes

	// imports
	for i, line := range lines {
		for _, m := range reJSImport.FindAllStringSubmatch(line, -1) {
			pf.Edges = append(pf.Edges, Edge{Source: "", Kind: EdgeImports, Line: i + 1, FilePath: path, TargetName: m[1]})
		}
	}
	// calls: attribute to smallest enclosing non-file node
	pf.Edges = append(pf.Edges, collectCalls(pf.Nodes, cleaned, reJSCall, jsKeywords)...)
	buildFileNode(pf, n, "")
	return pf
}

// collectCalls scans lines for call expressions and attributes them to the
// innermost enclosing node (excluding the file node at index 0).
func collectCalls(nodes []Node, lines []string, re *regexp.Regexp, skip map[string]bool) []Edge {
	// sort candidates by span ascending to pick innermost
	fmtNodes := make([]Node, 0, len(nodes))
	for _, nd := range nodes {
		if nd.Kind == KindFile {
			continue
		}
		fmtNodes = append(fmtNodes, nd)
	}
	var out []Edge
	seen := map[string]bool{}
	for i, l := range lines {
		ln := i + 1
		for _, m := range re.FindAllStringSubmatch(l, -1) {
			name := m[1]
			if j := strings.LastIndexByte(name, '.'); j >= 0 {
				name = name[j+1:]
			}
			if name == "" || skip[name] {
				continue
			}
			var owner *Node
			for k := range fmtNodes {
				nd := &fmtNodes[k]
				if nd.StartLine <= ln && ln <= nd.EndLine {
					if owner == nil || (nd.EndLine-nd.StartLine) < (owner.EndLine-owner.StartLine) {
						owner = nd
					}
				}
			}
			if owner == nil {
				continue
			}
			key := owner.ID + "|" + name + "|" + itoa(ln)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Edge{Source: owner.ID, Kind: EdgeCalls, Line: ln, FilePath: owner.FilePath, TargetName: name})
		}
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func cleanSig(line string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(line)), " ")
}

func trunc(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func sigHeader(cleaned, raw []string, start, end int) string {
	s := strings.TrimSpace(raw[start])
	if strings.Contains(cleaned[start], "{") {
		if i := strings.IndexByte(s, '{'); i > 0 {
			s = s[:i]
		}
	}
	return cleanSig(s)
}

func isJSExported(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "export ")
}

func jsDocAbove(lines []string, idx int) string {
	// JSDoc /** ... */ immediately above
	j := idx - 1
	for j >= 0 && strings.TrimSpace(lines[j]) == "" {
		j--
	}
	if j < 0 {
		return ""
	}
	if strings.HasSuffix(strings.TrimSpace(lines[j]), "*/") {
		k := j
		for k >= 0 && !strings.Contains(lines[k], "/**") {
			k--
		}
		if k >= 0 {
			var parts []string
			for _, l := range lines[k : j+1] {
				t := strings.TrimSpace(l)
				t = strings.TrimPrefix(t, "/**")
				t = strings.TrimSuffix(t, "*/")
				t = strings.TrimPrefix(t, "*")
				t = strings.TrimSpace(t)
				if t != "" {
					parts = append(parts, t)
				}
			}
			return trunc(strings.Join(parts, " "), 300)
		}
	}
	// consecutive // comments above
	var parts []string
	for j >= 0 && strings.HasPrefix(strings.TrimSpace(lines[j]), "//") {
		parts = append([]string{strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[j]), "//"))}, parts...)
		j--
	}
	return trunc(strings.Join(parts, " "), 300)
}

// ---------- Python ----------

var (
	rePyClass = regexp.MustCompile(`^(\s*)class\s+([A-Za-z_]\w*)\s*(?:\(([^)]*)\))?\s*:`)
	rePyDef   = regexp.MustCompile(`^(\s*)(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(`)
	rePyVar   = regexp.MustCompile(`^([A-Za-z_]\w*)\s*(?::[^=]+)?=`)
	rePyCall  = regexp.MustCompile(`([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*)\s*\(`)
	rePyFrom  = regexp.MustCompile(`^\s*from\s+([\w.]+)\s+import\s+`)
	rePyImp   = regexp.MustCompile(`^\s*import\s+([\w.,\s]+)`)
)

var pySkip = map[string]bool{
	"if": true, "elif": true, "for": true, "while": true, "with": true, "return": true, "def": true,
	"class": true, "assert": true, "print": true, "yield": true, "lambda": true, "except": true,
	"raise": true, "not": true, "and": true, "or": true, "in": true, "is": true, "del": true,
	"await": true, "async": true, "import": true, "from": true, "pass": true, "len": true, "range": true,
	"str": true, "int": true, "float": true, "list": true, "dict": true, "set": true, "tuple": true,
	"bool": true, "open": true, "super": true, "type": true, "isinstance": true, "enumerate": true,
	"zip": true, "min": true, "max": true, "sum": true, "sorted": true, "any": true, "all": true,
}

func pyIndent(l string) int {
	n := 0
	for _, c := range l {
		if c == ' ' {
			n++
		} else if c == '\t' {
			n += 4
		} else {
			break
		}
	}
	return n
}

// ParsePython parses Python source heuristically via indentation.
func ParsePython(path, src string) *ParsedFile {
	pf := &ParsedFile{Path: path, Language: "python"}
	lines := splitLinesKeep(src)
	n := len(lines)
	if n > 0 && lines[n-1] == "" {
		n--
	}
	type scope struct {
		indent int
		kind   string
		name   string
		qn     string
		id     string
	}
	var stack []scope
	add := func(nd Node) string {
		pf.Nodes = append(pf.Nodes, nd)
		return nd.ID
	}
	findPyEnd := func(startIdx, indent int) int {
		last := startIdx
		for j := startIdx + 1; j < n; j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" || strings.HasPrefix(t, "#") {
				continue
			}
			if pyIndent(lines[j]) <= indent {
				break
			}
			last = j
		}
		return last
	}
	pyDoc := func(startIdx, endIdx int) string {
		for j := startIdx + 1; j <= endIdx && j < startIdx+4; j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" {
				continue
			}
			for _, q := range []string{`"""`, `'''`} {
				if strings.HasPrefix(t, q) {
					s := strings.TrimPrefix(t, q)
					if i := strings.Index(s, q); i >= 0 {
						return trunc(strings.TrimSpace(s[:i]), 300)
					}
					var parts []string
					parts = append(parts, strings.TrimSpace(s))
					for k := j + 1; k <= endIdx; k++ {
						tk := strings.TrimSpace(lines[k])
						if i := strings.Index(tk, q); i >= 0 {
							parts = append(parts, strings.TrimSpace(tk[:i]))
							return trunc(strings.TrimSpace(strings.Join(parts, " ")), 300)
						}
						parts = append(parts, tk)
					}
				}
			}
			if strings.HasPrefix(t, "r\"\"\"") || strings.HasPrefix(t, "f\"\"\"") {
				return ""
			}
			break
		}
		return ""
	}
	popTo := func(indent int) {
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
	}

	for i := 0; i < n; i++ {
		line := lines[i]
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		indent := pyIndent(line)
		if m := rePyFrom.FindStringSubmatch(line); m != nil {
			pf.Edges = append(pf.Edges, Edge{Source: "", Kind: EdgeImports, Line: i + 1, FilePath: path, TargetName: m[1]})
		} else if m := rePyImp.FindStringSubmatch(line); m != nil {
			for _, mod := range strings.Split(m[1], ",") {
				fs := strings.Fields(mod)
				if len(fs) == 0 {
					continue
				}
				mod = strings.TrimRight(fs[0], ",")
				if mod != "" {
					pf.Edges = append(pf.Edges, Edge{Source: "", Kind: EdgeImports, Line: i + 1, FilePath: path, TargetName: mod})
				}
			}
		}
		if m := rePyClass.FindStringSubmatch(line); m != nil {
			popTo(indent)
			name := m[2]
			parent := ""
			if len(stack) > 0 {
				parent = stack[len(stack)-1].qn
			}
			qn := name
			if parent != "" {
				qn = parent + "." + name
			}
			end := findPyEnd(i, indent)
			id := NodeID(path, KindClass, qn)
			add(Node{ID: id, Kind: KindClass, Name: name, QualifiedName: qn, FilePath: path, Language: "python",
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(cleanSig(line), 160), Docstring: pyDoc(i, end),
				IsExported: !strings.HasPrefix(name, "_")})
			if m[3] != "" {
				for _, b := range strings.Split(m[3], ",") {
					b = strings.TrimSpace(b)
					if idx := strings.IndexByte(b, '.'); idx > 0 {
						b = b[:idx]
					}
					if b != "" && b != "object" {
						pf.Edges = append(pf.Edges, Edge{Source: id, Kind: EdgeExtends, Line: i + 1, FilePath: path, TargetName: b})
					}
				}
			}
			stack = append(stack, scope{indent: indent, kind: KindClass, name: name, qn: qn, id: id})
			continue
		}
		if m := rePyDef.FindStringSubmatch(line); m != nil {
			popTo(indent)
			name := m[2]
			kind := KindFunction
			qn := name
			parentID := ""
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				qn = top.qn + "." + name
				if top.kind == KindClass {
					kind = KindMethod
					parentID = top.id
				}
			}
			end := findPyEnd(i, indent)
			// collect full signature lines
			sig := ""
			for k := i; k <= end && k < i+6; k++ {
				if k > i {
					sig += " " + strings.TrimSpace(lines[k])
				} else {
					sig = strings.TrimSpace(lines[k])
				}
				if strings.Contains(lines[k], "):") || strings.HasSuffix(strings.TrimSpace(lines[k]), ":") {
					break
				}
			}
			if idx := strings.Index(sig, ":"); idx > 0 && !strings.Contains(sig[:idx], ":") {
				sig = sig[:idx]
			}
			id := NodeID(path, kind, qn)
			add(Node{ID: id, Kind: kind, Name: name, QualifiedName: qn, FilePath: path, Language: "python",
				StartLine: i + 1, EndLine: end + 1, Signature: trunc(cleanSig(sig), 180), Docstring: pyDoc(i, end),
				IsExported: !strings.HasPrefix(name, "_")})
			if parentID != "" {
				pf.Edges = append(pf.Edges, Edge{Source: parentID, Target: id, Kind: EdgeContains, Line: i + 1, FilePath: path, TargetName: name})
			}
			stack = append(stack, scope{indent: indent, kind: kind, name: name, qn: qn, id: id})
			continue
		}
		// async def arrives here only if regex matched above (it does)
		if indent == 0 {
			if m := rePyVar.FindStringSubmatch(line); m != nil {
				name := m[1]
				kind := KindVariable
				if name == strings.ToUpper(name) && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZ_0123456789") == "" {
					kind = KindConstant
				}
				id := NodeID(path, kind, name)
				add(Node{ID: id, Kind: kind, Name: name, QualifiedName: name, FilePath: path, Language: "python",
					StartLine: i + 1, EndLine: i + 1, Signature: trunc(cleanSig(line), 140), IsExported: !strings.HasPrefix(name, "_")})
			}
		}
	}
	pf.Edges = append(pf.Edges, collectCalls(pf.Nodes, lines, rePyCall, pySkip)...)
	buildFileNode(pf, len(splitLinesKeep(src)), "")
	return pf
}
