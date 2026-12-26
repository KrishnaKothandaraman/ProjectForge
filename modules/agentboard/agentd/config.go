package agentd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"projectforge/modules/agentboard/harness"
	"projectforge/modules/agentboard/harness/claude"
)

// Config is agentd's configuration file. Every field is optional.
type Config struct {
	// Chief is the name that the root agent gets when agentd creates it, at first
	// start. UpdateAgent changes it later.
	Chief string `json:"chief"`
	// Cwd is the root agent's working directory.
	Cwd            string `json:"cwd"`
	DefaultHarness string `json:"default_harness"`
	// Instructions replaces the built-in guidance given to every agent.
	Instructions      string                   `json:"instructions"`
	MaxDepth          int32                    `json:"max_depth"`
	MaxRunning        int                      `json:"max_running"`
	BudgetUSD         float64                  `json:"budget_usd"`
	AutoCompactTokens int64                    `json:"auto_compact_tokens"`
	IdleTimeout       Duration                 `json:"idle_timeout"`
	Harnesses         map[string]HarnessConfig `json:"harnesses"`
	// For tests: the clock that decides when scheduled tasks are due, and how often
	// to look at it.
	Clock     func() time.Time `json:"-"`
	ClockTick time.Duration    `json:"-"`
}

type HarnessConfig struct {
	// Type selects the adapter. Only "claude" exists so far.
	Type           string   `json:"type"`
	Command        []string `json:"command"`
	PermissionMode string   `json:"permission_mode"`
	// SpawnModel is for agents spawned without a model. Default: sonnet for
	// claude. The root agent uses the CLI's own default instead.
	SpawnModel string `json:"spawn_model"`
}

// Duration reads values such as "10m" from JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	value, err := time.ParseDuration(text)
	*d = Duration(value)
	return err
}

func DefaultConfig() Config {
	home, _ := os.UserHomeDir()
	return Config{
		Chief:             "Administrator",
		Cwd:               home,
		DefaultHarness:    "claude",
		Instructions:      defaultInstructions,
		MaxDepth:          2,
		MaxRunning:        8,
		BudgetUSD:         20,
		AutoCompactTokens: 200_000,
		IdleTimeout:       Duration(10 * time.Minute),
		Harnesses:         map[string]HarnessConfig{"claude": {Type: "claude"}},
		Clock:             time.Now,
		ClockTick:         time.Second,
	}
}

// LoadConfig reads path over the defaults. A missing file is not an error.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// spawnModel is the model for agents that are spawned without one.
func (c Config) spawnModel(harness string) string {
	h := c.Harnesses[harness]
	if h.SpawnModel == "" && h.Type == "claude" {
		return "sonnet"
	}
	return h.SpawnModel
}

// BuildHarnesses creates the configured adapters.
func (c Config) BuildHarnesses() (map[string]harness.Harness, error) {
	harnesses := map[string]harness.Harness{}
	for name, h := range c.Harnesses {
		if h.Type != "claude" {
			return nil, fmt.Errorf("harness %q has unknown type %q", name, h.Type)
		}
		harnesses[name] = &claude.Harness{Command: h.Command, PermissionMode: h.PermissionMode}
	}
	return harnesses, nil
}

// DefaultSocket is where agentd listens unless told otherwise.
func DefaultSocket() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("agentboard-%d", os.Getuid()))
	}
	return filepath.Join(dir, "agentboard", "agentd.sock")
}

// DefaultStateDir holds the database and the configuration file.
func DefaultStateDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", "agentboard")
}
