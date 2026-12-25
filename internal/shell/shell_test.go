package shell

import "testing"

func TestRewrite(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"git status", "tokensave run 'git status'", true},
		{"git diff HEAD~1", "tokensave run 'git diff HEAD~1'", true},
		{"ls -la", "tokensave run 'ls -la'", true},
		{"FOO=1 git log --oneline", "FOO=1 tokensave run 'git log --oneline'", true},
		{"cd /tmp && git status", "cd /tmp && tokensave run 'git status'", true},
		{"cat foo | grep bar", "cat foo | grep bar", false},
		{"git status > out.txt", "git status > out.txt", false},
		{"tokensave run 'git status'", "tokensave run 'git status'", false},
		{"rtk git status", "rtk git status", false},
		{"echo hello", "echo hello", false},
		{"go test ./...", "tokensave run 'go test ./...'", true},
		{"grep -rn TODO src/", "tokensave run 'grep -rn TODO src/'", true},
	}
	for _, c := range cases {
		got, ok := Rewrite(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("Rewrite(%q) = (%q,%v), want (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestSplitChain(t *testing.T) {
	segs, ops := SplitChain("cd x && git status || echo fail; ls")
	if len(segs) != 4 || len(ops) != 3 {
		t.Fatalf("got segs=%q ops=%q", segs, ops)
	}
	if ops[0] != "&&" || ops[1] != "||" || ops[2] != ";" {
		t.Fatalf("ops=%q", ops)
	}
	// Quoted operator stays inside the segment.
	segs, _ = SplitChain(`grep "a && b" file`)
	if len(segs) != 1 {
		t.Fatalf("quoted operator split: %q", segs)
	}
}
