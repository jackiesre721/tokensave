package dashboard

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tokensave/internal/index"
	"tokensave/internal/store"
)

func TestDashboardAPI(t *testing.T) {
	t.Setenv("TOKENSAVE_DATA_DIR", t.TempDir())
	st, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.AddHistory(store.HistoryRow{
		Project: "p", Agent: "opencode", Original: "git status", RunCmd: "tokensave run",
		RawBytes: 1200, OutBytes: 300, Saved: 225, ExecMS: 15,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := index.IndexText(st, "p", "s1", "opencode", "cmd", "some giant output", "prefix NEEDLE value in the output"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddEvent(store.Event{
		Project: "p", Session: "s1", Agent: "opencode", Kind: "index", Tool: "shell",
		Key: "s1", Path: "cmd", OK: true, RawBytes: 5000, ReturnedBytes: 500,
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(New(st).Handler())
	defer ts.Close()

	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if page := get("/"); !strings.Contains(page, "tokensave") || !strings.Contains(page, "/api/overview") {
		t.Fatalf("dashboard page looks wrong")
	}

	var overview struct {
		Project string `json:"project"`
		Filter  struct {
			Commands int `json:"Commands"`
		} `json:"filter"`
		HookIndex struct {
			Events     int `json:"events"`
			SavedBytes int `json:"savedBytes"`
		} `json:"hookIndex"`
		Sources struct {
			Sources int `json:"sources"`
			Chunks  int `json:"chunks"`
		} `json:"sources"`
		Projects []string `json:"projects"`
	}
	if err := json.Unmarshal([]byte(get("/api/overview?project=p")), &overview); err != nil {
		t.Fatal(err)
	}
	if overview.Project != "p" || overview.Filter.Commands != 1 || overview.HookIndex.Events != 1 ||
		overview.HookIndex.SavedBytes != 4500 || overview.Sources.Sources != 1 || overview.Sources.Chunks < 1 {
		t.Fatalf("unexpected overview: %+v", overview)
	}
	if len(overview.Projects) != 1 || overview.Projects[0] != "p" {
		t.Fatalf("projects: %+v", overview.Projects)
	}

	if hist := get("/api/history?project=p"); !strings.Contains(hist, "git status") || !strings.Contains(hist, `"savedTokens":225`) {
		t.Fatalf("history: %s", hist)
	}
	if ev := get("/api/events?project=p&kind=index"); !strings.Contains(ev, `"kind":"index"`) || !strings.Contains(ev, `"savedBytes":4500`) {
		t.Fatalf("events: %s", ev)
	}
	if src := get("/api/sources?project=p"); !strings.Contains(src, "some giant output") || !strings.Contains(src, `"sourceId":"s1"`) {
		t.Fatalf("sources: %s", src)
	}
	if sr := get("/api/search?q=NEEDLE&project=p"); !strings.Contains(sr, "NEEDLE") || !strings.Contains(sr, `"source":"s1"`) {
		t.Fatalf("search: %s", sr)
	}
	if h := get("/api/health"); !strings.Contains(h, `"ok":true`) {
		t.Fatalf("health: %s", h)
	}
}
