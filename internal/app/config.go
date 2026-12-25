package app

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Config is the optional user config at ~/.tokensave/config.json.
type Config struct {
	OTLP struct {
		Enabled  bool   `json:"enabled"`
		Endpoint string `json:"endpoint"`
	} `json:"otlp"`
}

func ConfigPath() string { return filepath.Join(DataDir(), "config.json") }

func LoadConfig() Config {
	var c Config
	if b, err := os.ReadFile(ConfigPath()); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	return c
}

func SaveConfig(c Config) error {
	if err := os.MkdirAll(DataDir(), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(ConfigPath(), append(b, '\n'), 0o644)
}
