// Command tokensave combines the core token-saving features of rtk (command
// output filtering), context-mode (indexed tool-output retrieval), codegraph
// (code knowledge graph + budgeted exploration) and billion-context (ACP
// conversation folding) into one Go binary.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"tokensave/internal/acp"
	"tokensave/internal/app"
	"tokensave/internal/dashboard"
	"tokensave/internal/graph"
	"tokensave/internal/hooks"
	"tokensave/internal/install"
	"tokensave/internal/mcp"
	"tokensave/internal/runner"
	"tokensave/internal/shell"
	"tokensave/internal/store"
	"tokensave/internal/traces"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func usage() {
	fmt.Fprintf(os.Stderr, `tokensave v%s — one Go binary for token-saving agent workflows

Usage:
  tokensave install [--opencode] [--claude] [--dry-run]   wire into agents (default: both)
  tokensave init [flags]                                   alias of install
  tokensave hook opencode|claude [event]                  hook entrypoint (JSON on stdin)
  tokensave run [flags] <command...>                      run command with output filter + recall
  tokensave rewrite <command...>                          print hook rewrite decision
  tokensave gain [--json]                                 show token savings for this project
  tokensave recall <hash>                                 print original output compressed earlier
  tokensave index <path>                                  chunk-index a file/dir into searchable sources
  tokensave index-url <url>                               fetch, strip HTML, chunk-index a web page
  tokensave search [flags] <query...>                     search indexed sources
  tokensave explore [--max-files N] <query...>            codegraph budgeted exploration
  tokensave graph sync|files|status|search|callers|callees|impact|node [...]
  tokensave mcp [--project P] [--root DIR] [--session S]  run MCP stdio server
  tokensave acp status|compress|decompress                conversation folding kernel
  tokensave serve [--addr 127.0.0.1:7788] [--open]        local dashboard + JSON API
  tokensave otlp on|off|status [--endpoint URL]           OTLP export switch (dev only, default off)
  tokensave doctor                                        diagnose installation and data
  tokensave version
`, app.Version)
}

func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	cmd := args[0]
	rest := args[1:]
	switch cmd {
	case "version", "--version", "-v":
		fmt.Println(app.Version)
		return 0
	case "help", "--help", "-h":
		usage()
		return 0
	case "install", "init":
		return cmdInstall(rest)
	case "hook":
		return cmdHook(rest)
	case "run":
		return cmdRun(rest)
	case "rewrite":
		return cmdRewrite(rest)
	case "gain":
		return cmdGain(rest)
	case "recall":
		return cmdRecall(rest)
	case "index", "index-url":
		return cmdIndex(cmd, rest)
	case "search":
		return cmdSearch(rest)
	case "explore":
		return cmdExplore(rest)
	case "graph":
		return cmdGraph(rest)
	case "mcp":
		return cmdMCP(rest)
	case "acp":
		return cmdACP(rest)
	case "serve", "dashboard", "web", "ui":
		return cmdServe(rest)
	case "otlp":
		return cmdOTLP(rest)
	case "doctor":
		return cmdDoctor(rest)
	}
	fmt.Fprintf(os.Stderr, "tokensave: unknown command %q\n\n", cmd)
	usage()
	return 2
}

func openStore() (*store.Store, error) {
	return store.Open()
}

func cwd() string {
	d, err := os.Getwd()
	if err != nil {
		return "."
	}
	return d
}

func cliEnv(root string) mcp.Env {
	if root == "" {
		root = cwd()
	}
	if a, err := filepath.Abs(root); err == nil {
		root = a
	}
	return mcp.Env{Project: hooks.ProjectName(root), Root: root, Agent: app.AgentName()}
}

func cmdInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	openCode := fs.Bool("opencode", false, "install for OpenCode")
	claude := fs.Bool("claude", false, "install for Claude Code")
	dry := fs.Bool("dry-run", false, "only print planned changes")
	bin := fs.String("bin", "", "path to tokensave binary (default: this executable)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*openCode && !*claude {
		*openCode, *claude = true, true
	}
	p, err := install.Install(install.Options{OpenCode: *openCode, Claude: *claude, DryRun: *dry, Bin: *bin})
	for _, l := range p.Lines {
		fmt.Println("- " + l)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "tokensave install:", err)
		return 1
	}
	if *dry {
		fmt.Println("(dry run: nothing written)")
	} else {
		fmt.Println("tokensave installed. Restart OpenCode / Claude Code to load the MCP server and hooks.")
	}
	return 0
}

