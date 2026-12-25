// Package app provides shared paths and lightweight config for tokensave.
package app

import (
	"os"
	"path/filepath"
	"strings"
)

const Version = "0.1.0"

// DataDir returns the tokensave data directory (TOKENSAVE_DATA_DIR overrides ~/.tokensave).
func DataDir() string {
	if d := os.Getenv("TOKENSAVE_DATA_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".tokensave"
	}
	return filepath.Join(home, ".tokensave")
}

func DBPath() string {
	return filepath.Join(DataDir(), "tokensave.db")
}

// ProjectRoot finds the git root for dir, falling back to the cleaned absolute path.
func ProjectRoot(dir string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	cur := abs
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		cur = parent
	}
}

// ProjectKey is a short stable identifier for a project root.
func ProjectKey(root string) string {
	clean := filepath.Clean(root)
	clean = strings.TrimRight(clean, string(filepath.Separator))
	return clean
}

func Home() string {
	h, _ := os.UserHomeDir()
	return h
}

// AgentName returns the agent host inferred from env or "cli".
func AgentName() string {
	if a := os.Getenv("TOKENSAVE_AGENT"); a != "" {
		return a
	}
	return "cli"
}
