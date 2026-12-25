package filter

import (
	"fmt"
	"strings"
	"testing"
)

func TestBuiltinsApply(t *testing.T) {
	// git status
	f := ByName("git-status")
	if f == nil {
		t.Fatal("git-status filter missing")
	}
	in := "# branch info\nOn branch main\nYour branch is up to date with 'origin/main'.\n\nChanges not staged for commit:\n\tmodified:   internal/a.go\n\tmodified:   internal/b.go\n\nUntracked files:\n\tnew.go\n"
	out := f.Apply(in)
	if !strings.Contains(out, "branch: main") || !strings.Contains(out, "M internal/a.go") || !strings.Contains(out, "?? new.go") {
		t.Fatalf("unexpected git-status output:\n%s", out)
	}
	// go test pass-only collapses
	gt := ByName("go-test")
	if gt == nil {
		t.Fatal("go-test missing")
	}
	passOnly := "ok  \ttokensave/internal/a\t0.01s\nok  \ttokensave/internal/b\t0.02s\n"
	out = gt.Apply(passOnly)
	if !strings.Contains(out, "passed") || strings.Contains(out, "0.01s") {
		t.Fatalf("pass-only not collapsed: %q", out)
	}
	// Reported pass count must be the true package count even when the list is shortened.
	var many strings.Builder
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&many, "ok  \ttokensave/internal/p%02d\t0.01s\n", i)
	}
	out = gt.Apply(many.String())
	if !strings.Contains(out, "ok: 10 packages passed") || !strings.Contains(out, "ok tokensave/internal/p09") {
		t.Fatalf("wrong pass count summary: %q", out)
	}
	fail := "--- FAIL: TestX (0.00s)\n    x_test.go:10: boom\nFAIL\ttokensave/internal/a\t0.01s\nok  \ttokensave/internal/b\t0.02s\n"
	out = gt.Apply(fail)
	if !strings.Contains(out, "FAIL: TestX") || !strings.Contains(out, "x_test.go:10: boom") {
		t.Fatalf("failure details lost: %q", out)
	}
	// verbose passing tests keep names; no-test packages stay visible
	verbose := "=== RUN   TestA\n--- PASS: TestA (0.00s)\n=== RUN   TestB\n--- PASS: TestB (0.00s)\nok  \ttokensave/internal/a\t0.03s\n?   \ttokensave/internal/b\t[no test files]\n"
	out = gt.Apply(verbose)
	if !strings.Contains(out, "1 packages passed, 1 no test files") || !strings.Contains(out, "ok tokensave/internal/a: TestA, TestB") || !strings.Contains(out, "? tokensave/internal/b [no test files]") {
		t.Fatalf("verbose pass info lost: %q", out)
	}
	// grep keeps locations and compacts func signatures; every match in a large file stays
	var big strings.Builder
	big.WriteString("internal/query.go:331:func Callees(st *store.Store, project, symbol string, limit int) ([]Call, error) {\n")
	for i := 0; i < 15; i++ {
		fmt.Fprintf(&big, "internal/big.go:%d:func Helper%02d(x int) error {\n", 100+i, i)
	}
	big.WriteString("internal/hooks_test.go:24:func TestOpenCodeBeforeAfter(t *testing.T) {\n")
	out = ByName("grep").Apply(big.String())
	for _, want := range []string{"331: func Callees", "114: func Helper14", "24: func TestOpenCodeBeforeAfter"} {
		if !strings.Contains(out, want) {
			t.Fatalf("grep lost %q:\n%s", want, out)
		}
	}
	// curl verbose stripped
	cf := ByName("curl")
	if cf == nil {
		t.Fatal("curl missing")
	}
	out = cf.Apply("* Trying 1.2.3.4:443...\n* Connected to example.com\n< HTTP/2 200\n> GET / HTTP/2\nhello body\n")
	if strings.Contains(out, "Trying") || !strings.Contains(out, "hello body") {
		t.Fatalf("curl output: %q", out)
	}
	// never worse: empty filter output falls back to raw in runner (Apply may return "")
	_ = strings.TrimSpace
}
