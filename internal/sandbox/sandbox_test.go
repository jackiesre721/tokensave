package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRun(t *testing.T) {
	ctx := context.Background()
	r, err := Run(ctx, "python", "print('hello', 40+2)", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode != 0 || !strings.Contains(r.Output, "hello 42") || r.DurationMs < 0 {
		t.Fatalf("python: %+v", r)
	}
	r, _ = Run(ctx, "python", "import sys; print('oops'); sys.exit(3)", t.TempDir(), 0)
	if r.ExitCode != 3 || !strings.Contains(r.Output, "oops") {
		t.Fatalf("fail exit: %+v", r)
	}
	// go
	r, _ = Run(ctx, "go", "package main\nimport \"fmt\"\nfunc main(){ fmt.Println(\"go works\") }\n", t.TempDir(), 60*time.Second)
	if r.ExitCode != 0 || !strings.Contains(r.Output, "go works") {
		t.Fatalf("go: %+v", r)
	}
	// timeout
	start := time.Now()
	r, _ = Run(ctx, "python", "import time; time.sleep(5)", t.TempDir(), 700*time.Millisecond)
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout not enforced: %v", time.Since(start))
	}
	// DetectLanguage
	if got := DetectLanguage("#!/usr/bin/env python3\nprint(1)"); got != "python" {
		t.Errorf("DetectLanguage likely python, got %q", got)
	}
}
