// Package dashboard serves a local-only live dashboard and JSON API over the
// tokensave SQLite store: savings, hook/index activity, indexed sources and
// full-text search.
package dashboard

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tokensave/internal/app"
	"tokensave/internal/index"
	"tokensave/internal/store"
)

//go:embed page.html
var pageHTML []byte

// Server exposes the dashboard over HTTP.
type Server struct {
	ST     *store.Store
	DBPath string
}

func New(st *store.Store) *Server { return &Server{ST: st, DBPath: app.DBPath()} }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handlePage)
	mux.HandleFunc("/api/traces", s.handleTraces)
	mux.HandleFunc("/api/traces.csv", s.handleTracesCSV)
	mux.HandleFunc("/api/traces/", s.handleTraceDetail)
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/overview", s.handleOverview)
	mux.HandleFunc("/api/summary", s.handleSummary)
	mux.HandleFunc("/api/history", s.handleHistory)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/sources", s.handleSources)
	mux.HandleFunc("/api/search", s.handleSearch)
	return mux
}

func (s *Server) ListenAndServe(addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	return srv.ListenAndServe()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func round1(v float64) float64 { return float64(int(v*10+0.5)) / 10 }

func parseLimit(r *http.Request, def, max int) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// projectFromRequest maps "all" / empty to "" (no project filter).
func projectFromRequest(r *http.Request) string {
	p := strings.TrimSpace(r.URL.Query().Get("project"))
	if p == "all" {
		return ""
	}
	return p
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(pageHTML)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"service":      "tokensave",
		"version":      app.Version,
		"db":           s.DBPath,
		"otlpEnabled":  otlpConfiguredEndpoint() != "",
		"otlpEndpoint": otlpConfiguredEndpoint(),
		"time":         time.Now().UTC().Format(time.RFC3339),
	})
}

type overviewResponse struct {
	Project       string            `json:"project"`
	GeneratedAt   string            `json:"generatedAt"`
	Filter        store.GainSummary `json:"filter"`
	HookIndex     store.HookStats   `json:"hookIndex"`
	Sources       store.SourceStats `json:"sources"`
	RecallEntries int               `json:"recallEntries"`
	Graph         graphSummary      `json:"graph"`
	EventsByKind  []kindCount       `json:"eventsByKind"`
	Projects      []string          `json:"projects"`
	DBPath        string            `json:"dbPath,omitempty"`
}

type graphSummary struct {
	Files int `json:"files"`
	Nodes int `json:"nodes"`
	Edges int `json:"edges"`
}

type kindCount struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
}

