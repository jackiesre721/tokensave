package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, b)
	}
	return m
}

func TestInstallIdempotentPreservesSettings(t *testing.T) {
	home := t.TempDir()
	// isolate from a real `claude` CLI on PATH
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)

	// Pre-existing user config.
	ocDir := filepath.Join(home, ".config", "opencode")
	os.MkdirAll(ocDir, 0o755)
	existingOC := `{"theme":"dark","plugin":["other-plugin"],"mcp":{"other":{"type":"local","command":["x"]}}}`
	os.WriteFile(filepath.Join(ocDir, "opencode.json"), []byte(existingOC), 0o644)
	clDir := filepath.Join(home, ".claude")
	os.MkdirAll(clDir, 0o755)
	existingSettings := `{"model":"opus","hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"/usr/local/bin/other-guard"}]}]}}`
	os.WriteFile(filepath.Join(clDir, "settings.json"), []byte(existingSettings), 0o644)
	os.WriteFile(filepath.Join(clDir, "CLAUDE.md"), []byte("# My rules\n\n- be nice\n"), 0o644)

	// Dry run leaves everything untouched.
	plan, err := Install(Options{OpenCode: true, Claude: true, DryRun: true, Bin: "/opt/tokensave/bin/tokensave", Home: home})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Lines) == 0 {
		t.Fatal("dry run plan empty")
	}
	if _, err := os.Stat(filepath.Join(ocDir, "plugins", "tokensave", "index.js")); err == nil {
		t.Fatal("dry run wrote plugin")
	}

	// Real install.
	bin := "/opt/tokensave/bin/tokensave"
	if _, err := Install(Options{OpenCode: true, Claude: true, Bin: bin, Home: home}); err != nil {
		t.Fatal(err)
	}

	js, err := os.ReadFile(filepath.Join(ocDir, "plugins", "tokensave", "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), `const BIN = "/opt/tokensave/bin/tokensave"`) || !strings.Contains(string(js), "execute.before") || !strings.Contains(string(js), "tool.execute.before") {
		t.Fatalf("plugin content wrong:\n%s", js[:300])
	}
	oc := readJSON(t, filepath.Join(ocDir, "opencode.json"))
	if oc["theme"] != "dark" {
		t.Fatal("theme lost")
	}
	plugins := oc["plugin"].([]any)
	if len(plugins) != 2 || plugins[1] != "file://"+filepath.Join(ocDir, "plugins", "tokensave", "index.js") {
		t.Fatalf("plugins=%v", plugins)
	}
	mcp := oc["mcp"].(map[string]any)
	if _, ok := mcp["other"]; !ok {
		t.Fatal("other mcp lost")
	}
	ts := mcp["tokensave"].(map[string]any)
	cmd := ts["command"].([]any)
	if cmd[0] != bin || cmd[1] != "mcp" {
		t.Fatalf("mcp command=%v", cmd)
	}

	settings := readJSON(t, filepath.Join(clDir, "settings.json"))
	if settings["model"] != "opus" {
		t.Fatal("model lost")
	}
	hooks := settings["hooks"].(map[string]any)
	pre := hooks["PreToolUse"].([]any)
	if len(pre) != 2 {
		t.Fatalf("PreToolUse hooks=%v", pre)
	}
	// existing user hook preserved
	if !strings.Contains(mustJSON(pre[0]), "other-guard") {
		t.Fatalf("existing hook lost: %v", pre[0])
	}
	if !strings.Contains(mustJSON(pre[1]), bin+" hook claude") {
		t.Fatalf("tokensave hook missing: %v", pre[1])
	}
	if len(hooks["PostToolUse"].([]any)) != 1 || len(hooks["SessionStart"].([]any)) != 1 {
		t.Fatalf("hooks=%v", hooks)
	}
	md, _ := os.ReadFile(filepath.Join(clDir, "CLAUDE.md"))
	if !strings.Contains(string(md), "# My rules") || strings.Count(string(md), "<!-- tokensave:start -->") != 1 {
		t.Fatalf("CLAUDE.md:\n%s", md)
	}

	// Second run: no duplicates, plan reports already installed.
	plan2, err := Install(Options{OpenCode: true, Claude: true, Bin: bin, Home: home})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan2.Lines, "\n")
	for _, want := range []string{"plugin already registered", "mcp.tokensave already registered", "hooks already installed"} {
		if !strings.Contains(joined, want) {
			t.Errorf("second run missing %q in:\n%s", want, joined)
		}
	}
	oc2 := readJSON(t, filepath.Join(ocDir, "opencode.json"))
	if len(oc2["plugin"].([]any)) != 2 {
		t.Fatal("plugin duplicated")
	}
	settings2 := readJSON(t, filepath.Join(clDir, "settings.json"))
	if len(settings2["hooks"].(map[string]any)["PreToolUse"].([]any)) != 2 {
		t.Fatal("claude hook duplicated")
	}
	md2, _ := os.ReadFile(filepath.Join(clDir, "CLAUDE.md"))
	if strings.Count(string(md2), "<!-- tokensave:start -->") != 1 {
		t.Fatalf("CLAUDE.md section duplicated:\n%s", md2)
	}
	// backups created for pre-existing files
	if _, err := os.Stat(filepath.Join(clDir, "settings.json.tokensave.bak")); err != nil {
		t.Fatal("missing settings backup")
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestInstallOpenCodeV2(t *testing.T) {
	home := t.TempDir()
	ocDir := filepath.Join(home, ".config", "opencode")
	os.MkdirAll(ocDir, 0o755)
	existing := `{"plugins":["/old/plugins/other"],"plugin":["legacy-one"],"mcp":{}}`
	os.WriteFile(filepath.Join(ocDir, "opencode.json"), []byte(existing), 0o644)
	if _, err := Install(Options{OpenCode: true, Bin: "/bin/tokensave", Home: home}); err != nil {
		t.Fatal(err)
	}
	oc := readJSON(t, filepath.Join(ocDir, "opencode.json"))
	plugins := oc["plugins"].([]any)
	wantDir := filepath.Join(ocDir, "plugins", "tokensave")
	if len(plugins) != 2 || plugins[1] != wantDir {
		t.Fatalf("plugins=%v", plugins)
	}
	if _, ok := oc["plugin"]; !ok || len(oc["plugin"].([]any)) != 1 {
		t.Fatalf("v1 plugin array must be left untouched: %v", oc["plugin"])
	}
	js, err := os.ReadFile(filepath.Join(wantDir, "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(js), `const BIN = "/bin/tokensave"`) || !strings.Contains(string(js), "e.result.content") {
		t.Fatalf("v2 plugin content wrong")
	}
	// second run is idempotent
	if _, err := Install(Options{OpenCode: true, Bin: "/bin/tokensave", Home: home}); err != nil {
		t.Fatal(err)
	}
	oc2 := readJSON(t, filepath.Join(ocDir, "opencode.json"))
	if len(oc2["plugins"].([]any)) != 2 {
		t.Fatal("v2 plugin duplicated")
	}
}
