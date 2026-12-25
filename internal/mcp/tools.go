package mcp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"tokensave/internal/acp"
	"tokensave/internal/app"
	"tokensave/internal/graph"
	"tokensave/internal/hooks"
	"tokensave/internal/index"
	"tokensave/internal/runner"
	"tokensave/internal/sandbox"
	"tokensave/internal/store"
)

// ---------- tool schemas ----------

func schemaObj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

var toolList = []map[string]any{
	{
		"name":        "ts_execute",
		"description": "Run a short code snippet (python, node, bash, ruby, php, perl, go) in a sandboxed child process and return exit code + output. Use this instead of dumping big computations/analysis into context: output is indexed and only the chunks most relevant to `intent` are shown inline; the full output remains searchable with ts_search({source}).",
		"inputSchema": schemaObj(map[string]any{
			"language":  prop("string", "python|node|bash|ruby|php|perl|go (default: detect from code)"),
			"code":      prop("string", "source code to run (stdin-based; for go a main.go is generated)"),
			"file":      prop("string", "read code from this file (relative to project root) instead of code"),
			"intent":    prop("string", "what you are looking for in the output; guides which chunks are shown"),
			"timeoutMs": prop("integer", "timeout in milliseconds (default 60000)"),
		}),
	},
	{
		"name":        "ts_batch",
		"description": "Run several shell commands in one call; each command's output is passed through tokensave filters and large outputs are indexed and summarized by intent, so only a small digest enters context.",
		"inputSchema": schemaObj(map[string]any{
			"commands": prop("array", "shell commands to run sequentially"),
		}, "commands"),
	},
	{
		"name":        "ts_index",
		"description": "Index a file, directory, URL or inline text content into searchable chunks (stored as source sN). Use before answering questions about large documents/logs/web pages or to make files retrievable with ts_search.",
		"inputSchema": schemaObj(map[string]any{
			"path":    prop("string", "file or directory path (relative to project root)"),
			"content": prop("string", "inline text content to index"),
			"url":     prop("string", "http(s) URL to fetch and index (html is stripped to text)"),
			"name":    prop("string", "label for inline content"),
		}),
	},
	{
		"name":        "ts_search",
		"description": "Search indexed sources and chunks (files, command outputs, web pages, ts_execute outputs) with hybrid FTS5 (porter + trigram + substring fallback) ranking. Returns small snippets, not whole files.",
		"inputSchema": schemaObj(map[string]any{
			"queries": prop("array", "search queries (or `query` string); multiple queries are fused with RRF"),
			"query":   prop("string", "single search query"),
			"source":  prop("string", "restrict to a source id, e.g. s3"),
			"scope":   prop("string", "session (default) or project"),
			"session": prop("string", "restrict to a session id"),
			"limit":   prop("integer", "max hits (default 8, max 30)"),
			"offset":  prop("integer", "pagination offset"),
			"sort":    prop("string", "relevance (default) or time"),
		}),
	},
	{
		"name":        "ts_resume",
		"description": "Recover session state after compaction: compact digest of recent commands, errors, indexed sources and decisions. Without seq returns the digest (bounded); with seq returns the full body of event #seq (including indexed chunk map).",
		"inputSchema": schemaObj(map[string]any{
			"session": prop("string", "session id (default: current)"),
			"seq":     prop("integer", "event seq to expand"),
			"limit":   prop("integer", "max events in digest (default 10)"),
		}),
	},
	{
		"name":        "ts_stats",
		"description": "Show token-savings stats (commands filtered, tokens saved, recalls, indexed sources/chunks, code graph status).",
		"inputSchema": schemaObj(map[string]any{}),
	},
	{
		"name":        "ts_purge",
		"description": "Delete stored events, indexed sources and (with scope=all) command history/recall data for the current session, the project, or everything.",
		"inputSchema": schemaObj(map[string]any{
			"scope":         prop("string", "session (default) | project | all"),
			"olderThanDays": prop("integer", "only delete rows older than N days"),
		}),
	},
	{
		"name":        "ts_explore",
		"description": "PRIMARY code tool (codegraph): explore the codebase for a query and return budgeted source code of the most relevant files/symbols with line ranges, plus relations (callers/callees) and other relevant files. Use this BEFORE reading files or grepping for any code question such as 'how does X work', 'where is Y implemented', 'what calls Z'. More token-efficient than reading whole files.",
		"inputSchema": schemaObj(map[string]any{
			"query":    prop("string", "natural language query or symbol names, e.g. 'user login flow', 'CreateOrder'"),
			"maxFiles": prop("integer", "max files whose source is shown (default 8, max 20)"),
		}, "query"),
	},
	{
		"name":        "ts_search_symbols",
		"description": "Search code graph symbols (functions, methods, classes, types, variables) by name/qualified name/signature with FTS ranking. Returns kind, qualified name, file:line, exported flag.",
		"inputSchema": schemaObj(map[string]any{
			"query": prop("string", "symbol name or keywords"),
			"kind":  prop("string", "filter kind: function|method|class|struct|interface|type_alias|enum|variable|constant|file"),
			"limit": prop("integer", "max results (default 10)"),
		}, "query"),
	},
	{
		"name":        "ts_callers",
		"description": "Find callers of a symbol (reverse call graph; includes extends/implements/references edges).",
		"inputSchema": schemaObj(map[string]any{
			"symbol": prop("string", "symbol name, qualified name, or node id"),
			"limit":  prop("integer", "max results (default 15)"),
		}, "symbol"),
	},
	{
		"name":        "ts_callees",
		"description": "Find what a symbol calls (forward call graph), with resolution of callees to definitions where possible.",
		"inputSchema": schemaObj(map[string]any{
			"symbol": prop("string", "symbol name, qualified name, or node id"),
			"limit":  prop("integer", "max results (default 20)"),
		}, "symbol"),
	},
	{
		"name":        "ts_impact",
		"description": "Analyze the impact of changing a symbol: reverse call graph BFS up to depth N, listing affected symbols with distance.",
		"inputSchema": schemaObj(map[string]any{
			"symbol": prop("string", "symbol name, qualified name, or node id"),
			"depth":  prop("integer", "max depth (default 2, max 4)"),
		}, "symbol"),
	},
	{
		"name":        "ts_node",
		"description": "Get details of a specific code symbol: kind, qualified name, file:line range, signature, docstring, callers/callees counts and (optionally) its source code. `symbol` accepts name, qualified name, node id, or path:line.",
		"inputSchema": schemaObj(map[string]any{
			"symbol":      prop("string", "symbol name, qualified name, node id, or path:line"),
			"includeCode": prop("boolean", "include source lines (default true)"),
		}, "symbol"),
	},
	{
		"name":        "ts_files",
		"description": "List indexed project files with language, node and edge counts. Useful to see what the code graph covers.",
		"inputSchema": schemaObj(map[string]any{
			"limit": prop("integer", "max files (default 60)"),
		}),
	},
	{
		"name":        "ts_status",
		"description": "Code graph status for the project: indexed files, nodes, edges, languages, last sync time.",
		"inputSchema": schemaObj(map[string]any{}),
	},
	{
		"name":        "ts_acp_status",
		"description": "Show conversation-folding (ACP) state for the current session: active blocks, compressed tokens, next ref.",
		"inputSchema": schemaObj(map[string]any{
			"session": prop("string", "session id (default: current)"),
		}),
	},
	{
		"name":        "ts_compress",
		"description": "Fold conversation ref ranges into summary blocks (ACP kernel, billion-context style). Ranges are mNNNNN refs assigned monotonically to conversation messages; summaries must be self-contained (>=30 chars). Protected recent messages are never hidden.",
		"inputSchema": schemaObj(map[string]any{
			"session": prop("string", "session id (default: current)"),
			"ranges":  prop("array", "objects {startRef,endRef,summary,topic?}"),
		}, "ranges"),
	},
	{
		"name":        "ts_decompress",
		"description": "Deactivate a folded block by id (b0, b1, ...) so its original messages are restored on next render; returns the block summary for reference.",
		"inputSchema": schemaObj(map[string]any{
			"session": prop("string", "session id (default: current)"),
			"blockId": prop("string", "block id, e.g. b0"),
		}, "blockId"),
	},
}

