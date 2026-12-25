// Package sandbox runs ad-hoc code snippets in local language runtimes and
// returns their combined output.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// ExecResult is the raw result of running a snippet.
type ExecResult struct {
	Language   string `json:"language"`
	Output     string `json:"output"`
	ExitCode   int    `json:"exitCode"`
	RawBytes   int    `json:"rawBytes"`
	DurationMs int64  `json:"durationMs"`
}

// SupportedLanguages lists accepted language names.
var SupportedLanguages = []string{"python", "node", "bash", "ruby", "php", "perl", "go"}

// Run executes code for the given language. dir is the working directory
// (defaults to cwd). timeout is clamped to [1s, 600s].
func Run(ctx context.Context, language, code, dir string, timeout time.Duration) (ExecResult, error) {
	lang := strings.ToLower(strings.TrimSpace(language))
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if timeout > 600*time.Second {
		timeout = 600 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	cleanup := func() {}
	switch lang {
	case "python", "python3", "py":
		lang = "python"
		cmd = exec.CommandContext(ctx, "python3", "-")
		cmd.Stdin = strings.NewReader(code)
	case "node", "js", "javascript", "typescript":
		lang = "node"
		cmd = exec.CommandContext(ctx, "node", "-")
		cmd.Stdin = strings.NewReader(code)
	case "bash", "sh", "shell":
		lang = "bash"
		cmd = exec.CommandContext(ctx, "bash", "-s")
		cmd.Stdin = strings.NewReader(code)
	case "ruby":
		cmd = exec.CommandContext(ctx, "ruby")
		cmd.Stdin = strings.NewReader(code)
	case "php":
		cmd = exec.CommandContext(ctx, "php")
		cmd.Stdin = strings.NewReader(code)
	case "perl":
		cmd = exec.CommandContext(ctx, "perl", "-")
		cmd.Stdin = strings.NewReader(code)
	case "go", "golang":
		lang = "go"
		tmp, err := os.MkdirTemp("", "tokensave-go-*")
		if err != nil {
			return ExecResult{}, err
		}
		cleanup = func() { os.RemoveAll(tmp) }
		src := code
		if !strings.Contains(src, "package ") {
			src = "package main\n\n" + src
		}
		f := filepath.Join(tmp, "main.go")
		if err := os.WriteFile(f, []byte(src), 0o644); err != nil {
			cleanup()
			return ExecResult{}, err
		}
		cmd = exec.CommandContext(ctx, "go", "run", f)
	default:
		return ExecResult{}, fmt.Errorf("unsupported language %q (supported: %s)", language, strings.Join(SupportedLanguages, ", "))
	}
	defer cleanup()
	if dir == "" {
		dir, _ = os.Getwd()
	}
	cmd.Dir = dir

	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	start := time.Now()
	err := cmd.Run()
	ms := time.Since(start).Milliseconds()
	code0 := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code0 = ee.ExitCode()
		} else if ctx.Err() == context.DeadlineExceeded {
			code0 = 124
			buf.WriteString("\n[tokensave: execution timed out]")
		} else {
			code0 = 1
			buf.WriteString("\n" + err.Error())
		}
	}
	out := buf.String()
	return ExecResult{
		Language:   lang,
		Output:     out,
		ExitCode:   code0,
		RawBytes:   len(out),
		DurationMs: ms,
	}, nil
}

// DetectLanguage guesses a language from code when omitted.
func DetectLanguage(code string) string {
	c := strings.TrimSpace(code)
	switch {
	case strings.HasPrefix(c, "#!"):
		line := strings.SplitN(c, "\n", 2)[0]
		switch {
		case strings.Contains(line, "python"):
			return "python"
		case strings.Contains(line, "node"):
			return "node"
		case strings.Contains(line, "bash"), strings.Contains(line, "sh"):
			return "bash"
		case strings.Contains(line, "ruby"):
			return "ruby"
		}
	case strings.HasPrefix(c, "package main"), strings.Contains(c, "func main("):
		return "go"
	}
	return "python"
}
