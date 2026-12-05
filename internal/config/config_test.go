package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadDefaultsCustomAgent(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.AutoEnsureCodingAgent {
		t.Errorf("AutoEnsureCodingAgent = false, want true (default)")
	}
	if cfg.CustomAgentPrompt != DefaultCustomAgentPrompt {
		t.Errorf("CustomAgentPrompt = %q, want default template", cfg.CustomAgentPrompt)
	}
	// A config file without the new keys must also default to on.
	path := filepath.Join(dir, "old.json")
	if err := os.WriteFile(path, []byte(`{"addr":"127.0.0.1:8080"}`), 0o600); err != nil {
		t.Fatalf("write old config: %v", err)
	}
	cfg2, err := Load(path)
	if err != nil {
		t.Fatalf("Load old: %v", err)
	}
	if !cfg2.AutoEnsureCodingAgent {
		t.Errorf("old config AutoEnsureCodingAgent = false, want true")
	}
	if cfg2.CustomAgentPrompt != DefaultCustomAgentPrompt {
		t.Errorf("old config CustomAgentPrompt = %q, want default template", cfg2.CustomAgentPrompt)
	}
}

func TestLoadEnvOverridesCustomAgent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"auto_ensure_coding_agent":true,"custom_agent_prompt":"file template"}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("AUTO_ENSURE_CODING_AGENT", "false")
	t.Setenv("CUSTOM_AGENT_PROMPT", "env template")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.AutoEnsureCodingAgent {
		t.Errorf("env AUTO_ENSURE_CODING_AGENT=false did not override the file")
	}
	if cfg.CustomAgentPrompt != "env template" {
		t.Errorf("CustomAgentPrompt = %q, want %q", cfg.CustomAgentPrompt, "env template")
	}

	// Invalid env values are ignored; the file value wins.
	t.Setenv("AUTO_ENSURE_CODING_AGENT", "not-a-bool")
	t.Setenv("CUSTOM_AGENT_PROMPT", "")
	cfg2, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg2.AutoEnsureCodingAgent {
		t.Errorf("invalid env must not override the file value")
	}
	if cfg2.CustomAgentPrompt != "file template" {
		t.Errorf("empty env CustomAgentPrompt = %q, want file value", cfg2.CustomAgentPrompt)
	}
}