func cmdHook(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave hook opencode|claude [event]")
		return 2
	}
	agent := args[0]
	event := ""
	if len(args) > 1 {
		event = args[1]
	}
	raw, _ := io.ReadAll(os.Stdin)
	st, err := openStore()
	if err != nil {
		// fail open: hooks must never break the host agent
		if agent == "opencode" {
			fmt.Println(`{"action":"allow"}`)
		}
		return 0
	}
	defer st.Close()
	switch agent {
	case "opencode":
		out := hooks.OpenCodeHook(st, event, raw)
		if out != "" {
			fmt.Println(out)
		}
	case "claude", "claude-code":
		out := hooks.ClaudeHook(st, event, raw)
		if out != "" {
			fmt.Println(out)
		}
	default:
		fmt.Fprintf(os.Stderr, "tokensave hook: unknown agent %q\n", agent)
		return 2
	}
	return 0
}

// parseLeadingFlags parses flags before the first positional argument.
func parseLeadingFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, args[i:]...)
			break
		}
		if err := fs.Parse(args[i : i+1]); err != nil {
			return nil, err
		}
		// handle --flag=value / flag needing value: flag package already consumed one element only
		i++
	}
	return pos, nil
}

func cmdRun(args []string) int {
	// Manual flag scanning so the command can contain its own flags.
	opts := runner.Options{}
	noFilter := false
	noHistory := false
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch {
		case a == "--no-filter":
			noFilter = true
		case a == "--no-history":
			noHistory = true
		case a == "--max-inline" && i+1 < len(args):
			i++
			fmt.Sscanf(args[i], "%d", &opts.MaxInline)
		case a == "--filter" && i+1 < len(args):
			i++
			opts.FilterName = args[i]
		case a == "--timeout" && i+1 < len(args):
			i++
			var sec int
			fmt.Sscanf(args[i], "%d", &sec)
			opts.Timeout = time.Duration(sec) * time.Second
		case a == "--dir" && i+1 < len(args):
			i++
			opts.WorkingDir = args[i]
		case a == "--trace-id" && i+1 < len(args):
			i++
			opts.TraceID = args[i]
		case strings.HasPrefix(a, "-"):
			// unknown flag: treat as part of command
			goto done
		default:
			goto done
		}
		i++
	}
done:
	parts := args[i:]
	if len(parts) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave run [--no-filter] [--max-inline N] [--filter NAME] <command...>")
		return 2
	}
	command := strings.Join(parts, " ")
	st, err := openStore()
	if err != nil {
		// fall back to raw execution if the store is unavailable
		out, code, _ := runner.ExecRaw(context.Background(), command, opts.WorkingDir)
		fmt.Print(out)
		return code
	}
	defer st.Close()
	env := cliEnv(opts.WorkingDir)
	opts.Project = env.Project
	opts.Agent = env.Agent
	if noFilter {
		opts.NoFilter = true
	}
	if noHistory {
		opts.NoHistory = true
	}
	if opts.WorkingDir == "" {
		opts.WorkingDir = cwd()
	}
	res := runner.Run(st, command, opts)
	fmt.Print(res.Output)
	if !strings.HasSuffix(res.Output, "\n") && res.Output != "" {
		fmt.Println()
	}
	if res.RecallHash != "" {
		// The recall hint is part of Output when truncated; for non-truncated
		// compressed output add a short pointer on stderr only if stdout is a TTY.
		if fi, err := os.Stdout.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 && res.RawBytes > res.OutBytes {
			fmt.Fprintf(os.Stderr, "[tokensave] %d B → %d B · full: tokensave recall %s\n", res.RawBytes, res.OutBytes, res.RecallHash)
		}
	}
	return res.ExitCode
}

func cmdRewrite(args []string) int {
	cmd := strings.Join(args, " ")
	if rew, ok := shell.Rewrite(cmd); ok {
		fmt.Println(rew)
	} else {
		fmt.Println(cmd)
	}
	return 0
}