func (s *Server) listProjects() ([]string, error) {
	q := `SELECT project FROM (
			SELECT project FROM history WHERE COALESCE(project,'') <> ''
			UNION SELECT project FROM events WHERE COALESCE(project,'') <> ''
			UNION SELECT project FROM sources WHERE COALESCE(project,'') <> ''
			UNION SELECT project FROM gfiles WHERE COALESCE(project,'') <> ''
		) ORDER BY project`
	rows, err := s.ST.DB.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err == nil {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	g, err := s.ST.Gain(project)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	h := s.ST.HookStats(project)
	src := s.ST.SourceStats(project)

	var gs graphSummary
	if project != "" {
		_ = s.ST.DB.QueryRow(`SELECT COUNT(*) FROM gfiles WHERE project=?`, project).Scan(&gs.Files)
		_ = s.ST.DB.QueryRow(`SELECT COUNT(*) FROM gnodes WHERE project=?`, project).Scan(&gs.Nodes)
		_ = s.ST.DB.QueryRow(`SELECT COUNT(*) FROM gedges WHERE project=?`, project).Scan(&gs.Edges)
	} else {
		_ = s.ST.DB.QueryRow(`SELECT COUNT(*) FROM gfiles`).Scan(&gs.Files)
		_ = s.ST.DB.QueryRow(`SELECT COUNT(*) FROM gnodes`).Scan(&gs.Nodes)
		_ = s.ST.DB.QueryRow(`SELECT COUNT(*) FROM gedges`).Scan(&gs.Edges)
	}

	kindQ := `SELECT kind, COUNT(*) FROM events`
	var args []any
	if project != "" {
		kindQ += ` WHERE project=?`
		args = append(args, project)
	}
	kindQ += ` GROUP BY kind ORDER BY COUNT(*) DESC`
	kinds := []kindCount{}
	if rows, err := s.ST.DB.Query(kindQ, args...); err == nil {
		defer rows.Close()
		for rows.Next() {
			var k kindCount
			if rows.Scan(&k.Kind, &k.Count) == nil {
				kinds = append(kinds, k)
			}
		}
	}
	projects, _ := s.listProjects()
	label := project
	if label == "" {
		label = "all"
	}
	writeJSON(w, http.StatusOK, overviewResponse{
		Project:       label,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Filter:        g,
		HookIndex:     h,
		Sources:       src,
		RecallEntries: s.ST.RecallCount(),
		Graph:         gs,
		EventsByKind:  kinds,
		Projects:      projects,
		DBPath:        s.DBPath,
	})
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	g, err := s.ST.Gain(project)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	h := s.ST.HookStats(project)
	src := s.ST.SourceStats(project)
	traces, _ := s.queryTraces(project, 500)
	sumQuality, qCount, qMin, lost, savedTraces, increased := 0, 0, 100, 0, 0, 0
	tracedSaved := 0
	for _, t := range traces {
		if t.QualityScore >= 0 {
			sumQuality += t.QualityScore
			qCount++
			if t.QualityScore < qMin {
				qMin = t.QualityScore
			}
			lost += t.QualityCriticalLost
		}
		tracedSaved += t.SavedTokens
		if t.SavedTokens < 0 {
			increased++
		} else if t.SavedTokens > 0 {
			savedTraces++
		}
	}
	qual := 0
	if qCount > 0 {
		qual = sumQuality / qCount
	}
	label := project
	if label == "" {
		label = "all"
	}
	filterTok := g.SavedTok
	hookTok := h.SavedBytes / 4
	savedBytes := g.SavedBytes + h.SavedBytes
	rawBytesProcessed := g.RawBytes + h.RawBytes
	rate := 0.0
	if rawBytesProcessed > 0 {
		rate = float64(savedBytes) * 100 / float64(rawBytesProcessed)
	}
	if rate < 0 {
		rate = 0
	}
	if rate > 100 {
		rate = 100
	}
	channelRate := func(raw, saved int) float64 {
		if raw <= 0 {
			return 0
		}
		v := float64(saved) * 100 / float64(raw)
		if v < 0 {
			return 0
		}
		if v > 100 {
			return 100
		}
		return round1(v)
	}
	hookOut := h.RawBytes - h.SavedBytes
	if hookOut < 0 {
		hookOut = 0
	}
	breakdown := []map[string]any{
		{
			"stage": "filter", "label": "命令输出过滤", "events": g.Commands,
			"rawBytes": g.RawBytes, "outputBytes": g.OutBytes, "savedBytes": g.SavedBytes,
			"totalTokens": g.RawBytes / 4, "savedTokens": filterTok, "ratePct": channelRate(g.RawBytes, g.SavedBytes),
		},
		{
			"stage": "hook", "label": "Hook 大输出索引", "events": h.Events,
			"rawBytes": h.RawBytes, "outputBytes": hookOut, "savedBytes": h.SavedBytes,
			"totalTokens": h.RawBytes / 4, "savedTokens": hookTok, "ratePct": channelRate(h.RawBytes, h.SavedBytes),
		},
	}
	eventStage := func(stage, label, where string, whereArgs ...any) map[string]any {
		q := `SELECT COUNT(*), COALESCE(SUM(raw_bytes),0), COALESCE(SUM(returned_bytes),0),
			COALESCE(SUM(CASE WHEN raw_bytes > COALESCE(returned_bytes,0)
				THEN raw_bytes - COALESCE(returned_bytes,0) ELSE 0 END),0)
			FROM events WHERE ` + where
		args := append([]any{}, whereArgs...)
		if project != "" {
			q += ` AND project=?`
			args = append(args, project)
		}
		var n, raw, out, saved int
		_ = s.ST.DB.QueryRow(q, args...).Scan(&n, &raw, &out, &saved)
		return map[string]any{
			"stage": stage, "label": label, "events": n,
			"rawBytes": raw, "outputBytes": out, "savedBytes": saved,
			"totalTokens": raw / 4, "savedTokens": saved / 4, "ratePct": channelRate(raw, saved),
		}
	}
	breakdown = append(breakdown,
		eventStage("read-deny", "大文件读取拦截", `kind='decision' AND key='deny-read'`),
		eventStage("webfetch-deny", "WebFetch 拦截", `kind='decision' AND key='deny-webfetch'`),
		eventStage("ts-execute", "沙箱执行输出裁剪", `tool='ts_execute' AND kind IN ('cmd','toolerr')`),
		eventStage("ts-explore", "代码探索 ts_explore", `kind='explore' AND tool='ts_explore'`),
	)
	// Totals include every tracked stage.
	totalSavedBytes, totalRawBytes := 0, 0
	for _, b := range breakdown {
		totalSavedBytes += attrInt(b, "savedBytes")
		totalRawBytes += attrInt(b, "rawBytes")
	}
	if totalRawBytes > 0 {
		rate = float64(totalSavedBytes) * 100 / float64(totalRawBytes)
		if rate < 0 {
			rate = 0
		}
		if rate > 100 {
			rate = 100
		}
	}
	savedBytes = totalSavedBytes
	rawBytesProcessed = totalRawBytes
	totalSavedTokens := (g.SavedTok) + h.SavedBytes/4
	for _, b := range breakdown[2:] {
		totalSavedTokens += attrInt(b, "savedTokens")
	}
	// Multi-turn estimate: each compressed output is resent in every later
	// LLM request of its session, so cumulative context savings are much larger
	// than the one-shot tool-output delta shown in savedTokens.
	cum := s.cumulativeForProject(project)
	// Show cumulative estimates on the channels too so their sum equals the
	// headline cumulative number.
	if len(breakdown) >= 2 {
		breakdown[0]["cumulativeSavedTokens"] = cum.FilterCumulativeTokens
		breakdown[1]["cumulativeSavedTokens"] = cum.HookCumulativeTokens
	}
	// Monitoring scope is global: every OpenCode project and every Claude Code
	// session writes into the same local database.
	projects := []string{}
	agents := []string{}
	if rows, err := s.ST.DB.Query(`SELECT DISTINCT project FROM traces WHERE project<>'' UNION SELECT DISTINCT project FROM events WHERE project<>'' UNION SELECT DISTINCT project FROM history WHERE project<>'' ORDER BY 1`); err == nil {
		for rows.Next() {
			var v string
			if rows.Scan(&v) == nil && v != "" {
				projects = append(projects, v)
			}
		}
		rows.Close()
	}
	if rows, err := s.ST.DB.Query(`SELECT DISTINCT agent FROM traces WHERE agent<>'' UNION SELECT DISTINCT agent FROM events WHERE agent<>'' ORDER BY 1`); err == nil {
		for rows.Next() {
			var v string
			if rows.Scan(&v) == nil && v != "" {
				agents = append(agents, v)
			}
		}
		rows.Close()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": label,
		"scope": map[string]any{
			"global":       project == "",
			"projects":     projects,
			"projectCount": len(projects),
			"agents":       agents,
		},
		"generatedAt":                    time.Now().UTC().Format(time.RFC3339),
		"savedTokens":                    totalSavedTokens,
		"estimatedCumulativeSavedTokens": cum.EstimatedTotalTokens,
		"cumulativeMultiplier":           cum.AverageMultiplier,
		"cumulative":                     cum,
		"totalTokens":                    cum.TotalTokens,
		"totalContextTokens":             cum.ContextTokens,
		"activeContextTokens":            cum.ActiveContextTokens,
		"addedContextTokens":             cum.AddedContextTokens,
		"activeSince":                    cum.ActiveSince,
		"cumulativeSavedPct":             cum.CumulativeSavedPct,
		"sessionCostUsd":                 cum.SessionCostUSD,
		"activeCostUsd":                  cum.ActiveCostUSD,
		"estimatedSavedCostUsd":          cum.EstimatedSavedCostUSD,
		"savedBytes":                     savedBytes,
		"savingRatePct":                  round1(rate),
		"filterSavedTokens":              filterTok,
		"hookSavedTokens":                hookTok,
		"rawBytesProcessed":              rawBytesProcessed,
		"qualityScore":                   qual,
		"qualityMin": func() int {
			if qCount == 0 {
				return -1
			}
			return qMin
		}(),
		"qualityEvaluatedTraces": qCount,
		"qualityCriticalLost":    lost,
		"filteredCommands":       g.Commands,
		"hookIndexEvents":        h.Events,
		"traces":                 len(traces),
		"tracesSavedTokens":      tracedSaved,
		"tracesWithSavings":      savedTraces,
		"tracesIncreased":        increased,
		"sources":                src.Sources,
		"sourcesBytes":           src.Bytes,
		"sourcesChunks":          src.Chunks,
		"recallEntries":          s.ST.RecallCount(),
		"breakdown":              breakdown,
		"dbPath":                 s.DBPath,
		"answerQuality":          loadAnswerQuality(),
	})
}