// ---------- argument helpers ----------

func argStr(a map[string]any, k string) string {
	if a == nil {
		return ""
	}
	if v, ok := a[k]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func argInt(a map[string]any, k string, def int) int {
	if a == nil {
		return def
	}
	switch t := a[k].(type) {
	case float64:
		return int(t)
	case int:
		return t
	case int64:
		return int(t)
	}
	return def
}

func argBool(a map[string]any, k string, def bool) bool {
	if a == nil {
		return def
	}
	if v, ok := a[k].(bool); ok {
		return v
	}
	return def
}

func argStrings(a map[string]any, keys ...string) []string {
	for _, k := range keys {
		v, ok := a[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return []string{t}
			}
		case []any:
			var out []string
			for _, x := range t {
				if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
					out = append(out, s)
				}
			}
			if len(out) > 0 {
				return out
			}
		case []string:
			return t
		}
	}
	return nil
}

func (e Env) project() string {
	if e.Project != "" {
		return e.Project
	}
	if e.Root != "" {
		return filepath.Base(e.Root)
	}
	return "default"
}

func (e Env) session() string {
	if e.Session != "" {
		return e.Session
	}
	return "default"
}

func (e Env) agent() string {
	if e.Agent != "" {
		return e.Agent
	}
	return app.AgentName()
}

func (e Env) root() string {
	if e.Root != "" {
		return e.Root
	}
	wd, _ := os.Getwd()
	return wd
}

// CallTool dispatches an MCP tool call by name and returns text + isError.
func CallTool(st *store.Store, env Env, name string, args map[string]any) (string, bool) {
	switch name {
	case "ts_execute":
		return toolExecute(st, env, args)
	case "ts_batch":
		return toolBatch(st, env, args)
	case "ts_index":
		return toolIndex(st, env, args)
	case "ts_search":
		return toolSearch(st, env, args)
	case "ts_resume":
		return toolResume(st, env, args)
	case "ts_stats":
		return toolStats(st, env)
	case "ts_purge":
		return toolPurge(st, env, args)
	case "ts_explore":
		return toolExplore(st, env, args)
	case "ts_search_symbols":
		return toolSearchSymbols(st, env, args)
	case "ts_callers":
		return toolCallers(st, env, args)
	case "ts_callees":
		return toolCallees(st, env, args)
	case "ts_impact":
		return toolImpact(st, env, args)
	case "ts_node":
		return toolNode(st, env, args)
	case "ts_files":
		return toolFiles(st, env, args)
	case "ts_status":
		return toolStatus(st, env)
	case "ts_acp_status":
		return toolACPStatus(st, env, args)
	case "ts_compress":
		return toolCompress(st, env, args)
	case "ts_decompress":
		return toolDecompress(st, env, args)
	}
	return fmt.Sprintf("unknown tool: %s", name), true
}

// ---------- ts_execute / ts_batch ----------

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return s
}

func clipStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func srcID(id int64) string { return fmt.Sprintf("s%d", id) }

