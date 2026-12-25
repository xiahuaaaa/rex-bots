package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultReviewerModel        = "gemini-helium"
	DefaultReviewerThoughtLevel = "low"
	DefaultReviewerMaxRework    = 2
	DefaultIdleThresholdSec     = 600
	DefaultIMessagePollSec      = 3
	DefaultStitchLoopBaseURL    = "http://127.0.0.1:18791"
	DefaultStitchLoopPollSec    = 30
	DefaultQuotaLowThresholdPct = 20
	DefaultQuotaCheckSec        = 120
	DefaultQuotaCooldownSec     = 300
	DefaultWorkspaceMode        = "auto"
)

// QuotaConfig controls low-quota hard circuit breaking for background jobs.
type QuotaConfig struct {
	LowThresholdPct  int `json:"low_threshold_pct"`
	CheckIntervalSec int `json:"check_interval_sec"`
	CooldownSec      int `json:"cooldown_sec"`
}

// WorkspaceConfig controls adaptive direct-vs-worktree worker isolation.
type WorkspaceConfig struct {
	DefaultMode string `json:"default_mode"` // "auto" | "direct" | "worktree"
}

// HarnessConfig controls default agent CLI harness selection.
type HarnessConfig struct {
	Default string `json:"default,omitempty"` // "" (auto-detect, preferring agy) | agy | claude | codex | gemini | opencode
}

// ReviewerConfig controls automatic independent code review after worker completion.
type ReviewerConfig struct {
	Enabled      bool   `json:"enabled"`
	Model        string `json:"model"`
	ThoughtLevel string `json:"thought_level"`
	MaxRework    int    `json:"max_rework"`
}

// IMessageConfig controls the macOS Self-chat iMessage attention channel.
// SelfHandle must be explicitly configured by the user; no personal handles are ever hardcoded.
type IMessageConfig struct {
	Enabled          bool   `json:"enabled"`
	SelfHandle       string `json:"self_handle"`
	ChatDBPath       string `json:"chat_db_path,omitempty"`
	IdleThresholdSec int    `json:"idle_threshold_sec"`
	PollIntervalSec  int    `json:"poll_interval_sec"`
}

// StitchLoopConfig configures the local read-only Stitch Loop watcher adapter.
type StitchLoopConfig struct {
	Enabled         bool   `json:"enabled"`
	BaseURL         string `json:"base_url"`
	PollIntervalSec int    `json:"poll_interval_sec"`
}

// RuntimeConfig represents ~/.local/share/rex-bots/config.json (mode 0600).
type RuntimeConfig struct {
	Reviewer   ReviewerConfig   `json:"reviewer"`
	IMessage   IMessageConfig   `json:"imessage"`
	StitchLoop StitchLoopConfig `json:"stitch_loop"`
	Quota      QuotaConfig      `json:"quota"`
	Workspace  WorkspaceConfig  `json:"workspace"`
	Harness    HarnessConfig    `json:"harness,omitempty"`
}

// DefaultRuntimeConfig returns safe, privacy-clean defaults.
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		Reviewer: ReviewerConfig{
			Enabled:      true,
			Model:        DefaultReviewerModel,
			ThoughtLevel: DefaultReviewerThoughtLevel,
			MaxRework:    DefaultReviewerMaxRework,
		},
		IMessage: IMessageConfig{
			Enabled:          false,
			SelfHandle:       "",
			IdleThresholdSec: DefaultIdleThresholdSec,
			PollIntervalSec:  DefaultIMessagePollSec,
		},
		StitchLoop: StitchLoopConfig{
			Enabled:         true,
			BaseURL:         DefaultStitchLoopBaseURL,
			PollIntervalSec: DefaultStitchLoopPollSec,
		},
		Quota: QuotaConfig{
			LowThresholdPct:  DefaultQuotaLowThresholdPct,
			CheckIntervalSec: DefaultQuotaCheckSec,
			CooldownSec:      DefaultQuotaCooldownSec,
		},
		Workspace: WorkspaceConfig{
			DefaultMode: DefaultWorkspaceMode,
		},
	}
}

