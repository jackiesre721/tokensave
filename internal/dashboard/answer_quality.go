package dashboard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"tokensave/internal/app"
)

// loadAnswerQuality returns the latest LLM answer-quality evaluation summary
// (compressed vs RAW accuracy on the QA suite), if it has been run.
func loadAnswerQuality() any {
	path := strings.TrimSpace(os.Getenv("TOKENSAVE_QUALITY_FILE"))
	if path == "" {
		path = filepath.Join(app.DataDir(), "quality_eval.json")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var v map[string]any
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	return v
}
