package hooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"tokensave/internal/store"
)

// extractText pulls the human-readable output text out of the various shapes
// hosts use for tool responses.
func extractText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		var parts []string
		for _, x := range t {
			if s := extractText(x); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, k := range []string{"output", "stdout", "content", "text", "result", "body"} {
			if x, ok := t[k]; ok {
				if s := extractText(x); s != "" {
					if k == "stdout" {
						if e, ok := t["stderr"]; ok {
							if es := extractText(e); es != "" {
								s += "\n" + es
							}
						}
					}
					return s
				}
			}
		}
	}
	return ""
}

func absRoot(dir string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if a, err := filepath.Abs(dir); err == nil {
		return a
	}
	return dir
}

// ProjectName returns the project name for a directory (walking up to the
// nearest repository marker).
func ProjectName(dir string) string { return projectName(absRoot(dir)) }

func projectName(root string) string {
	// Walk up looking for a project marker, so session-level dirs map to the
	// repo root.
	d := root
	for i := 0; i < 6; i++ {
		for _, marker := range []string{".git", "go.mod", "package.json", "Cargo.toml", "pyproject.toml"} {
			if _, err := os.Stat(filepath.Join(d, marker)); err == nil {
				return filepath.Base(d)
			}
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return filepath.Base(root)
}

// OpenCodeHook handles the stdin JSON of `tokensave hook opencode <event>` and
// returns the stdout JSON (empty string = no output).
func OpenCodeHook(st *store.Store, event string, raw []byte) string {
	var in struct {
		Event      string         `json:"event"`
		Tool       string         `json:"tool"`
		Session    string         `json:"session"`
		CallID     string         `json:"callID"`
		ID         string         `json:"id"`
		MessageID  string         `json:"messageID"`
		AgentID    string         `json:"agentID"`
		Args       map[string]any `json:"args"`
		Output     any            `json:"output"`
		Agent      string         `json:"agent"`
		Directory  string         `json:"directory"`
		Items      []ContextItem  `json:"items"`
		Reasonings []ContextItem  `json:"reasonings"`
	}
	_ = json.Unmarshal(raw, &in)
	if event == "" {
		event = in.Event
	}
	root := absRoot(firstNonEmpty(in.Directory, inferRoot(in.Args)))
	callID := in.CallID
	if callID == "" {
		callID = in.ID
	}
	hc := BatchContext{
		Project: projectName(root), Root: root, Agent: "opencode", Session: in.Session,
		Tool: in.Tool, CallID: callID, MessageID: in.MessageID, Args: in.Args, Event: event,
	}
	var out any
	switch event {
	case "before":
		out = HandleBefore(st, hc)
	case "after":
		hc.Text = extractText(in.Output)
		if hc.Text == "" {
			return ""
		}
		out = HandleAfter(st, hc)
	case "context":
		out = HandleContext(st, ContextRequest{Session: in.Session, Directory: in.Directory, Agent: in.Agent, Items: in.Items, Reasonings: in.Reasonings})
	case "system":
		out = map[string]any{"text": SystemPrompt()}
	default:
		return ""
	}
	b, err := json.Marshal(out)
	if err != nil {
		return `{"action":"allow"}`
	}
	return string(b)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// inferRoot recovers the working directory from tool arguments when the host
// plugin does not provide one (OpenCode v2 setup context has no directory).
func inferRoot(args map[string]any) string {
	for _, k := range []string{"workdir", "cwd", "directory", "path", "filePath", "file_path"} {
		if v, ok := args[k].(string); ok && strings.HasPrefix(v, "/") {
			if fi, err := os.Stat(v); err == nil {
				if fi.IsDir() {
					return v
				}
				return filepath.Dir(v)
			}
		}
	}
	if cmd, ok := args["command"].(string); ok {
		fields := strings.Fields(cmd)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "cd" && strings.HasPrefix(fields[i+1], "/") {
				if fi, err := os.Stat(fields[i+1]); err == nil && fi.IsDir() {
					return fields[i+1]
				}
			}
			if strings.HasPrefix(fields[i], "cd=") || strings.HasPrefix(fields[i], "workdir=") {
				dir := strings.Trim(fields[i][strings.Index(fields[i], "=")+1:], `"'`)
				if strings.HasPrefix(dir, "/") {
					return dir
				}
			}
		}
	}
	return ""
}

// ClaudeHook handles the stdin JSON of `tokensave hook claude <event>` and
// returns stdout JSON (empty string = no output / allow).
func ClaudeHook(st *store.Store, event string, raw []byte) string {
	var in struct {
		HookEventName string         `json:"hook_event_name"`
		ToolName      string         `json:"tool_name"`
		ToolInput     map[string]any `json:"tool_input"`
		ToolResponse  any            `json:"tool_response"`
		SessionID     string         `json:"session_id"`
		Cwd           string         `json:"cwd"`
		ToolUseID     string         `json:"tool_use_id"`
	}
	_ = json.Unmarshal(raw, &in)
	if event == "" {
		event = in.HookEventName
	}
	root := absRoot(in.Cwd)
	hc := BatchContext{
		Project: projectName(root), Root: root, Agent: "claude-code", Session: in.SessionID,
		Tool: in.ToolName, CallID: in.ToolUseID, Args: in.ToolInput, Event: event,
	}
	switch strings.ToLower(event) {
	case "pretooluse", "before":
		res := HandleBefore(st, hc)
		switch res["action"] {
		case "rewrite":
			out := map[string]any{
				"hookSpecificOutput": map[string]any{
					"hookEventName":            "PreToolUse",
					"permissionDecision":       "allow",
					"permissionDecisionReason": res["reason"],
					"updatedInput":             res["args"],
				},
			}
			b, _ := json.Marshal(out)
			return string(b)
		case "deny":
			out := map[string]any{
				"hookSpecificOutput": map[string]any{
					"hookEventName":            "PreToolUse",
					"permissionDecision":       "deny",
					"permissionDecisionReason": res["reason"],
				},
			}
			b, _ := json.Marshal(out)
			return string(b)
		}
		return ""
	case "posttooluse", "after":
		hc.Text = extractText(in.ToolResponse)
		if hc.Text == "" {
			return ""
		}
		// Claude Code PostToolUse cannot replace the tool output; returning a
		// digest as additionalContext would keep the original output and add
		// more tokens on top. Index silently (IndexOnly) so ts_search works
		// without recording fake savings.
		hc.IndexOnly = true
		_ = HandleAfter(st, hc)
		return ""
	case "sessionstart":
		out := map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "SessionStart",
				"additionalContext": SystemPrompt(),
			},
		}
		b, _ := json.Marshal(out)
		return string(b)
	}
	return ""
}

// DebugString is a small helper for CLI diagnostics.
func DebugString(v any) string { return fmt.Sprintf("%v", v) }
