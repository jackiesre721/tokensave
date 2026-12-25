// Package runner executes shell commands, applies output filters and records
// token-savings telemetry.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"tokensave/internal/filter"
	"tokensave/internal/quality"
	"tokensave/internal/store"
	"tokensave/internal/traces"
)

// Options controls a single filtered run.
type Options struct {
	Project    string
	Agent      string
	MaxInline  int // cap for filtered output kept inline (0 = default 8000)
	RecallMin  int // raw output size above which the original is stored (0 = 1500)
	NoFilter   bool
	NoHistory  bool
	Timeout    time.Duration
	FilterName string
	NoIndex    bool
	WorkingDir string
	TraceID    string
}

// Result describes a finished run.
type Result struct {
	Command    string `json:"command"`
	Output     string `json:"output"`
	ExitCode   int    `json:"exitCode"`
	RawBytes   int    `json:"rawBytes"`
	OutBytes   int    `json:"outBytes"`
	FilterName string `json:"filter,omitempty"`
	RecallHash string `json:"recallHash,omitempty"`
	ExecMs     int64  `json:"execMs"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// Shell returns the shell used to execute commands.
func Shell() string {
	return "bash"
}

// ExecRaw runs a command through bash and returns combined output and exit code.
func ExecRaw(ctx context.Context, cmd, dir string) (string, int, error) {
	c := exec.CommandContext(ctx, Shell(), "-c", cmd)
	if dir != "" {
		c.Dir = dir
	}
	var buf bytes.Buffer
	c.Stdout = &buf
	c.Stderr = &buf
	err := c.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			return buf.String(), 1, err
		}
	}
	return buf.String(), code, nil
}

// Run executes cmd, filters the output and records history. st may be nil.
func Run(st *store.Store, cmd string, opts Options) Result {
	if opts.MaxInline <= 0 {
		opts.MaxInline = 8000
	}
	if opts.RecallMin <= 0 {
		opts.RecallMin = 1500
	}
	ctx := context.Background()
	var cancel context.CancelFunc
	if opts.Timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	start := time.Now()
	raw, code, err := ExecRaw(ctx, cmd, opts.WorkingDir)
	if err != nil && raw == "" {
		raw = "tokensave: " + err.Error() + "\n"
		code = 1
	}
	rawBytes := len(raw)

	var f *filter.Filter
	if !opts.NoFilter {
		if opts.FilterName != "" {
			f = filter.ByName(opts.FilterName)
		} else {
			f = filter.Lookup(cmd)
		}
	}
	out := raw
	used := ""
	if f != nil {
		filt := f.Apply(raw)
		// never-worse guard: keep the original when filtering did not shrink it
		if len(filt) < len(raw) && strings.TrimSpace(filt) != "" {
			out = filt
			used = f.Name
		}
	}
	// Lossless cleanup: ANSI, CRLF, trailing spaces, pretty JSON compaction,
	// blank-line runs. Only apply when it shrinks the output.
	if cleaned := filter.CleanOutput(out); len(cleaned) < len(out) {
		out = cleaned
	}

	// Store the original when it is large enough to be worth recalling.
	hash := ""
	if st != nil && rawBytes >= opts.RecallMin && rawBytes > len(out) {
		if h, err := st.PutRecall(cmd, filter.RedactSecrets(raw)); err == nil {
			hash = h
		}
	}

	truncated := false
	if len(out) > opts.MaxInline {
		cut := out[:opts.MaxInline]
		if i := strings.LastIndexByte(cut, '\n'); i > opts.MaxInline/2 {
			cut = cut[:i+1]
		}
		out = cut + fmt.Sprintf("\n... (output truncated at %d bytes of %d)\n", len(cut), len(out))
		truncated = true
	}
	if hash != "" {
		withHint := strings.TrimRight(out, "\n") + fmt.Sprintf("\n[tokensave recall %s — full %d-byte output: `tokensave recall %s`]", hash, rawBytes, hash)
		if len(withHint) < rawBytes {
			out = withHint
		} else {
			// Adding the recall hint would make the output larger than raw:
			// keep the original output untouched (never-worse guarantee).
			out = raw
			hash = ""
		}
	} else if truncated {
		// ensure raw can still be recovered
		if st != nil {
			if h, err := st.PutRecall(cmd, filter.RedactSecrets(raw)); err == nil {
				hash = h
				out = strings.TrimRight(out, "\n") + fmt.Sprintf("\n[tokensave recall %s — full %d-byte output: `tokensave recall %s`]", hash, rawBytes, hash)
			}
		}
	}

	ms := time.Since(start).Milliseconds()
	res := Result{
		Command:    cmd,
		Output:     out,
		ExitCode:   code,
		RawBytes:   rawBytes,
		OutBytes:   len(out),
		FilterName: used,
		RecallHash: hash,
		ExecMs:     ms,
		Truncated:  truncated,
	}
	if st != nil && opts.TraceID != "" {
		saved := rawBytes - len(out)
		if saved < 0 {
			saved = 0
		}
		q := quality.Check(raw, out)
		attrs := map[string]any{
			"command": cmd, "filter": used, "raw_bytes": rawBytes, "output_bytes": len(out),
			"saved_bytes": saved, "saved_tokens": saved / 4, "exit_code": code, "exec_ms": ms,
			"recall_hash": hash, "truncated": truncated,
		}
		for k, v := range q.Attrs() {
			attrs[k] = v
		}
		traces.Record(st, traces.Meta{TraceID: opts.TraceID, Project: opts.Project, Agent: opts.Agent, Tool: "shell"},
			traces.Span{Name: "filter.run", StartNs: start.UnixNano(), EndNs: time.Now().UnixNano(), Attrs: attrs})
	}
	if st != nil && !opts.NoHistory {
		saved := rawBytes - len(out)
		if saved < 0 {
			saved = 0
		}
		_ = st.AddHistory(store.HistoryRow{
			Project:  opts.Project,
			Agent:    opts.Agent,
			Original: cmd,
			RunCmd:   "tokensave run",
			RawBytes: rawBytes,
			OutBytes: len(out),
			Saved:    saved / 4,
			ExecMS:   ms,
		})
	}
	return res
}