type historyItem struct {
	ID          int64  `json:"id"`
	TS          int64  `json:"ts"`
	Project     string `json:"project"`
	Agent       string `json:"agent"`
	Command     string `json:"command"`
	RunCmd      string `json:"runCmd"`
	RawBytes    int    `json:"rawBytes"`
	OutBytes    int    `json:"outBytes"`
	SavedTokens int    `json:"savedTokens"`
	ExecMS      int64  `json:"execMs"`
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	limit := parseLimit(r, 30, 200)
	q := `SELECT id, ts, COALESCE(project,''), COALESCE(agent,''), COALESCE(original_cmd,''),
		COALESCE(run_cmd,''), COALESCE(raw_bytes,0), COALESCE(out_bytes,0),
		COALESCE(saved_tokens,0), COALESCE(exec_ms,0) FROM history`
	args := []any{}
	if project != "" {
		q += ` WHERE project=?`
		args = append(args, project)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.ST.DB.Query(q, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []historyItem{}
	for rows.Next() {
		var it historyItem
		if err := rows.Scan(&it.ID, &it.TS, &it.Project, &it.Agent, &it.Command, &it.RunCmd,
			&it.RawBytes, &it.OutBytes, &it.SavedTokens, &it.ExecMS); err != nil {
			continue
		}
		items = append(items, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": items})
}

type eventItem struct {
	Seq        int64  `json:"seq"`
	Project    string `json:"project"`
	Session    string `json:"session"`
	Agent      string `json:"agent"`
	Kind       string `json:"kind"`
	Tool       string `json:"tool"`
	Key        string `json:"key"`
	Path       string `json:"path"`
	OK         bool   `json:"ok"`
	ExitCode   int    `json:"exitCode"`
	RawBytes   int    `json:"rawBytes"`
	Returned   int    `json:"returnedBytes"`
	SavedBytes int    `json:"savedBytes"`
	Body       string `json:"body"`
	CreatedAt  int64  `json:"createdAt"`
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	limit := parseLimit(r, 50, 200)
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	q := `SELECT seq, COALESCE(project,''), COALESCE(session,''), COALESCE(agent,''), COALESCE(kind,''),
		COALESCE(tool,''), COALESCE(key,''), COALESCE(path,''), COALESCE(ok,1), COALESCE(exit_code,0),
		COALESCE(raw_bytes,0), COALESCE(returned_bytes,0), COALESCE(body,''), COALESCE(created_at,0) FROM events`
	conds := []string{}
	args := []any{}
	if project != "" {
		conds = append(conds, "project=?")
		args = append(args, project)
	}
	if kind != "" {
		conds = append(conds, "kind=?")
		args = append(args, kind)
	}
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY seq DESC LIMIT ?"
	args = append(args, limit)
	rows, err := s.ST.DB.Query(q, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []eventItem{}
	for rows.Next() {
		var it eventItem
		var ok int
		if err := rows.Scan(&it.Seq, &it.Project, &it.Session, &it.Agent, &it.Kind, &it.Tool,
			&it.Key, &it.Path, &ok, &it.ExitCode, &it.RawBytes, &it.Returned, &it.Body, &it.CreatedAt); err != nil {
			continue
		}
		it.OK = ok != 0
		if it.RawBytes > it.Returned {
			it.SavedBytes = it.RawBytes - it.Returned
		}
		items = append(items, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": items})
}

type sourceItem struct {
	ID        int64  `json:"id"`
	Project   string `json:"project"`
	Session   string `json:"session"`
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Bytes     int    `json:"bytes"`
	Chunks    int    `json:"chunks"`
	CreatedAt int64  `json:"createdAt"`
	SourceID  string `json:"sourceId"`
}

func (s *Server) handleSources(w http.ResponseWriter, r *http.Request) {
	project := projectFromRequest(r)
	limit := parseLimit(r, 50, 200)
	q := `SELECT id, COALESCE(project,''), COALESCE(session,''), COALESCE(agent,''), COALESCE(kind,''),
		COALESCE(label,''), COALESCE(bytes,0), COALESCE(chunks,0), COALESCE(created_at,0) FROM sources`
	args := []any{}
	if project != "" {
		q += ` WHERE project=?`
		args = append(args, project)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.ST.DB.Query(q, args...)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	defer rows.Close()
	items := []sourceItem{}
	for rows.Next() {
		var it sourceItem
		if err := rows.Scan(&it.ID, &it.Project, &it.Session, &it.Agent, &it.Kind, &it.Label,
			&it.Bytes, &it.Chunks, &it.CreatedAt); err != nil {
			continue
		}
		it.SourceID = fmt.Sprintf("s%d", it.ID)
		items = append(items, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": items})
}

type searchHit struct {
	SourceID int64   `json:"sourceId"`
	Source   string  `json:"source"`
	Label    string  `json:"label"`
	Kind     string  `json:"kind"`
	Ord      int     `json:"ord"`
	Title    string  `json:"title"`
	Snippet  string  `json:"snippet"`
	Score    float64 `json:"score"`
	Bytes    int     `json:"bytes"`
	Session  string  `json:"session"`
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "q is required"})
		return
	}
	project := projectFromRequest(r)
	limit := parseLimit(r, 10, 50)
	res, err := index.Search(s.ST, index.SearchOpts{
		Queries: []string{q}, Project: project, Limit: limit,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	hits := []searchHit{}
	for _, h := range res.Hits {
		label, kind, _, _ := index.LookupSource(s.ST, h.SourceID)
		hits = append(hits, searchHit{
			SourceID: h.SourceID, Source: fmt.Sprintf("s%d", h.SourceID),
			Label: label, Kind: kind, Ord: h.Ord, Title: h.Title,
			Snippet: h.Snippet, Score: h.Score, Bytes: h.Bytes, Session: h.Session,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": q, "hits": hits, "total": res.Total, "tookMs": res.TookMs})
}
