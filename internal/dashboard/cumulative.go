package dashboard

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// cumulativeStats estimates savings across the whole multi-turn session: a
// compressed tool output is not sent once, it is resent in every later LLM
// request of the same session until the session ends or the context is
// compacted. For each trace we multiply its one-shot saved tokens by the number
// of assistant requests recorded after it in the same session.
//
// Request timestamps come from OpenCode's local SQLite DB
// (~/.local/share/opencode/opencode.db, table session_message) and Claude Code
// transcripts (~/.claude/projects/*/<session>.jsonl). If a session has no
// request data we fall back to a multiplier of 1 (the one-shot saving) so the
// estimate never invents savings.
type cumulativeStats struct {
	Available              bool    `json:"available"`
	OneShotTokens          int64   `json:"oneShotTraceTokens"`
	EstimatedTotalTokens   int64   `json:"estimatedTotalTokens"`
	FilterCumulativeTokens int64   `json:"filterCumulativeTokens"`
	HookCumulativeTokens   int64   `json:"hookCumulativeTokens"`
	TotalTokens            int64   `json:"totalSessionTokens"`
	ContextTokens          int64   `json:"totalContextTokens"`
	ActiveContextTokens    int64   `json:"activeContextTokens"`
	AddedContextTokens     int64   `json:"addedContextTokens"`
	ActiveSince            string  `json:"activeSince"`
	OutputTokens           int64   `json:"totalOutputTokens"`
	SessionCostUSD         float64 `json:"sessionCostUsd"`
	ActiveCostUSD          float64 `json:"activeCostUsd"`
	EstimatedSavedCostUSD  float64 `json:"estimatedSavedCostUsd"`
	CumulativeSavedPct     float64 `json:"cumulativeSavedPct"`
	AverageMultiplier      float64 `json:"averageMultiplier"`
	MatchedSessions        int     `json:"matchedSessions"`
	TotalSessions          int     `json:"totalSessions"`
	RequestsAnalyzed       int     `json:"requestsAnalyzed"`
	Source                 string  `json:"source"`
	Note                   string  `json:"note"`
}

