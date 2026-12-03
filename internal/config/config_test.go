package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var allKeys = []string{
	"KALSHI_BASE_URL", "KALSHI_KEY_ID", "KALSHI_PRIVATE_KEY_PATH", "ANTHROPIC_API_KEY", "CLAUDE_MODEL",
	"CLAUDE_EFFORT", "CLAUDE_WEB_SEARCH", "CLAUDE_MAX_SEARCHES", "BANKROLL_USD", "MIN_EDGE", "MAX_EDGE",
	"KELLY_FRACTION", "MAX_BET_PCT", "MAX_TOTAL_EXPOSURE_PCT", "MAX_DAILY_LOSS_USD", "TAKER_FEE_RATE",
	"MAX_SPREAD_CENTS", "MIN_HOURS_TO_EXPIRY", "MAX_DAYS_TO_EXPIRY", "MIN_VOLUME_24H", "SERIES_TICKERS",
	"POLL_INTERVAL_SECONDS", "REEVAL_INTERVAL_HOURS", "STALE_PRICE_MOVE_CENTS", "ORDER_COOLDOWN_HOURS",
	"MAX_FORECASTS_PER_CYCLE", "MAX_FORECASTS_PER_DAY", "MAX_FORECASTS_PER_EVENT", "MAX_MARKETS_PER_SCAN",
	"DRY_RUN", "DB_PATH", "LOG_LEVEL", "LOG_FORMAT",
}

func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	for _, k := range allKeys {
		t.Setenv(k, "")
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, map[string]string{"ANTHROPIC_API_KEY": "sk-test"})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.DryRun {
		t.Error("DRY_RUN must default to true")
	}
	if !strings.Contains(c.KalshiBaseURL, "demo") {
		t.Errorf("default base URL %q is not the demo environment", c.KalshiBaseURL)
	}
	if c.ClaudeModel != "claude-sonnet-4-6" || c.MaxSpread != 0.10 || c.MinTimeToExpiry != 24*time.Hour ||
		c.ReevalInterval != 6*time.Hour || c.PollInterval != 5*time.Minute || c.LogLevel != slog.LevelInfo || c.LogFormat != "auto" {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if c.HasKalshiCredentials() {
		t.Error("credentials reported without being set")
	}
}

func TestLoadOverrides(t *testing.T) {
	setEnv(t, map[string]string{
		"ANTHROPIC_API_KEY": "sk-test", "KALSHI_KEY_ID": "id", "KALSHI_PRIVATE_KEY_PATH": "/k.pem",
		"DRY_RUN": "false", "BANKROLL_USD": "2500.50", "MIN_EDGE": "0.08", "KELLY_FRACTION": "0.5",
		"MAX_BET_PCT": "0.03", "POLL_INTERVAL_SECONDS": "60", "MAX_SPREAD_CENTS": "6",
		"SERIES_TICKERS": " KXHIGHNY, KXFED ,", "LOG_LEVEL": "debug", "LOG_FORMAT": "JSON",
		"MAX_DAYS_TO_EXPIRY": "0", "CLAUDE_WEB_SEARCH": "false", "MIN_HOURS_TO_EXPIRY": "2.5",
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DryRun || c.BankrollUSD != 2500.50 || c.MinEdge != 0.08 || c.KellyFraction != 0.5 || c.MaxBetPct != 0.03 {
		t.Errorf("risk settings = %+v", c)
	}
	if c.PollInterval != time.Minute || c.MaxSpread != 0.06 || c.MaxTimeToExpiry != 0 || c.MinTimeToExpiry != 150*time.Minute {
		t.Errorf("timing settings = %+v", c)
	}
	if len(c.SeriesTickers) != 2 || c.SeriesTickers[0] != "KXHIGHNY" || c.SeriesTickers[1] != "KXFED" {
		t.Errorf("series tickers = %q", c.SeriesTickers)
	}
	if c.LogLevel != slog.LevelDebug || c.LogFormat != "json" || c.ClaudeWebSearch || !c.HasKalshiCredentials() {
		t.Errorf("misc settings = %+v", c)
	}
}

func TestLoadReportsEveryProblem(t *testing.T) {
	setEnv(t, map[string]string{
		"DRY_RUN": "false", "BANKROLL_USD": "abc", "KELLY_FRACTION": "1.5", "MIN_EDGE": "0",
		"MAX_BET_PCT": "2", "POLL_INTERVAL_SECONDS": "1", "LOG_LEVEL": "loud", "CLAUDE_EFFORT": "extreme",
	})
	_, err := Load()
	if err == nil {
		t.Fatal("expected configuration errors")
	}
	for _, want := range []string{
		"ANTHROPIC_API_KEY", "required when DRY_RUN=false", "BANKROLL_USD must be a number", "KELLY_FRACTION",
		"MIN_EDGE", "MAX_BET_PCT", "POLL_INTERVAL_SECONDS", "LOG_LEVEL", "CLAUDE_EFFORT",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
}

func TestLiveModeRequiresBothCredentials(t *testing.T) {
	setEnv(t, map[string]string{"ANTHROPIC_API_KEY": "sk-test", "KALSHI_KEY_ID": "id"})
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Errorf("err = %v", err)
	}
}

func TestLoadDotEnv(t *testing.T) {
	setEnv(t, map[string]string{"MIN_EDGE": "0.09"})
	for _, k := range []string{"ANTHROPIC_API_KEY", "CLAUDE_MODEL", "DB_PATH", "BANKROLL_USD", "KALSHI_KEY_ID"} {
		os.Unsetenv(k)
	}
	path := filepath.Join(t.TempDir(), ".env")
	content := `# comment
ANTHROPIC_API_KEY=sk-from-file
export CLAUDE_MODEL="claude-sonnet-5-5"
DB_PATH='my bot.db'
BANKROLL_USD=250 # trailing comment
MIN_EDGE=0.01

KALSHI_KEY_ID=
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadDotEnv(path); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"ANTHROPIC_API_KEY": "sk-from-file",
		"CLAUDE_MODEL":      "claude-sonnet-5-5",
		"DB_PATH":           "my bot.db",
		"BANKROLL_USD":      "250",
		// The real environment wins over the file.
		"MIN_EDGE":      "0.09",
		"KALSHI_KEY_ID": "",
	}
	for k, v := range want {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}

	if err := LoadDotEnv(filepath.Join(t.TempDir(), "missing.env")); err != nil {
		t.Errorf("a missing file should be ignored: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.env")
	os.WriteFile(bad, []byte("NOT A PAIR\n"), 0o600)
	if err := LoadDotEnv(bad); err == nil {
		t.Error("malformed line was accepted")
	}
}