func toolExecute(st *store.Store, env Env, args map[string]any) (string, bool) {
	code := argStr(args, "code")
	file := argStr(args, "file")
	if code == "" && file != "" {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(env.root(), p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return "ts_execute: cannot read file: " + err.Error(), true
		}
		code = string(b)
	}
	if strings.TrimSpace(code) == "" {
		return "ts_execute: `code` (or `file`) is required", true
	}
	lang := strings.ToLower(strings.TrimSpace(argStr(args, "language")))
	if lang == "" {
		lang = sandbox.DetectLanguage(code)
	}
	if lang == "" {
		return "ts_execute: cannot detect language; pass language (" + strings.Join(sandbox.SupportedLanguages, "|") + ")", true
	}
	timeoutMs := argInt(args, "timeoutMs", 60000)
	if timeoutMs < 1000 {
		timeoutMs = 1000
	}
	if timeoutMs > 600000 {
		timeoutMs = 600000
	}
	ctx := context.Background()
	res, err := sandbox.Run(ctx, lang, code, env.root(), time.Duration(timeoutMs)*time.Millisecond)
	if err != nil {
		return "ts_execute: " + err.Error(), true
	}
	intent := argStr(args, "intent")
	out := res.Output
	ok := res.ExitCode == 0
	kind := "cmd"
	if !ok {
		kind = "toolerr"
	}
	header := fmt.Sprintf("exit %d · %d bytes · %d ms (%s)", res.ExitCode, res.RawBytes, res.DurationMs, lang)
	finish := func(resp string, isErr bool) (string, bool) {
		_, _ = st.AddEvent(store.Event{
			Project: env.project(), Session: env.session(), Agent: env.agent(),
			Kind: kind, Tool: "ts_execute", Key: lang, OK: ok, ExitCode: res.ExitCode,
			Body:     clipStr(code, 1500) + "\n--- output ---\n" + clipStr(out, 1500),
			RawBytes: res.RawBytes, ReturnedBytes: len(resp), Bytes: res.RawBytes,
		})
		return resp, isErr
	}
	if strings.TrimSpace(out) == "" {
		return finish(header+" · no output\n(note: stdout and stderr are merged; a failing command with no output usually means the interpreter could not run or wrote nothing)", false)
	}
	// Small output without intent: return directly.
	if len(out) <= 6000 && intent == "" {
		return finish(header+"\n"+out, false)
	}
	src, ierr := index.IndexText(st, env.project(), env.session(), env.agent(), "exec", "execute "+lang+": "+firstLine(code), out)
	if ierr != nil {
		return finish(header+"\n"+clipStr(out, 8000), false)
	}
	ctxText := intent + " " + firstLine(code)
	chunks, _ := index.SourceChunks(st, src.SourceID)
	selected := index.PickByIntent(chunks, ctxText, 8000)
	var b strings.Builder
	fmt.Fprintf(&b, "%s · output indexed as source %s (%d chunks)\n", header, srcID(src.SourceID), src.Chunks)
	for _, c := range selected {
		fmt.Fprintf(&b, "--- chunk %d/%d ---\n%s\n", c.Ord, src.Chunks, c.Text)
	}
	fmt.Fprintf(&b, "more: ts_search({queries:[%q], source:%q})", clipStr(strings.TrimSpace(intent+" "+firstLine(code)), 300), srcID(src.SourceID))
	return finish(b.String(), false)
}