func cmdGain(args []string) int {
	fs := flag.NewFlagSet("gain", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	all := fs.Bool("all", false, "aggregate across all projects")
	_ = fs.Parse(args)
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	project := env.Project
	label := "project " + project
	if *all {
		project = ""
		label = "all projects"
	}
	g, err := st.Gain(project)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	hs := st.HookStats(project)
	ss := st.SourceStats(project)
	rc := st.RecallCount()
	if *asJSON {
		out := struct {
			store.GainSummary
			Project       string            `json:"project"`
			HookIndex     store.HookStats   `json:"hookIndex"`
			Sources       store.SourceStats `json:"sources"`
			RecallEntries int               `json:"recallEntries"`
		}{g, func() string {
			if *all {
				return "all"
			}
			return env.Project
		}(), hs, ss, rc}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
		return 0
	}
	fmt.Printf("tokensave gain — %s\n", label)
	fmt.Printf("  filtered commands    : %d (raw %d B → out %d B, ~%d tokens saved, %.1f%%)\n",
		g.Commands, g.RawBytes, g.OutBytes, g.SavedTok, g.Pct)
	fmt.Printf("  hook outputs indexed : %d (raw %d B, >= %d B (~%d tokens) kept out of context, %.1f%%)\n",
		hs.Events, hs.RawBytes, hs.SavedBytes, hs.SavedBytes/4, hs.Pct)
	fmt.Printf("  searchable index     : %d sources · %d B · %d chunks (use `tokensave search` / ts_search)\n",
		ss.Sources, ss.Bytes, ss.Chunks)
	fmt.Printf("  recall entries       : %d\n", rc)
	return 0
}

func cmdRecall(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave recall <hash>")
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	cmd, body, err := st.GetRecall(strings.TrimPrefix(args[0], "#"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "tokensave recall:", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "$ %s\n", cmd)
	fmt.Print(body)
	if !strings.HasSuffix(body, "\n") {
		fmt.Println()
	}
	return 0
}

func cmdIndex(kind string, args []string) int {
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	var text string
	var isErr bool
	if strings.HasPrefix(kind, "index-url") || strings.HasPrefix(kind, "index") && len(args) > 0 && (strings.HasPrefix(args[0], "http://") || strings.HasPrefix(args[0], "https://")) {
		if len(args) == 0 {
			fmt.Fprintln(os.Stderr, "usage: tokensave index-url <url>")
			return 2
		}
		text, isErr = mcp.CallTool(st, env, "ts_index", map[string]any{"url": args[0]})
	} else {
		if len(args) == 0 {
			fmt.Fprintln(os.Stderr, "usage: tokensave index <path>")
			return 2
		}
		text, isErr = mcp.CallTool(st, env, "ts_index", map[string]any{"path": args[0]})
	}
	fmt.Println(text)
	if isErr {
		return 1
	}
	return 0
}

func cmdSearch(args []string) int {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	source := fs.String("source", "", "restrict to source id (sN)")
	limit := fs.Int("n", 8, "max hits")
	projectScope := fs.Bool("project", false, "search whole project instead of session")
	sortBy := fs.String("sort", "", "relevance|time")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave search [--source sN] [-n N] <query...>")
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	env.Session = "default"
	argsMap := map[string]any{"queries": strings.Join(fs.Args(), " "), "limit": *limit, "source": *source, "sort": *sortBy}
	if *projectScope {
		argsMap["scope"] = "project"
	}
	text, isErr := mcp.CallTool(st, env, "ts_search", argsMap)
	fmt.Println(text)
	if isErr {
		return 1
	}
	return 0
}

func cmdExplore(args []string) int {
	fs := flag.NewFlagSet("explore", flag.ContinueOnError)
	maxFiles := fs.Int("max-files", 8, "max files shown")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave explore [--max-files N] <query...>")
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	text, isErr := mcp.CallTool(st, env, "ts_explore", map[string]any{"query": strings.Join(fs.Args(), " "), "maxFiles": *maxFiles})
	fmt.Println(text)
	if isErr {
		return 1
	}
	return 0
}

func cmdGraph(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave graph sync|status|files|search|callers|callees|impact|node [...]")
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "sync":
		full := false
		for _, a := range rest {
			if a == "--full" {
				full = true
			}
		}
		stats, err := graph.Sync(st, env.Project, env.Root, full)
		if err != nil {
			fmt.Fprintln(os.Stderr, "graph sync:", err)
			return 1
		}
		fmt.Printf("synced %s: %d files indexed, %d unchanged, %d removed, %d nodes, %d edges (%dms)\n", stats.Project, stats.Indexed, stats.Unchanged, stats.Removed, stats.Nodes, stats.Edges, stats.DurationMs)
		return 0
	case "status":
		text, isErr := mcp.CallTool(st, env, "ts_status", map[string]any{})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	case "files":
		text, isErr := mcp.CallTool(st, env, "ts_files", map[string]any{})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	case "search":
		if len(rest) == 0 {
			fmt.Fprintln(os.Stderr, "usage: tokensave graph search <query>")
			return 2
		}
		text, isErr := mcp.CallTool(st, env, "ts_search_symbols", map[string]any{"query": strings.Join(rest, " "), "limit": 20})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	case "callers", "callees", "impact", "node":
		if len(rest) == 0 {
			fmt.Fprintf(os.Stderr, "usage: tokensave graph %s <symbol>\n", sub)
			return 2
		}
		tool := map[string]string{"callers": "ts_callers", "callees": "ts_callees", "impact": "ts_impact", "node": "ts_node"}[sub]
		text, isErr := mcp.CallTool(st, env, tool, map[string]any{"symbol": strings.Join(rest, " ")})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	}
	fmt.Fprintf(os.Stderr, "tokensave graph: unknown subcommand %q\n", sub)
	return 2
}

func cmdMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	project := fs.String("project", "", "project name (default: derived from root)")
	root := fs.String("root", "", "project root (default: cwd)")
	session := fs.String("session", "", "session id")
	agent := fs.String("agent", "", "agent name")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "tokensave mcp:", err)
		return 1
	}
	defer st.Close()
	env := cliEnv(*root)
	if *project != "" {
		env.Project = *project
	}
	if *session != "" {
		env.Session = *session
	}
	if *agent != "" {
		env.Agent = *agent
	}
	srv := &mcp.Server{St: st, Env: env, In: os.Stdin, Out: os.Stdout}
	if err := srv.Serve(); err != nil {
		fmt.Fprintln(os.Stderr, "tokensave mcp:", err)
		return 1
	}
	return 0
}

