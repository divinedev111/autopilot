// Package config handles loading and merging configuration from YAML files
// and environment variables. Configuration lives at ~/.autopilot/config.yaml
// by default and can be overridden per-field with environment variables.
package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Config is the top-level configuration for the autopilot agent.
type Config struct {
	AnthropicKey string            `yaml:"anthropic_key"`
	Model        string            `yaml:"model"`
	DataDir      string            `yaml:"data_dir"`
	Discord      DiscordConfig     `yaml:"discord"`
	Telegram     TelegramConfig    `yaml:"telegram"`
	Modules      map[string]any    `yaml:"modules"`
	Schedule     ScheduleConfig    `yaml:"schedule"`
}

// DiscordConfig holds settings for outbound Discord webhook notifications.
type DiscordConfig struct {
	WebhookURL string `yaml:"webhook_url"`
	Enabled    bool   `yaml:"enabled"`
}

// TelegramConfig holds settings for the Telegram bot integration.
type TelegramConfig struct {
	BotToken string `yaml:"bot_token"`
	ChatID   string `yaml:"chat_id"`
	Enabled  bool   `yaml:"enabled"`
}

// ScheduleConfig defines cron expressions for recurring agent tasks.
type ScheduleConfig struct {
	MorningBriefing string `yaml:"morning_briefing"`
	EveningDigest   string `yaml:"evening_digest"`
}

// DefaultDir returns the default autopilot config directory (~/.autopilot).
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("config: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".autopilot"), nil
}

// DefaultPath returns the default config file path.
func DefaultPath() (string, error) {
	dir, err := DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.yaml"), nil
}

// Load reads configuration from the given YAML file path, applies defaults,
// then merges any matching environment variables on top.
// If path is empty, it uses the default path (~/.autopilot/config.yaml).
// If the file does not exist, a default config is written and returned.
func Load(path string) (*Config, error) {
	if path == "" {
		p, err := DefaultPath()
		if err != nil {
			return nil, err
		}
		path = p
	}

	cfg := defaults()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			if writeErr := writeDefault(path, cfg); writeErr != nil {
				return nil, fmt.Errorf("config: write default: %w", writeErr)
			}
			applyEnv(cfg)
			return cfg, nil
		}
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}

	applyEnv(cfg)
	return cfg, nil
}

// defaults returns a Config with sane default values.
func defaults() *Config {
	dataDir := "~/.autopilot/data"
	if home, err := os.UserHomeDir(); err == nil {
		dataDir = filepath.Join(home, ".autopilot", "data")
	}

	return &Config{
		Model:   "claude-sonnet-4-20250514",
		DataDir: dataDir,
		Modules: make(map[string]any),
		Schedule: ScheduleConfig{
			MorningBriefing: "0 8 * * *",
			EveningDigest:   "0 20 * * *",
		},
	}
}

// writeDefault creates the config directory and writes a default config file.
func writeDefault(path string, cfg *Config) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}

	header := []byte("# autopilot configuration\n# see https://github.com/divinedev111/autopilot for docs\n\n")
	return os.WriteFile(path, append(header, data...), 0o600)
}

// applyEnv overlays environment variables onto the config.
// Environment variables take precedence over file values.
func applyEnv(cfg *Config) {
	if v := os.Getenv("ANTHROPIC_API_KEY"); v != "" {
		cfg.AnthropicKey = v
	}
	if v := os.Getenv("AUTOPILOT_MODEL"); v != "" {
		cfg.Model = v
	}
	if v := os.Getenv("AUTOPILOT_DATA_DIR"); v != "" {
		cfg.DataDir = v
	}
	if v := os.Getenv("AUTOPILOT_DISCORD_WEBHOOK"); v != "" {
		cfg.Discord.WebhookURL = v
		cfg.Discord.Enabled = true
	}
	if v := os.Getenv("AUTOPILOT_TELEGRAM_TOKEN"); v != "" {
		cfg.Telegram.BotToken = v
	}
	if v := os.Getenv("AUTOPILOT_TELEGRAM_CHAT_ID"); v != "" {
		cfg.Telegram.ChatID = v
	}
}

// ModuleConfig extracts the configuration map for a specific module.
// Returns nil if the module has no configuration.
func (c *Config) ModuleConfig(name string) map[string]any {
	raw, ok := c.Modules[name]
	if !ok {
		return nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	return m
}