func toolBatch(st *store.Store, env Env, args map[string]any) (string, bool) {
	cmds := argStrings(args, "commands")
	if len(cmds) == 0 {
		return "ts_batch: non-empty `commands` array is required", true
	}
	var b strings.Builder
	budget := 18000
	for _, cmd := range cmds {
		res := runner.Run(st, cmd, runner.Options{
			Project: env.project(), Agent: env.agent(), MaxInline: 6000, WorkingDir: env.root(),
		})
		section := fmt.Sprintf("\n## $ %s\n", clipStr(cmd, 200))
		body := res.Output
		if len(body) > 3000 {
			src, err := index.IndexText(st, env.project(), env.session(), env.agent(), "cmd", cmd, body)
			if err == nil {
				chunks, _ := index.SourceChunks(st, src.SourceID)
				sel := index.PickByIntent(chunks, cmd, 1800)
				var sb strings.Builder
				fmt.Fprintf(&sb, "[exit %d · raw %d B → out %d B · source %s, %d chunks]\n", res.ExitCode, res.RawBytes, res.OutBytes, srcID(src.SourceID), src.Chunks)
				for _, c := range sel {
					fmt.Fprintf(&sb, "--- chunk %d ---\n%s\n", c.Ord, c.Text)
				}
				fmt.Fprintf(&sb, "more: ts_search({queries:[%q], source:%q})\n", clipStr(cmd, 200), srcID(src.SourceID))
				body = sb.String()
			}
		} else {
			body = fmt.Sprintf("[exit %d · %d B → %d B]\n%s\n", res.ExitCode, res.RawBytes, len(body), body)
		}
		if b.Len()+len(section)+len(body) > budget {
			fmt.Fprintf(&b, "\n## $ %s\n[not shown: batch output budget reached; run it separately or with ts_execute]\n", clipStr(cmd, 200))
			continue
		}
		b.WriteString(section)
		b.WriteString(body)
		if !strings.HasSuffix(body, "\n") {
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String()), false
}

// ---------- ts_index / ts_search ----------

var (
	reScript = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	reStyle  = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	reTags   = regexp.MustCompile(`(?s)<[^>]+>`)
	reSpaces = regexp.MustCompile(`[ \t]+`)
	reNL     = regexp.MustCompile(`\n\s*\n\s*\n+`)
)

func stripHTML(s string) string {
	s = reScript.ReplaceAllString(s, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reTags.ReplaceAllString(s, "\n")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&quot;", `"`)
	s = strings.ReplaceAll(s, "&#39;", "'")
	s = reSpaces.ReplaceAllString(s, " ")
	s = reNL.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func toolIndex(st *store.Store, env Env, args map[string]any) (string, bool) {
	p := env.project()
	agent := env.agent()
	sess := env.session()
	var lines []string
	if url := argStr(args, "url"); url != "" {
		if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
			url = "https://" + url
		}
		client := &http.Client{Timeout: 25 * time.Second}
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0 tokensave")
		resp, err := client.Do(req)
		if err != nil {
			return "ts_index: fetch failed: " + err.Error(), true
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 3<<20))
		if err != nil {
			return "ts_index: read failed: " + err.Error(), true
		}
		text := string(raw)
		if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "html") || strings.Contains(strings.ToLower(text[:min(len(text), 500)]), "<html") {
			text = stripHTML(text)
		}
		if strings.TrimSpace(text) == "" {
			return fmt.Sprintf("ts_index: %s returned empty body (status %d)", url, resp.StatusCode), true
		}
		res, err := index.IndexText(st, p, sess, agent, "url", url, text)
		if err != nil {
			return "ts_index: " + err.Error(), true
		}
		lines = append(lines, fmt.Sprintf("indexed source %s · %d chunks · %d bytes · url: %s (status %d)", srcID(res.SourceID), res.Chunks, res.Bytes, url, resp.StatusCode))
	}
	if content := argStr(args, "content"); content != "" {
		label := argStr(args, "name")
		if label == "" {
			label = "inline content"
		}
		res, err := index.IndexText(st, p, sess, agent, "content", label, content)
		if err != nil {
			return "ts_index: " + err.Error(), true
		}
		lines = append(lines, fmt.Sprintf("indexed source %s · %d chunks · %d bytes · content: %s", srcID(res.SourceID), res.Chunks, res.Bytes, label))
	}
	if path := argStr(args, "path"); path != "" {
		abs := path
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(env.root(), path)
		}
		fi, err := os.Stat(abs)
		if err != nil {
			return "ts_index: " + err.Error(), true
		}
		doFile := func(fp string) {
			rel := fp
			if r, err := filepath.Rel(env.root(), fp); err == nil && !strings.HasPrefix(r, "..") {
				rel = filepath.ToSlash(r)
			}
			info, err := os.Stat(fp)
			if err != nil || info.IsDir() || info.Size() > 8<<20 {
				return
			}
			b, err := os.ReadFile(fp)
			if err != nil || isBinary(b) {
				return
			}
			res, err := index.IndexText(st, p, sess, agent, "file", rel, string(b))
			if err != nil {
				return
			}
			lines = append(lines, fmt.Sprintf("indexed source %s · %d chunks · %d bytes · file: %s", srcID(res.SourceID), res.Chunks, res.Bytes, rel))
		}
		if fi.IsDir() {
			count := 0
			_ = filepath.WalkDir(abs, func(fp string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() {
					name := d.Name()
					if name != "." && name != ".." && (strings.HasPrefix(name, ".") || dirSkip[name]) {
						return filepath.SkipDir
					}
					return nil
				}
				if count >= 60 {
					return filepath.SkipAll
				}
				if info, e := d.Info(); e == nil && info.Size() > 512<<10 {
					return nil
				}
				before := len(lines)
				doFile(fp)
				if len(lines) > before {
					count++
				}
				return nil
			})
			if count == 0 {
				lines = append(lines, "ts_index: no readable text files found in "+path)
			} else if count >= 60 {
				lines = append(lines, "(stopped at 60 files; index a subdirectory for more)")
			}
		} else {
			before := len(lines)
			doFile(abs)
			if len(lines) == before {
				lines = append(lines, "ts_index: file is empty, binary, too large (>8MB), or unreadable: "+path)
			}
		}
	}
	if len(lines) == 0 {
		return "ts_index: provide one of `path`, `content`, or `url`", true
	}
	lines = append(lines, "next: ts_search({queries:[...], source:\"sN\"})")
	return strings.Join(lines, "\n"), false
}

var dirSkip = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "dist": true, "build": true,
	".next": true, "target": true, "__pycache__": true, ".venv": true, "venv": true,
	"coverage": true, ".cache": true, ".idea": true, ".vscode": true, "out": true,
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 512 {
		n = 512
	}
	for i := 0; i < n; i++ {
		if b[i] == 0 {
			return true
		}
	}
	return false
}

func toolSearch(st *store.Store, env Env, args map[string]any) (string, bool) {
	queries := argStrings(args, "queries", "query")
	if len(queries) == 0 {
		return "ts_search: `queries` (array) or `query` (string) is required", true
	}
	limit := argInt(args, "limit", 8)
	if limit < 1 {
		limit = 1
	}
	if limit > 30 {
		limit = 30
	}
	offset := argInt(args, "offset", 0)
	if offset < 0 {
		offset = 0
	}
	scope := strings.ToLower(argStr(args, "scope"))
	if scope == "" {
		if argStr(args, "session") != "" {
			scope = "session"
		} else if env.Session != "" {
			scope = "session"
		} else {
			scope = "project"
		}
	}
	sess := env.session()
	if s := argStr(args, "session"); s != "" {
		sess = s
	}
	if scope == "project" {
		sess = ""
	}
	o := index.SearchOpts{
		Queries: queries, Project: env.project(), Session: sess,
		Source: argStr(args, "source"), Limit: limit, Offset: offset, Sort: argStr(args, "sort"),
	}
	res, err := index.Search(st, o)
	if err != nil {
		return "ts_search: " + err.Error(), true
	}
	note := ""
	if len(res.Hits) == 0 && scope == "session" && o.Offset == 0 {
		o.Session = ""
		res, err = index.Search(st, o)
		if err != nil {
			return "ts_search: " + err.Error(), true
		}
		if len(res.Hits) > 0 {
			note = "(no hits in this session; searched whole project)\n"
		}
	}
	if len(res.Hits) == 0 {
		totS, totC := index.CountChunks(st)
		return fmt.Sprintf("no hits for %q in %s (indexed: %d sources / %d chunks; try different keywords, scope:\"project\", or ts_index first)", strings.Join(queries, " | "), env.project(), totS, totC), false
	}
	var b strings.Builder
	b.WriteString(note)
	for _, h := range res.Hits {
		label, kind, total, _ := index.LookupSource(st, h.SourceID)
		if total == 0 {
			total = 1
		}
		fmt.Fprintf(&b, "[%s · chunk %d/%d · %s:%s] %.3f\n%s\n\n", srcID(h.SourceID), h.Ord, total, kind, labelStr(label), h.Score, strings.TrimSpace(h.Snippet))
	}
	if res.More {
		fmt.Fprintf(&b, "(more hits available: pass offset=%d)\n", offset+len(res.Hits))
	}
	if len(res.Sources) > 0 && argStr(args, "source") == "" {
		fmt.Fprintf(&b, "sources: %s\n", strings.Join(limitList(res.Sources, 12), ", "))
	}
	fmt.Fprintf(&b, "(%d hits · %dms · scope=%s)", len(res.Hits), res.TookMs, scope)
	return b.String(), false
}

func labelStr(s string) string { return clipStr(strings.ReplaceAll(s, "\n", " "), 120) }

func limitList(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return append(append([]string{}, in[:n]...), "…")
}

// ---------- ts_resume / ts_stats / ts_purge ----------

func toolResume(st *store.Store, env Env, args map[string]any) (string, bool) {
	sess := argStr(args, "session")
	if sess == "" {
		sess = env.session()
	}
	if seq := argInt(args, "seq", 0); seq > 0 {
		e, err := st.EventBody(int64(seq))
		if err != nil {
			return fmt.Sprintf("ts_resume: event #%d not found (%v)", seq, err), true
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# event #%d · %s · tool=%s · key=%s · ok=%v · exit=%d\n", e.Seq, e.Kind, e.Tool, e.Key, e.OK, e.ExitCode)
		if e.Path != "" {
			fmt.Fprintf(&b, "path: %s\n", e.Path)
		}
		if e.RawBytes > 0 || e.ReturnedBytes > 0 {
			fmt.Fprintf(&b, "bytes: raw=%d returned=%d saved=%d\n", e.RawBytes, e.ReturnedBytes, e.RawBytes-e.ReturnedBytes)
		}
		if strings.TrimSpace(e.Body) != "" {
			fmt.Fprintf(&b, "\n%s\n", clipStr(e.Body, 6000))
		}
		// If this event references an indexed source, include its chunk map.
		sid := e.Key
		if strings.HasPrefix(sid, "s") {
			var id int64
			fmt.Sscanf(strings.TrimPrefix(sid, "s"), "%d", &id)
			if id > 0 {
				if chunks, err := index.SourceChunks(st, id); err == nil && len(chunks) > 0 {
					fmt.Fprintf(&b, "\n## source %s chunks (%d)\n", sid, len(chunks))
					budget := 3000
					for _, c := range chunks {
						head := firstLine(c.Text)
						line := fmt.Sprintf("- chunk %d (%d B): %s\n", c.Ord, c.Bytes, clipStr(head, 140))
						if b.Len()+len(line) > len(e.Body)+budget+4000 {
							break
						}
						b.WriteString(line)
					}
					fmt.Fprintf(&b, "fetch: ts_search({queries:[...], source:%q})\n", sid)
				}
			}
		}
		return b.String(), false
	}
	limit := argInt(args, "limit", 10)
	if limit < 1 {
		limit = 10
	}
	if limit > 40 {
		limit = 40
	}
	events, err := st.RecentEvents(sess, env.project(), 60)
	if err != nil {
		return "ts_resume: " + err.Error(), true
	}
	if len(events) == 0 {
		return fmt.Sprintf("ts_resume: no recorded events for session %q (project %s)", sess, env.project()), false
	}
	// events are newest first; pick newest until budget, then print chronologically.
	const budget = 2200
	var picked []store.Event
	total := 0
	var oldestDropped int64
	for _, e := range events {
		line := resumeLine(e)
		if len(picked) >= limit || total+len(line) > budget {
			oldestDropped = e.Seq
			break
		}
		picked = append(picked, e)
		total += len(line)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Session state — session %s · project %s · %d events recorded\n", sess, env.project(), len(events))
	for i := len(picked) - 1; i >= 0; i-- {
		b.WriteString(resumeLine(picked[i]))
	}
	fmt.Fprintf(&b, "expand any event: ts_resume({seq:N}) · ts_search for indexed sources · ts_stats for totals")
	if oldestDropped > 0 {
		fmt.Fprintf(&b, " · earlier events: ts_resume({seq:%d})", oldestDropped)
	}
	return b.String(), false
}

func resumeLine(e store.Event) string {
	ts := time.Unix(e.CreatedAt, 0).Format("15:04")
	status := "ok"
	if !e.OK || e.ExitCode != 0 {
		status = fmt.Sprintf("FAILED exit=%d", e.ExitCode)
	}
	var b strings.Builder
	switch e.Kind {
	case "cmd", "toolerr":
		fmt.Fprintf(&b, "#%d %s %s %s[%s] %s · %dB→%dB", e.Seq, ts, e.Kind, status, e.Tool, clipStr(e.Key, 100), e.RawBytes, e.ReturnedBytes)
	case "index":
		fmt.Fprintf(&b, "#%d %s index %s ← %s (%dB→%dB)", e.Seq, ts, e.Key, clipStr(e.Path, 100), e.RawBytes, e.ReturnedBytes)
	case "decision":
		fmt.Fprintf(&b, "#%d %s decision %s: %s → %s", e.Seq, ts, e.Key, clipStr(e.Path, 70), clipStr(e.Body, 90))
	default:
		fmt.Fprintf(&b, "#%d %s %s[%s] key=%s %s", e.Seq, ts, e.Kind, e.Tool, clipStr(e.Key, 60), clipStr(e.Path, 80))
	}
	if e.Tool == "ts_execute" && e.Key != "" && e.Kind == "toolerr" && e.Body != "" {
		if i := strings.LastIndex(e.Body, "--- output ---\n"); i >= 0 {
			snippet := strings.TrimSpace(e.Body[i+len("--- output ---\n"):])
			if snippet != "" && len(snippet) <= 200 {
				fmt.Fprintf(&b, " — %s", strings.ReplaceAll(clipStr(snippet, 160), "\n", " ⏎ "))
			}
		}
	}
	if e.Kind == "toolerr" && e.Tool != "ts_execute" && e.Body != "" {
		fmt.Fprintf(&b, " — %s", strings.ReplaceAll(clipStr(e.Body, 120), "\n", " ⏎ "))
	}
	b.WriteString("\n")
	return b.String()
}

func toolStats(st *store.Store, env Env) (string, bool) {
	g, err := st.Gain(env.project())
	if err != nil {
		return "ts_stats: " + err.Error(), true
	}
	srcN, chN := index.CountChunks(st)
	var evN int
	_ = st.DB.QueryRow(`SELECT COUNT(*) FROM events WHERE project=?`, env.project()).Scan(&evN)
	gs := graph.GetStatus(st, env.project(), env.root())
	var b strings.Builder
	fmt.Fprintf(&b, "tokensave v%s · project=%s · db=%s\n", app.Version, env.project(), app.DBPath())
	fmt.Fprintf(&b, "commands filtered: %d · raw %d B → out %d B · saved ~%d tokens (~%d B, %.1f%%)\n", g.Commands, g.RawBytes, g.OutBytes, g.SavedTok, g.SavedBytes, g.Pct)
	fmt.Fprintf(&b, "recall entries: %d · indexed sources: %d (%d chunks) · events: %d\n", st.RecallCount(), srcN, chN, evN)
	if gs.Indexed {
		fmt.Fprintf(&b, "code graph: %d files · %d nodes · %d edges · last sync %s\n", gs.Files, gs.Nodes, gs.Edges, gs.LastSync)
	} else {
		fmt.Fprintf(&b, "code graph: not indexed yet (first ts_explore will index)\n")
	}
	return b.String(), false
}

func toolPurge(st *store.Store, env Env, args map[string]any) (string, bool) {
	scope := strings.ToLower(argStr(args, "scope"))
	if scope == "" {
		scope = "session"
	}
	days := argInt(args, "olderThanDays", 0)
	cutoff := int64(0)
	if days > 0 {
		cutoff = time.Now().Unix() - int64(days)*86400
	}
	var cond string
	var cargs []any
	switch scope {
	case "session":
		cond = "session=?"
		cargs = []any{env.session()}
		if cutoff > 0 {
			cond += " AND created_at<?"
			cargs = append(cargs, cutoff)
		}
	case "project":
		cond = "project=?"
		cargs = []any{env.project()}
		if cutoff > 0 {
			cond += " AND created_at<?"
			cargs = append(cargs, cutoff)
		}
	case "all":
		cond = "1=1"
		if cutoff > 0 {
			cond = "created_at<?"
			cargs = []any{cutoff}
		}
	default:
		return "ts_purge: scope must be session|project|all", true
	}
	st.Mu().Lock()
	defer st.Mu().Unlock()
	var srcIDs []int64
	rows, err := st.DB.Query(`SELECT id FROM sources WHERE `+cond, cargs...)
	if err != nil {
		return "ts_purge: " + err.Error(), true
	}
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			srcIDs = append(srcIDs, id)
		}
	}
	rows.Close()
	for _, id := range srcIDs {
		_, _ = st.DB.Exec(`DELETE FROM chunks_fts WHERE source_id=?`, id)
		_, _ = st.DB.Exec(`DELETE FROM chunks_tri WHERE source_id=?`, id)
	}
	res1, _ := st.DB.Exec(`DELETE FROM sources WHERE `+cond, cargs...)
	res2, _ := st.DB.Exec(`DELETE FROM events WHERE `+cond, cargs...)
	n1, _ := res1.RowsAffected()
	n2, _ := res2.RowsAffected()
	msg := fmt.Sprintf("purged: %d sources, %d events", n1, n2)
	if scope == "all" {
		if cutoff > 0 {
			st.DB.Exec(`DELETE FROM history WHERE ts<?`, cutoff)
			st.DB.Exec(`DELETE FROM recall WHERE ts<?`, cutoff)
		} else {
			st.DB.Exec(`DELETE FROM history`)
			st.DB.Exec(`DELETE FROM recall`)
		}
		msg += ", all history and recall entries"
	}
	return msg, false
}

// ---------- graph tools ----------

func toolExplore(st *store.Store, env Env, args map[string]any) (string, bool) {
	q := strings.TrimSpace(argStr(args, "query"))
	if q == "" {
		return "ts_explore: `query` is required", true
	}
	maxFiles := argInt(args, "maxFiles", 8)
	if maxFiles < 1 {
		maxFiles = 1
	}
	if maxFiles > 20 {
		maxFiles = 20
	}
	res, err := graph.Explore(st, env.project(), env.root(), q, maxFiles)
	if err != nil {
		return "ts_explore: " + err.Error(), true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## ts_explore: %q — %d files shown of %d candidates · budget %d chars\n", q, len(res.Files), res.CandidateFiles, res.BudgetChars)
	if len(res.Files) == 0 {
		fmt.Fprintf(&b, "no matching files/symbols found. Try ts_files to see indexed files, tokensave graph sync, or a simpler/symbol-based query.\n")
	}
	b.WriteString(res.Output)
	if res.Truncated {
		fmt.Fprintf(&b, "\n[budget reached: %d more candidate files not shown — narrow the query or call ts_search_symbols / ts_node]\n", res.CandidateFiles-len(res.Files))
	}
	resp := b.String()
	rawBaseline := 0
	for _, f := range res.Files {
		if fi, err := os.Stat(filepath.Join(env.root(), f.Path)); err == nil {
			rawBaseline += int(fi.Size())
		}
	}
	_, _ = st.AddEvent(store.Event{
		Project: env.project(), Session: env.session(), Agent: env.agent(),
		Kind: "explore", Tool: "ts_explore", Key: clipStr(q, 200), OK: true,
		RawBytes: rawBaseline, ReturnedBytes: len(resp), Bytes: rawBaseline,
	})
	return resp, false
}

func kindLabel(n graph.Node) string {
	if n.Kind == "file" {
		return "file"
	}
	return n.Kind
}

func toolSearchSymbols(st *store.Store, env Env, args map[string]any) (string, bool) {
	q := strings.TrimSpace(argStr(args, "query"))
	if q == "" {
		return "ts_search_symbols: `query` is required", true
	}
	if _, _, err := graph.EnsureIndexed(st, env.project(), env.root()); err != nil {
		return "ts_search_symbols: " + err.Error(), true
	}
	limit := argInt(args, "limit", 10)
	nodes, err := graph.SearchSymbols(st, env.project(), q, argStr(args, "kind"), limit)
	if err != nil {
		return "ts_search_symbols: " + err.Error(), true
	}
	if len(nodes) == 0 {
		return fmt.Sprintf("no symbols match %q (try shorter keywords or ts_files)", q), false
	}
	var b strings.Builder
	for _, n := range nodes {
		exp := ""
		if n.IsExported {
			exp = " · exported"
		}
		fmt.Fprintf(&b, "[%s] %s — %s:%d-%d%s", n.Kind, n.QualifiedName, n.FilePath, n.StartLine, n.EndLine, exp)
		if n.Signature != "" {
			fmt.Fprintf(&b, "\n    %s", clipStr(strings.ReplaceAll(n.Signature, "\n", " "), 160))
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String()), false
}

func toolCallers(st *store.Store, env Env, args map[string]any) (string, bool) {
	sym := strings.TrimSpace(argStr(args, "symbol"))
	if sym == "" {
		return "ts_callers: `symbol` is required", true
	}
	calls, err := graph.Callers(st, env.project(), sym, argInt(args, "limit", 15))
	if err != nil {
		return "ts_callers: " + err.Error(), true
	}
	if len(calls) == 0 {
		return fmt.Sprintf("no callers found for %q", sym), false
	}
	var b strings.Builder
	for _, c := range calls {
		fmt.Fprintf(&b, "← [%s] %s — %s:%d (via %s, %s)\n", c.Node.Kind, c.Node.QualifiedName, c.Node.FilePath, c.Node.StartLine, c.ViaName, c.EdgeKind)
	}
	return strings.TrimSpace(b.String()), false
}

func toolCallees(st *store.Store, env Env, args map[string]any) (string, bool) {
	sym := strings.TrimSpace(argStr(args, "symbol"))
	if sym == "" {
		return "ts_callees: `symbol` is required", true
	}
	calls, err := graph.Callees(st, env.project(), sym, argInt(args, "limit", 20))
	if err != nil {
		return "ts_callees: " + err.Error(), true
	}
	if len(calls) == 0 {
		return fmt.Sprintf("%q has no recorded callees", sym), false
	}
	var b strings.Builder
	for _, c := range calls {
		if c.Node.Kind == "unresolved" {
			fmt.Fprintf(&b, "→ %s (unresolved, line %d)\n", c.ViaName, c.Line)
			continue
		}
		fmt.Fprintf(&b, "→ [%s] %s — %s:%d (via %s)\n", c.Node.Kind, c.Node.QualifiedName, c.Node.FilePath, c.Node.StartLine, c.ViaName)
	}
	return strings.TrimSpace(b.String()), false
}

func toolImpact(st *store.Store, env Env, args map[string]any) (string, bool) {
	sym := strings.TrimSpace(argStr(args, "symbol"))
	if sym == "" {
		return "ts_impact: `symbol` is required", true
	}
	items, err := graph.Impact(st, env.project(), sym, argInt(args, "depth", 2))
	if err != nil {
		return "ts_impact: " + err.Error(), true
	}
	if len(items) == 0 {
		return fmt.Sprintf("no impacted symbols found for %q (no callers recorded)", sym), false
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "L%d [%s] %s — %s:%d (via %s)\n", it.Depth, it.Node.Kind, it.Node.QualifiedName, it.Node.FilePath, it.Node.StartLine, it.Via)
	}
	return strings.TrimSpace(b.String()), false
}

func toolNode(st *store.Store, env Env, args map[string]any) (string, bool) {
	sym := strings.TrimSpace(argStr(args, "symbol"))
	if sym == "" {
		return "ts_node: `symbol` is required", true
	}
	if _, _, err := graph.EnsureIndexed(st, env.project(), env.root()); err != nil {
		return "ts_node: " + err.Error(), true
	}
	includeCode := argBool(args, "includeCode", true)
	res, err := graph.GetNode(st, env.project(), env.root(), sym, includeCode)
	if err != nil {
		return "ts_node: " + err.Error(), true
	}
	n := res.Node
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s\nfile: %s:%d-%d (%s)", n.Kind, n.QualifiedName, n.FilePath, n.StartLine, n.EndLine, n.Language)
	if n.IsExported {
		b.WriteString(" · exported")
	}
	b.WriteString("\n")
	if n.Signature != "" {
		fmt.Fprintf(&b, "signature: %s\n", clipStr(strings.ReplaceAll(n.Signature, "\n", " "), 300))
	}
	if n.Docstring != "" {
		fmt.Fprintf(&b, "doc: %s\n", clipStr(strings.ReplaceAll(n.Docstring, "\n", " "), 300))
	}
	fmt.Fprintf(&b, "callers: %d · callees: %d\n", res.Callers, res.Callees)
	if includeCode && res.Code != "" {
		fmt.Fprintf(&b, "\n```%s\n%s\n```\n", fenceLangFor(n.Language), res.Code)
	}
	return b.String(), false
}

func fenceLangFor(lang string) string {
	switch lang {
	case "typescript":
		return "ts"
	case "javascript":
		return "js"
	case "python":
		return "py"
	}
	return lang
}

func toolFiles(st *store.Store, env Env, args map[string]any) (string, bool) {
	if _, _, err := graph.EnsureIndexed(st, env.project(), env.root()); err != nil {
		return "ts_files: " + err.Error(), true
	}
	files, err := graph.Files(st, env.project(), argInt(args, "limit", 60))
	if err != nil {
		return "ts_files: " + err.Error(), true
	}
	if len(files) == 0 {
		return "no files indexed for project " + env.project(), false
	}
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "%s (%s · %d nodes · %d edges · %d B)\n", f.Path, f.Language, f.Nodes, f.Edges, f.Size)
	}
	return strings.TrimSpace(b.String()), false
}

func toolStatus(st *store.Store, env Env) (string, bool) {
	s := graph.GetStatus(st, env.project(), env.root())
	var b strings.Builder
	fmt.Fprintf(&b, "project: %s · root: %s\n", s.Project, s.Root)
	if !s.Indexed {
		fmt.Fprintf(&b, "status: not indexed (call ts_explore or ts_search_symbols to index)\n")
		return b.String(), false
	}
	fmt.Fprintf(&b, "status: indexed · %d files · %d nodes · %d edges · last sync %s\n", s.Files, s.Nodes, s.Edges, s.LastSync)
	var langs []string
	for l, c := range s.Languages {
		langs = append(langs, fmt.Sprintf("%s=%d", l, c))
	}
	sort.Strings(langs)
	if len(langs) > 0 {
		fmt.Fprintf(&b, "languages: %s\n", strings.Join(langs, ", "))
	}
	return b.String(), false
}

// ---------- ACP tools ----------

func acpSession(env Env, args map[string]any) string {
	if s := argStr(args, "session"); s != "" {
		return s
	}
	return env.session()
}

func toolACPStatus(st *store.Store, env Env, args map[string]any) (string, bool) {
	sess := acpSession(env, args)
	s, err := acp.Load(st, sess)
	if err != nil {
		return "ts_acp_status: " + err.Error(), true
	}
	stt := s.Status()
	var b strings.Builder
	fmt.Fprintf(&b, "ACP session %s: %d active block(s) / %d total · %d tokens compressed · next ref m%05d\n", sess, stt.ActiveBlocks, stt.TotalBlocks, stt.TotalCompressed, stt.NextRef)
	for _, blk := range s.Blocks {
		state := "active"
		if !blk.Active {
			state = "inactive"
		}
		fmt.Fprintf(&b, "- %s [%s] %s..%s · %d tok → %d tok · survived %d · %s\n", blk.BlockID, state, blk.StartRef, blk.EndRef, blk.CompressedTokens, blk.SummaryTokens, blk.Survived, clipStr(blk.Topic, 80))
	}
	if len(s.Blocks) == 0 {
		b.WriteString("(no folded blocks yet; use ts_compress with ranges of mNNNNN refs and self-contained summaries)")
	}
	return b.String(), false
}

func toolCompress(st *store.Store, env Env, args map[string]any) (string, bool) {
	sess := acpSession(env, args)
	raw, ok := args["ranges"].([]any)
	if !ok || len(raw) == 0 {
		return "ts_compress: `ranges` array is required: [{startRef:\"m00005\", endRef:\"m00020\", summary:\"...\", topic?}]", true
	}
	var ranges []acp.Range
	for _, x := range raw {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		ranges = append(ranges, acp.Range{
			StartRef: argStr(m, "startRef"), EndRef: argStr(m, "endRef"),
			Summary: argStr(m, "summary"), Topic: argStr(m, "topic"),
		})
	}
	if len(ranges) == 0 {
		return "ts_compress: no valid range objects in `ranges`", true
	}
	s, err := acp.Load(st, sess)
	if err != nil {
		return "ts_compress: " + err.Error(), true
	}
	res := s.ApplyCompression(ranges, nil)
	if err := s.Save(st, sess); err != nil {
		return "ts_compress: " + err.Error(), true
	}
	var b strings.Builder
	for _, blk := range res.BlocksCreated {
		fmt.Fprintf(&b, "created %s: %s..%s · %d tok compressed → %d tok summary (%d tok saved)\n", blk.BlockID, blk.StartRef, blk.EndRef, blk.CompressedTokens, blk.SummaryTokens, blk.CompressedTokens-blk.SummaryTokens)
	}
	fmt.Fprintf(&b, "total compressed (active blocks): %d tokens · %d compression(s)\n", res.TokensCompressed, s.CompressionCount)
	for _, e := range res.Errors {
		fmt.Fprintf(&b, "note: %s\n", e)
	}
	if len(res.Errors) > 0 && len(res.BlocksCreated) == 0 {
		return strings.TrimSpace(b.String()), true
	}
	return strings.TrimSpace(b.String()), false
}

func toolDecompress(st *store.Store, env Env, args map[string]any) (string, bool) {
	sess := acpSession(env, args)
	id := strings.TrimSpace(argStr(args, "blockId"))
	if id == "" {
		return "ts_decompress: `blockId` is required (e.g. b0)", true
	}
	s, err := acp.Load(st, sess)
	if err != nil {
		return "ts_decompress: " + err.Error(), true
	}
	blk, err := s.DeactivateBlock(id)
	if err != nil {
		return "ts_decompress: " + err.Error(), true
	}
	if err := s.Save(st, sess); err != nil {
		return "ts_decompress: " + err.Error(), true
	}
	return fmt.Sprintf("decompressed %s (%s..%s) — its original messages will be re-emitted on the next render.\nsummary was: %s", blk.BlockID, blk.StartRef, blk.EndRef, clipStr(blk.Summary, 2000)), false
}

// keep hooks import used for consistency of agent naming
var _ = hooks.ReadDenyBytes