func cmdACP(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: tokensave acp status|compress|decompress ...")
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	env.Session = "default"
	switch args[0] {
	case "status":
		sess := "default"
		for i := 1; i < len(args)-1; i++ {
			if args[i] == "--session" {
				sess = args[i+1]
			}
		}
		text, isErr := mcp.CallTool(st, env, "ts_acp_status", map[string]any{"session": sess})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	case "compress":
		fs := flag.NewFlagSet("acp compress", flag.ContinueOnError)
		sess := fs.String("session", "default", "session id")
		start := fs.String("start", "", "start ref mNNNNN")
		end := fs.String("end", "", "end ref mNNNNN")
		summary := fs.String("summary", "", "self-contained summary")
		topic := fs.String("topic", "", "topic label")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		text, isErr := mcp.CallTool(st, env, "ts_compress", map[string]any{
			"session": *sess,
			"ranges":  []any{map[string]any{"startRef": *start, "endRef": *end, "summary": *summary, "topic": *topic}},
		})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	case "decompress":
		fs := flag.NewFlagSet("acp decompress", flag.ContinueOnError)
		sess := fs.String("session", "default", "session id")
		block := fs.String("block", "", "block id (b0, b1, ...)")
		if err := fs.Parse(args[1:]); err != nil {
			return 2
		}
		text, isErr := mcp.CallTool(st, env, "ts_decompress", map[string]any{"session": *sess, "blockId": *block})
		fmt.Println(text)
		if isErr {
			return 1
		}
		return 0
	}
	fmt.Fprintf(os.Stderr, "tokensave acp: unknown subcommand %q\n", args[0])
	return 2
}

func cmdOTLP(args []string) int {
	fs := flag.NewFlagSet("otlp", flag.ContinueOnError)
	endpoint := fs.String("endpoint", "", "OTLP HTTP traces endpoint (e.g. http://127.0.0.1:4318/v1/traces)")
	if len(args) == 0 {
		fmt.Println("usage: tokensave otlp on|off|status [--endpoint URL]")
		return 2
	}
	action := args[0]
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	cfg := app.LoadConfig()
	switch action {
	case "on":
		ep := *endpoint
		if ep == "" && fs.NArg() > 0 {
			ep = fs.Arg(0)
		}
		if ep == "" {
			ep = cfg.OTLP.Endpoint
		}
		if ep == "" {
			ep = "http://127.0.0.1:4318/v1/traces"
		}
		cfg.OTLP.Enabled = true
		cfg.OTLP.Endpoint = ep
		if err := app.SaveConfig(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "otlp:", err)
			return 1
		}
		fmt.Printf("OTLP export enabled -> %s (config: %s)\n", ep, app.ConfigPath())
	case "off":
		cfg.OTLP.Enabled = false
		if err := app.SaveConfig(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "otlp:", err)
			return 1
		}
		fmt.Println("OTLP export disabled")
	case "status":
		enabled := traces.OTLPEnabled()
		ep := traces.OTLPEndpoint()
		if ep == "" {
			ep = cfg.OTLP.Endpoint
		}
		fmt.Printf("OTLP export: enabled=%v endpoint=%q (config: %s; env TOKENSAVE_OTLP overrides)\n", enabled, ep, app.ConfigPath())
	default:
		fmt.Fprintln(os.Stderr, "usage: tokensave otlp on|off|status [--endpoint URL]")
		return 2
	}
	return 0
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:7788", "HTTP listen address (keep loopback unless you add your own auth)")
	open := fs.Bool("open", false, "open the dashboard in the default browser")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	st, err := openStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "tokensave serve:", err)
		return 1
	}
	defer st.Close()
	display := *addr
	if strings.HasPrefix(display, ":") {
		display = "127.0.0.1" + display
	}
	url := "http://" + display
	if *open {
		go func() {
			time.Sleep(350 * time.Millisecond)
			opener := "open"
			if _, err := exec.LookPath(opener); err != nil {
				opener = "xdg-open"
			}
			_ = exec.Command(opener, url).Start()
		}()
	}
	fmt.Printf("tokensave dashboard: %s\n", url)
	fmt.Printf("API: %s/api/overview · /api/history · /api/events · /api/sources · /api/search?q=...\n", url)
	fmt.Printf("db: %s (bound to %s; local use)\n", app.DBPath(), *addr)
	if err := dashboard.New(st).ListenAndServe(*addr); err != nil {
		fmt.Fprintln(os.Stderr, "tokensave serve:", err)
		return 1
	}
	return 0
}