func opencodeDBPath() string {
	if p := os.Getenv("TOKENSAVE_OPENCODE_DB"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

func claudeProjectsDir() string {
	if p := os.Getenv("TOKENSAVE_CLAUDE_PROJECTS"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "projects")
}

type savedTrace struct {
	session   string
	endMs     int64
	filterTok int64
	hookTok   int64
}

// loadSavedTraces returns one-shot saved tokens per trace that actually saved
// something, using the same span math as the dashboard trace summary.
func (s *Server) loadSavedTraces(project string) []savedTrace {
	rows, err := s.ST.DB.Query(`SELECT trace_id, COALESCE(session,''), COALESCE(started_ns,0), COALESCE(ended_ns,0)
		FROM traces WHERE (?='' OR project=?)`, project, project)
	if err != nil {
		return nil
	}
	type info struct {
		session string
		ns      int64
	}
	byID := map[string]info{}
	for rows.Next() {
		var id, sess string
		var st, en int64
		if rows.Scan(&id, &sess, &st, &en) != nil {
			continue
		}
		if en <= 0 {
			en = st
		}
		byID[id] = info{session: sess, ns: en}
	}
	rows.Close()
	if len(byID) == 0 {
		return nil
	}
	spRows, err := s.ST.DB.Query(`SELECT sp.trace_id, sp.name, COALESCE(sp.attrs,'{}')
		FROM trace_spans sp JOIN traces t ON t.trace_id=sp.trace_id
		WHERE sp.name IN ('filter.run','hook.after') AND (?='' OR t.project=?)`, project, project)
	if err != nil {
		return nil
	}
	defer spRows.Close()
	filterBytes := map[string]int{}
	hookBytes := map[string]int{}
	for spRows.Next() {
		var tid, name, attrsRaw string
		if spRows.Scan(&tid, &name, &attrsRaw) != nil {
			continue
		}
		if _, ok := byID[tid]; !ok {
			continue
		}
		var attrs map[string]any
		_ = json.Unmarshal([]byte(attrsRaw), &attrs)
		switch name {
		case "filter.run":
			filterBytes[tid] += attrInt(attrs, "raw_bytes") - attrInt(attrs, "output_bytes")
		case "hook.after":
			hookBytes[tid] += attrInt(attrs, "input_bytes") - attrInt(attrs, "returned_bytes")
		}
	}
	out := make([]savedTrace, 0, len(filterBytes)+len(hookBytes))
	for tid, inf := range byID {
		ft := int64(filterBytes[tid] / 4)
		ht := int64(hookBytes[tid] / 4)
		if ft < 0 {
			ft = 0
		}
		if ht < 0 {
			ht = 0
		}
		if ft == 0 && ht == 0 {
			continue
		}
		out = append(out, savedTrace{session: inf.session, endMs: inf.ns / 1_000_000, filterTok: ft, hookTok: ht})
	}
	return out
}

// opencodeRequestTimes returns sorted assistant-request timestamps (unix ms)
// per session, read-only, for the requested sessions only.
func opencodeRequestTimes(sessions []string) (map[string][]int64, int) {
	path := opencodeDBPath()
	if _, err := os.Stat(path); err != nil || len(sessions) == 0 {
		return nil, 0
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return nil, 0
	}
	defer db.Close()
	out := map[string][]int64{}
	total := 0
	const chunk = 40
	for start := 0; start < len(sessions); start += chunk {
		end := start + chunk
		if end > len(sessions) {
			end = len(sessions)
		}
		part := sessions[start:end]
		ph := make([]string, len(part))
		args := make([]any, len(part))
		for i, sid := range part {
			ph[i] = "?"
			args[i] = sid
		}
		q := `SELECT session_id, time_created FROM session_message
			WHERE type='assistant' AND session_id IN (` + strings.Join(ph, ",") + `)`
		rows, err := db.Query(q, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var sid string
			var ts int64
			if rows.Scan(&sid, &ts) != nil || ts <= 0 {
				continue
			}
			// OpenCode stores milliseconds; guard against seconds.
			if ts < 1_000_000_000_000 {
				ts *= 1000
			}
			out[sid] = append(out[sid], ts)
			total++
		}
		rows.Close()
	}
	for sid := range out {
		sort.Slice(out[sid], func(i, j int) bool { return out[sid][i] < out[sid][j] })
	}
	return out, total
}

// claudeRequestTimes parses Claude Code transcript JSONL files for the given
// session ids. Multiple assistant lines can belong to one API response (one per
// content block), so entries are deduplicated by request id / message id /
// timestamp.
func claudeRequestTimes(sessions []string) (map[string][]int64, int) {
	dir := claudeProjectsDir()
	if _, err := os.Stat(dir); err != nil || len(sessions) == 0 {
		return nil, 0
	}
	out := map[string][]int64{}
	total := 0
	for _, sid := range sessions {
		matches, _ := filepath.Glob(filepath.Join(dir, "*", sid+".jsonl"))
		if len(matches) == 0 {
			continue
		}
		seen := map[string]bool{}
		var times []int64
		for _, file := range matches {
			f, err := os.Open(file)
			if err != nil {
				continue
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
			for sc.Scan() {
				line := sc.Bytes()
				var rec struct {
					Type      string `json:"type"`
					Timestamp string `json:"timestamp"`
					RequestID string `json:"requestId"`
					Message   struct {
						ID string `json:"id"`
					} `json:"message"`
				}
				if json.Unmarshal(line, &rec) != nil || rec.Type != "assistant" || rec.Timestamp == "" {
					continue
				}
				key := rec.RequestID
				if key == "" {
					key = rec.Message.ID
				}
				if key == "" {
					key = rec.Timestamp
				}
				if seen[key] {
					continue
				}
				ts, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
				if err != nil {
					continue
				}
				seen[key] = true
				times = append(times, ts.UnixMilli())
				total++
			}
			f.Close()
		}
		if len(times) > 0 {
			sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
			out[sid] = times
		}
	}
	return out, total
}

type tokenTotals struct {
	context int64
	output  int64
	cost    float64
}

// opencodeSessionTokens sums per-session token usage from OpenCode's
// session_v2 aggregate columns.
func opencodeSessionTokens(sessions []string) map[string]tokenTotals {
	path := opencodeDBPath()
	if _, err := os.Stat(path); err != nil || len(sessions) == 0 {
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return nil
	}
	defer db.Close()
	out := map[string]tokenTotals{}
	const chunk = 40
	for start := 0; start < len(sessions); start += chunk {
		end := start + chunk
		if end > len(sessions) {
			end = len(sessions)
		}
		part := sessions[start:end]
		ph := make([]string, len(part))
		args := make([]any, len(part))
		for i, sid := range part {
			ph[i] = "?"
			args[i] = sid
		}
		q := `SELECT id, COALESCE(tokens_input,0), COALESCE(tokens_cache_read,0),
			COALESCE(tokens_cache_write,0), COALESCE(tokens_output,0), COALESCE(tokens_reasoning,0),
			COALESCE(cost,0)
			FROM session_v2 WHERE id IN (` + strings.Join(ph, ",") + `)`
		rows, err := db.Query(q, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var sid string
			var inp, cr, cw, outp, reas int64
			var cost float64
			if rows.Scan(&sid, &inp, &cr, &cw, &outp, &reas, &cost) != nil {
				continue
			}
			out[sid] = tokenTotals{context: inp + cr + cw, output: outp + reas, cost: cost}
		}
		rows.Close()
	}
	return out
}

// claudeSessionTokens sums token usage from Claude Code transcripts, deduped
// by request/message id like the request-time parser.
func claudeSessionTokens(sessions []string) map[string]tokenTotals {
	dir := claudeProjectsDir()
	if _, err := os.Stat(dir); err != nil || len(sessions) == 0 {
		return nil
	}
	out := map[string]tokenTotals{}
	for _, sid := range sessions {
		matches, _ := filepath.Glob(filepath.Join(dir, "*", sid+".jsonl"))
		if len(matches) == 0 {
			continue
		}
		seen := map[string]bool{}
		var tot tokenTotals
		for _, file := range matches {
			f, err := os.Open(file)
			if err != nil {
				continue
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
			for sc.Scan() {
				var rec struct {
					Type      string `json:"type"`
					Timestamp string `json:"timestamp"`
					RequestID string `json:"requestId"`
					Message   struct {
						ID    string `json:"id"`
						Usage struct {
							InputTokens         int64 `json:"input_tokens"`
							OutputTokens        int64 `json:"output_tokens"`
							CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
							CacheReadTokens     int64 `json:"cache_read_input_tokens"`
						} `json:"usage"`
					} `json:"message"`
				}
				if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "assistant" || rec.Timestamp == "" {
					continue
				}
				key := rec.RequestID
				if key == "" {
					key = rec.Message.ID
				}
				if key == "" {
					key = rec.Timestamp
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				u := rec.Message.Usage
				tot.context += u.InputTokens + u.CacheCreationTokens + u.CacheReadTokens
				tot.output += u.OutputTokens
			}
			f.Close()
		}
		if tot.context > 0 || tot.output > 0 {
			out[sid] = tot
		}
	}
	return out
}

// projectSessionStarts returns the earliest trace time (unix ms) per session
// for the project. Only requests after this point can carry tokensave savings.
func (s *Server) projectSessionStarts(project string) map[string]int64 {
	rows, err := s.ST.DB.Query(`SELECT session, MIN(COALESCE(started_ns,0)) FROM traces
		WHERE session<>'' AND (?='' OR project=?) GROUP BY session`, project, project)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var sid string
		var ns int64
		if rows.Scan(&sid, &ns) == nil && sid != "" && ns > 0 {
			out[sid] = ns / 1_000_000
		}
	}
	return out
}

func opencodeActiveContextTokens(sessions []string, starts map[string]int64) int64 {
	path := opencodeDBPath()
	if _, err := os.Stat(path); err != nil || len(sessions) == 0 {
		return 0
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return 0
	}
	defer db.Close()
	var total int64
	const q = `SELECT COALESCE(SUM(
		COALESCE(json_extract(data,'$.tokens.input'),0) +
		COALESCE(json_extract(data,'$.tokens.cache.read'),0) +
		COALESCE(json_extract(data,'$.tokens.cache.write'),0)),0)
		FROM session_message WHERE session_id=? AND type='assistant' AND time_created>=?`
	for _, sid := range sessions {
		cut := starts[sid]
		if cut <= 0 {
			continue
		}
		var n int64
		if db.QueryRow(q, sid, cut).Scan(&n) == nil {
			total += n
		}
	}
	return total
}

// opencodeActiveCostUSD sums the recorded cost of assistant requests after the
// session's tokensave start time.
func opencodeActiveCostUSD(sessionID string, startMs int64) float64 {
	if sessionID == "" || startMs <= 0 {
		return 0
	}
	path := opencodeDBPath()
	if _, err := os.Stat(path); err != nil {
		return 0
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return 0
	}
	defer db.Close()
	var cost float64
	_ = db.QueryRow(`SELECT COALESCE(SUM(COALESCE(json_extract(data,'$.cost'),0)),0)
		FROM session_message WHERE session_id=? AND type='assistant' AND time_created>=?`,
		sessionID, startMs).Scan(&cost)
	return cost
}

// opencodeAddedContextTokens measures context that grew after tokensave was
// enabled: the baseline context that already existed before activation is
// excluded, and each compaction drop resets the baseline. This is the fair
// denominator for "how much of the post-activation context did tokensave save".
func opencodeAddedContextTokens(sessions []string, starts map[string]int64) int64 {
	path := opencodeDBPath()
	if _, err := os.Stat(path); err != nil || len(sessions) == 0 {
		return 0
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
	if err != nil {
		return 0
	}
	defer db.Close()
	const q = `SELECT COALESCE(json_extract(data,'$.tokens.input'),0) +
		COALESCE(json_extract(data,'$.tokens.cache.read'),0) +
		COALESCE(json_extract(data,'$.tokens.cache.write'),0)
		FROM session_message WHERE session_id=? AND type='assistant' AND time_created>=?
		ORDER BY time_created`
	var total int64
	for _, sid := range sessions {
		cut := starts[sid]
		if cut <= 0 {
			continue
		}
		rows, err := db.Query(q, sid, cut)
		if err != nil {
			continue
		}
		started := false
		var base, prev int64
		for rows.Next() {
			var ctx int64
			if rows.Scan(&ctx) != nil {
				continue
			}
			if !started {
				started = true
				base, prev = ctx, ctx
				continue
			}
			if ctx < prev*3/4 {
				// Context was compacted: treat the remaining context as the
				// pre-existing baseline again.
				base = ctx
			} else if ctx > base {
				total += ctx - base
				base = ctx
			}
			prev = ctx
		}
		rows.Close()
	}
	return total
}

func claudeActiveContextTokens(sessions []string, starts map[string]int64) int64 {
	dir := claudeProjectsDir()
	if _, err := os.Stat(dir); err != nil || len(sessions) == 0 {
		return 0
	}
	var total int64
	for _, sid := range sessions {
		cut := starts[sid]
		if cut <= 0 {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(dir, "*", sid+".jsonl"))
		seen := map[string]bool{}
		for _, file := range matches {
			f, err := os.Open(file)
			if err != nil {
				continue
			}
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
			for sc.Scan() {
				var rec struct {
					Type      string `json:"type"`
					Timestamp string `json:"timestamp"`
					RequestID string `json:"requestId"`
					Message   struct {
						ID    string `json:"id"`
						Usage struct {
							InputTokens         int64 `json:"input_tokens"`
							CacheCreationTokens int64 `json:"cache_creation_input_tokens"`
							CacheReadTokens     int64 `json:"cache_read_input_tokens"`
						} `json:"usage"`
					} `json:"message"`
				}
				if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "assistant" || rec.Timestamp == "" {
					continue
				}
				key := rec.RequestID
				if key == "" {
					key = rec.Message.ID
				}
				if key == "" {
					key = rec.Timestamp
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				ts, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
				if err != nil || ts.UnixMilli() < cut {
					continue
				}
				u := rec.Message.Usage
				total += u.InputTokens + u.CacheCreationTokens + u.CacheReadTokens
			}
			f.Close()
		}
	}
	return total
}

func (s *Server) projectSessions(project string) []string {
	rows, err := s.ST.DB.Query(`SELECT DISTINCT session FROM traces WHERE session<>'' AND (?='' OR project=?)`, project, project)
	if err != nil {
		return nil
	}
	defer rows.Close()
	set := map[string]bool{}
	for rows.Next() {
		var sid string
		if rows.Scan(&sid) == nil && sid != "" {
			set[sid] = true
		}
	}
	out := make([]string, 0, len(set))
	for sid := range set {
		out = append(out, sid)
	}
	sort.Strings(out)
	return out
}

func (s *Server) cumulativeForProject(project string) cumulativeStats {
	res := cumulativeStats{
		Source: "opencode.db + claude transcripts",
		Note: "估算累计节省 = 每条被压缩输出的一次性节省 × 该会话其后仍在发送上下文的 LLM 请求数；" +
			"未匹配到请求记录的会话按 1 倍计，不计压缩/截断后的上下文丢失。",
	}
	traces := s.loadSavedTraces(project)
	allSessions := s.projectSessions(project)
	if len(allSessions) == 0 {
		for _, tr := range traces {
			if tr.session != "" {
				allSessions = append(allSessions, tr.session)
			}
		}
		sort.Strings(allSessions)
	}
	// Total token accounting covers every session that produced traces for the
	// project (even before tokensave started compressing in that session).
	ocTok := opencodeSessionTokens(allSessions)
	clTok := claudeSessionTokens(allSessions)
	for _, sid := range allSessions {
		if t, ok := ocTok[sid]; ok {
			res.ContextTokens += t.context
			res.OutputTokens += t.output
			res.SessionCostUSD += t.cost
		} else if t, ok := clTok[sid]; ok {
			res.ContextTokens += t.context
			res.OutputTokens += t.output
		}
	}
	res.TotalTokens = res.ContextTokens + res.OutputTokens
	// Savings only exist after tokensave first saw a trace in each session, so
	// the ratio denominator must be context tokens from those requests only
	// (matching the numerator window), not the session's entire history.
	starts := s.projectSessionStarts(project)
	var earliestNs int64
	for _, sid := range allSessions {
		if ms := starts[sid]; ms > 0 && (earliestNs == 0 || ms < earliestNs/1_000_000) {
			earliestNs = ms * 1_000_000
		}
	}
	if earliestNs > 0 {
		res.ActiveSince = time.Unix(0, earliestNs).UTC().Format(time.RFC3339)
	}
	res.ActiveContextTokens = opencodeActiveContextTokens(allSessions, starts) + claudeActiveContextTokens(allSessions, starts)
	res.AddedContextTokens = opencodeAddedContextTokens(allSessions, starts)
	// Claude transcripts have no compaction marker; approximate added context
	// as the post-start share of active context when OpenCode data is absent.
	if res.AddedContextTokens == 0 && res.ActiveContextTokens > 0 {
		res.AddedContextTokens = res.ActiveContextTokens
	}

	if len(traces) == 0 {
		return res
	}
	sessSet := map[string]bool{}
	for _, tr := range traces {
		res.OneShotTokens += tr.filterTok + tr.hookTok
		if tr.session != "" {
			sessSet[tr.session] = true
		}
	}
	sessions := make([]string, 0, len(sessSet))
	for sid := range sessSet {
		sessions = append(sessions, sid)
	}
	sort.Strings(sessions)
	res.TotalSessions = len(sessions)

	ocTimes, ocN := opencodeRequestTimes(allSessions)
	clTimes, clN := claudeRequestTimes(allSessions)
	times := map[string][]int64{}
	for sid, ts := range ocTimes {
		times[sid] = ts
	}
	for sid, ts := range clTimes {
		if _, ok := times[sid]; !ok {
			times[sid] = ts
		}
	}
	res.RequestsAnalyzed = ocN + clN
	for _, sid := range sessions {
		if _, ok := times[sid]; ok {
			res.MatchedSessions++
		}
	}
	for _, tr := range traces {
		mult := int64(1)
		if ts := times[tr.session]; len(ts) > 0 {
			// First assistant request strictly after the tool call finishes is
			// the first one that consumes the compressed output.
			i := sort.Search(len(ts), func(i int) bool { return ts[i] > tr.endMs })
			rem := int64(len(ts) - i)
			if rem > 1 {
				mult = rem
			}
		}
		res.FilterCumulativeTokens += tr.filterTok * mult
		res.HookCumulativeTokens += tr.hookTok * mult
		res.EstimatedTotalTokens += (tr.filterTok + tr.hookTok) * mult
	}
	// Estimate saved cost from the actual price paid inside the tokensave-active
	// window: sum assistant request costs after each session's first trace
	// (session_message.data.cost), and multiply by the saved/context ratio of
	// the same window. Free or zero-priced models therefore yield $0 instead of
	// borrowing historical pricing from before tokensave was enabled.
	var activeCost float64
	for _, sid := range allSessions {
		activeCost += opencodeActiveCostUSD(sid, starts[sid])
	}
	res.ActiveCostUSD = math.Round(activeCost*100) / 100
	if res.ActiveContextTokens > 0 && activeCost > 0 {
		savedCost := float64(res.EstimatedTotalTokens) * activeCost / float64(res.ActiveContextTokens)
		res.EstimatedSavedCostUSD = math.Round(savedCost*100) / 100
	}
	res.SessionCostUSD = math.Round(res.SessionCostUSD*100) / 100
	res.Available = res.MatchedSessions > 0
	if res.OneShotTokens > 0 {
		res.AverageMultiplier = round1(float64(res.EstimatedTotalTokens) / float64(res.OneShotTokens))
	}
	// "Would-be" context without tokensave during the enabled window is
	// actual post-activation context plus the cumulative saved tokens, so the
	// ratio consistently answers "what share of post-activation context was
	// saved" (never above 100%).
	if res.ActiveContextTokens > 0 {
		would := float64(res.ActiveContextTokens + res.EstimatedTotalTokens)
		res.CumulativeSavedPct = round1(float64(res.EstimatedTotalTokens) * 100 / would)
	}
	return res
}