// Normalize fills empty fields with safe defaults without overwriting explicit boolean toggles.
func (c *RuntimeConfig) Normalize() {
	if strings.TrimSpace(c.Reviewer.Model) == "" {
		c.Reviewer.Model = DefaultReviewerModel
	} else {
		c.Reviewer.Model = strings.TrimSpace(c.Reviewer.Model)
	}
	if strings.TrimSpace(c.Reviewer.ThoughtLevel) == "" {
		c.Reviewer.ThoughtLevel = DefaultReviewerThoughtLevel
	} else {
		c.Reviewer.ThoughtLevel = strings.ToLower(strings.TrimSpace(c.Reviewer.ThoughtLevel))
	}
	if c.Reviewer.MaxRework <= 0 {
		c.Reviewer.MaxRework = DefaultReviewerMaxRework
	}

	c.IMessage.SelfHandle = strings.TrimSpace(c.IMessage.SelfHandle)
	c.IMessage.ChatDBPath = strings.TrimSpace(c.IMessage.ChatDBPath)
	if c.IMessage.IdleThresholdSec <= 0 {
		c.IMessage.IdleThresholdSec = DefaultIdleThresholdSec
	}
	if c.IMessage.PollIntervalSec <= 0 {
		c.IMessage.PollIntervalSec = DefaultIMessagePollSec
	}

	if strings.TrimSpace(c.StitchLoop.BaseURL) == "" {
		c.StitchLoop.BaseURL = DefaultStitchLoopBaseURL
	} else {
		c.StitchLoop.BaseURL = strings.TrimRight(strings.TrimSpace(c.StitchLoop.BaseURL), "/")
	}
	if c.StitchLoop.PollIntervalSec <= 0 {
		c.StitchLoop.PollIntervalSec = DefaultStitchLoopPollSec
	}

	if c.Quota.LowThresholdPct == 0 {
		c.Quota.LowThresholdPct = DefaultQuotaLowThresholdPct
	}
	if c.Quota.CheckIntervalSec <= 0 {
		c.Quota.CheckIntervalSec = DefaultQuotaCheckSec
	}
	if c.Quota.CooldownSec <= 0 {
		c.Quota.CooldownSec = DefaultQuotaCooldownSec
	}

	if strings.TrimSpace(c.Workspace.DefaultMode) == "" {
		c.Workspace.DefaultMode = DefaultWorkspaceMode
	} else {
		c.Workspace.DefaultMode = strings.ToLower(strings.TrimSpace(c.Workspace.DefaultMode))
	}
	c.Harness.Default = strings.ToLower(strings.TrimSpace(c.Harness.Default))
}

// Validate checks invariants on a normalized RuntimeConfig.
func (c RuntimeConfig) Validate() error {
	if c.IMessage.Enabled && strings.TrimSpace(c.IMessage.SelfHandle) == "" {
		return errors.New("config: imessage.self_handle is required when imessage.enabled is true")
	}
	if c.IMessage.IdleThresholdSec <= 0 {
		return errors.New("config: imessage.idle_threshold_sec must be > 0")
	}
	if c.IMessage.PollIntervalSec <= 0 {
		return errors.New("config: imessage.poll_interval_sec must be > 0")
	}
	if c.StitchLoop.BaseURL != "" {
		u, err := url.Parse(c.StitchLoop.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("config: invalid stitch_loop.base_url %q", c.StitchLoop.BaseURL)
		}
	}
	if c.Quota.LowThresholdPct < 1 || c.Quota.LowThresholdPct > 99 {
		return fmt.Errorf("config: quota.low_threshold_pct must be between 1 and 99 (got %d)", c.Quota.LowThresholdPct)
	}
	if c.Quota.CheckIntervalSec <= 0 {
		return errors.New("config: quota.check_interval_sec must be > 0")
	}
	if c.Quota.CooldownSec <= 0 {
		return errors.New("config: quota.cooldown_sec must be > 0")
	}
	switch c.Workspace.DefaultMode {
	case "auto", "direct", "worktree":
	default:
		return fmt.Errorf("config: invalid workspace.default_mode %q (expected auto|direct|worktree)", c.Workspace.DefaultMode)
	}
	return nil
}

// ResolvedChatDBPath expands ChatDBPath or defaults to ~/Library/Messages/chat.db.
func (c IMessageConfig) ResolvedChatDBPath() (string, error) {
	raw := strings.TrimSpace(c.ChatDBPath)
	if raw == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: resolve home for chat.db: %w", err)
		}
		return filepath.Join(home, "Library", "Messages", "chat.db"), nil
	}
	expanded, err := expandTilde(raw)
	if err != nil {
		return "", err
	}
	return filepath.Clean(expanded), nil
}

// LoadRuntimeConfig reads config.json if present, merging onto DefaultRuntimeConfig.
// If the file does not exist, DefaultRuntimeConfig is returned with nil error.
func LoadRuntimeConfig(path string) (RuntimeConfig, error) {
	cfg := DefaultRuntimeConfig()
	if strings.TrimSpace(path) == "" {
		return cfg, nil
	}

	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return RuntimeConfig{}, fmt.Errorf("config: stat %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return RuntimeConfig{}, fmt.Errorf("config: refusing to read symlink config at %s", path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return RuntimeConfig{}, fmt.Errorf("config: read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return RuntimeConfig{}, fmt.Errorf("config: parse %s: %w", path, err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return RuntimeConfig{}, err
	}
	return cfg, nil
}

// SaveRuntimeConfig validates and atomically writes config.json with strict 0600 permissions.
func SaveRuntimeConfig(path string, cfg RuntimeConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("config: config path must not be empty")
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("config: refusing to write symlink config at %s", path)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal runtime config: %w", err)
	}
	data = append(data, '\n')
	return WriteFileAtomic(path, data, FilePerm)
}

// LoadRuntimeConfig loads p.ConfigJSON with defaults when absent.
func (p *Paths) LoadRuntimeConfig() (RuntimeConfig, error) {
	return LoadRuntimeConfig(p.ConfigJSON)
}

// SaveRuntimeConfig atomically saves cfg to p.ConfigJSON (mode 0600).
func (p *Paths) SaveRuntimeConfig(cfg RuntimeConfig) error {
	return SaveRuntimeConfig(p.ConfigJSON, cfg)
}