func cmdDoctor(args []string) int {
	fmt.Printf("tokensave v%s\n", app.Version)
	fmt.Printf("db: %s\n", app.DBPath())
	if exe, err := os.Executable(); err == nil {
		fmt.Printf("binary: %s\n", exe)
		if p, err := exec.LookPath("tokensave"); err == nil {
			fmt.Printf("on PATH: %s\n", p)
		} else {
			fmt.Println("on PATH: no (add the binary directory to PATH so installed hooks can find it, or re-run install)")
		}
	}
	st, err := openStore()
	if err != nil {
		fmt.Println("store: ERROR", err)
		return 1
	}
	defer st.Close()
	env := cliEnv("")
	g, _ := st.Gain(env.Project)
	ps := st.SourceStats(env.Project)
	gs := graph.GetStatus(st, env.Project, env.Root)
	fmt.Printf("project: %s (root %s)\n", env.Project, env.Root)
	fmt.Printf("gain (this project): %v commands · ~%v tokens saved · sources %d / chunks %d · recall %d\n", g.Commands, g.SavedTok, ps.Sources, ps.Chunks, st.RecallCount())
	ag, _ := st.Gain("")
	ahs := st.HookStats("")
	ass := st.SourceStats("")
	fmt.Printf("gain (all projects): %v commands · ~%v tokens saved · hook %d events ~%d B saved · %d sources / %d chunks\n",
		ag.Commands, ag.SavedTok, ahs.Events, ahs.SavedBytes, ass.Sources, ass.Chunks)
	fmt.Printf("graph: indexed=%v files=%d nodes=%d edges=%d\n", gs.Indexed, gs.Files, gs.Nodes, gs.Edges)
	home, _ := os.UserHomeDir()
	check := func(ok bool, label string) {
		mark := "OK  "
		if !ok {
			mark = "MISS"
		}
		fmt.Printf("  [%s] %s\n", mark, label)
	}
	// OpenCode
	pluginV2 := filepath.Join(home, ".config", "opencode", "plugins", "tokensave", "index.js")
	pluginV1 := filepath.Join(home, ".config", "opencode", "plugins", "tokensave.js")
	_, perr := os.Stat(pluginV2)
	if perr != nil {
		_, perr = os.Stat(pluginV1)
	}
	check(perr == nil, "OpenCode plugin: "+filepath.Dir(pluginV2))
	ocfg, _ := os.ReadFile(filepath.Join(home, ".config", "opencode", "opencode.json"))
	check(strings.Contains(string(ocfg), `"tokensave"`), "OpenCode config has tokensave plugin/mcp: ~/.config/opencode/opencode.json")
	// Claude Code
	cset, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	check(strings.Contains(string(cset), "hook claude"), "Claude Code hooks in ~/.claude/settings.json")
	cmdmd, _ := os.ReadFile(filepath.Join(home, ".claude", "CLAUDE.md"))
	check(strings.Contains(string(cmdmd), "tokensave:start"), "Claude Code guidance in ~/.claude/CLAUDE.md")
	hasMCP := false
	if claudeBin, err := exec.LookPath("claude"); err == nil {
		if out, err := exec.Command(claudeBin, "mcp", "list").CombinedOutput(); err == nil {
			hasMCP = strings.Contains(string(out), "tokensave")
		}
	}
	check(hasMCP, "Claude Code MCP server `tokensave` registered (claude mcp list)")
	return 0
}

// keep acp import referenced for documentation/tests.
var _ = acp.DefaultConfig
