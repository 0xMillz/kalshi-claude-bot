package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kalshi-claude-bot/internal/config"
)

var modelKeys = []string{"AI_PROVIDER", "AI_API_KEY", "AI_MODEL", "AI_BASE_URL", "ANTHROPIC_API_KEY", "CLAUDE_MODEL"}

func clearModelEnv(t *testing.T) {
	t.Helper()
	for _, key := range modelKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

func TestSetupModelSavesAnswers(t *testing.T) {
	clearModelEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("DRY_RUN=true"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := func() (string, error) { return " sk-test-key \n", nil }
	var out strings.Builder
	if err := setupModel(strings.NewReader("2\nhttps://openrouter.ai/api/v1\nvendor/some-model\n"), &out, secret, path); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "sk-test-key") {
		t.Error("the key was written to the terminal")
	}

	saved, _ := os.ReadFile(path)
	want := "DRY_RUN=true\nAI_PROVIDER=\"openai\"\nAI_BASE_URL=\"https://openrouter.ai/api/v1\"\nAI_MODEL=\"vendor/some-model\"\nAI_API_KEY=\"sk-test-key\"\n"
	if string(saved) != want {
		t.Errorf("file =\n%s\nwant\n%s", saved, want)
	}

	// The saved file must load back into the same configuration.
	clearModelEnv(t)
	if err := config.LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Provider != config.ProviderOpenAI || cfg.APIKey != "sk-test-key" || cfg.Model != "vendor/some-model" || cfg.BaseURL != "https://openrouter.ai/api/v1" {
		t.Errorf("config = provider %q model %q base %q", cfg.Provider, cfg.Model, cfg.BaseURL)
	}
}

func TestSetupModelDefaultsToAnthropic(t *testing.T) {
	clearModelEnv(t)
	path := filepath.Join(t.TempDir(), "new.env")
	secret := func() (string, error) { return "sk-ant", nil }
	if err := setupModel(strings.NewReader("\n\n"), io.Discard, secret, path); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("new file mode = %v, want 0600", info.Mode().Perm())
	}
	if os.Getenv("AI_PROVIDER") != "anthropic" || os.Getenv("AI_MODEL") != "claude-sonnet-4-6" || os.Getenv("AI_API_KEY") != "sk-ant" {
		t.Errorf("environment = %q %q", os.Getenv("AI_PROVIDER"), os.Getenv("AI_MODEL"))
	}
}

func TestSetupModelRejectsBadAnswers(t *testing.T) {
	clearModelEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	secret := func() (string, error) { return "k", nil }
	for name, answers := range map[string]string{"unknown choice": "3\n", "no model": "2\n\n\n", "no input": ""} {
		if err := setupModel(strings.NewReader(answers), io.Discard, secret, path); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if err := setupModel(strings.NewReader("1\n\n"), io.Discard, func() (string, error) { return "", errors.New("no terminal") }, path); err == nil {
		t.Error("a failed key read should fail setup")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Error("a failed setup wrote the file")
	}
}
