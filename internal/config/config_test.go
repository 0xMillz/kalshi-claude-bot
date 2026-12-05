package config

import (
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func setEnv(t *testing.T, vars map[string]string) {
	t.Helper()
	names, renamed := Settings()
	for _, k := range names {
		t.Setenv(k, "")
	}
	for k := range renamed {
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
	if c.Model != "claude-sonnet-4-6" || c.MaxSpread != 0.10 || c.MinTimeToExpiry != 24*time.Hour ||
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
	if c.LogLevel != slog.LevelDebug || c.LogFormat != "json" || c.WebSearch || !c.HasKalshiCredentials() {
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
		"MIN_EDGE", "MAX_BET_PCT", "POLL_INTERVAL_SECONDS", "LOG_LEVEL", "AI_EFFORT",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
}

func TestNewSettingNamesWinOverFormerOnes(t *testing.T) {
	setEnv(t, map[string]string{
		"ANTHROPIC_API_KEY": "old-key", "AI_API_KEY": "new-key",
		"CLAUDE_MODEL": "claude-opus-5-5", "CLAUDE_MAX_SEARCHES": "5", "AI_MAX_SEARCHES": "2",
	})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Provider != ProviderAnthropic || c.APIKey != "new-key" || c.Model != "claude-opus-5-5" || c.MaxSearches != 2 {
		t.Errorf("provider=%q key=%q model=%q searches=%d", c.Provider, c.APIKey, c.Model, c.MaxSearches)
	}
	if c.Pricing.InputPerMTok != 4 {
		t.Errorf("list price not applied: %+v", c.Pricing)
	}
}

func TestOpenAIProvider(t *testing.T) {
	setEnv(t, map[string]string{"AI_PROVIDER": "OpenAI", "AI_API_KEY": "k", "AI_MODEL": "some-model", "AI_EFFORT": "minimal"})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Provider != ProviderOpenAI || c.BaseURL != "https://api.openai.com/v1" || c.WebSearch || c.Pricing.Known() {
		t.Errorf("config = %+v", c)
	}

	setEnv(t, map[string]string{"AI_PROVIDER": "openai", "AI_MODEL": "llama", "AI_BASE_URL": "http://localhost:11434/v1/"})
	if c, err = Load(); err != nil || c.BaseURL != "http://localhost:11434/v1" {
		t.Errorf("local server without a key: base=%q err=%v", c.BaseURL, err)
	}

	for want, vars := range map[string]map[string]string{
		"AI_MODEL is required":   {"AI_PROVIDER": "openai", "AI_API_KEY": "k"},
		"AI_API_KEY is required": {"AI_PROVIDER": "openai", "AI_MODEL": "m"},
		"AI_PROVIDER must be":    {"AI_PROVIDER": "gemini", "AI_API_KEY": "k"},
		"MONTHLY_BUDGET_USD needs a price": {
			"AI_PROVIDER": "openai", "AI_API_KEY": "k", "AI_MODEL": "m", "MONTHLY_BUDGET_USD": "50"},
	} {
		setEnv(t, vars)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: err = %v, want %q", vars, err, want)
		}
	}
}

func TestForecastWeight(t *testing.T) {
	setEnv(t, map[string]string{"AI_API_KEY": "k"})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.ForecastWeightAuto || c.ForecastWeightPrior != 0.5 || c.ForecastWeightPriorMarkets != 20 {
		t.Errorf("defaults: auto=%v prior=%v markets=%v", c.ForecastWeightAuto, c.ForecastWeightPrior, c.ForecastWeightPriorMarkets)
	}

	setEnv(t, map[string]string{"AI_API_KEY": "k", "FORECAST_WEIGHT": "0.3"})
	if c, err = Load(); err != nil || c.ForecastWeightAuto || c.ForecastWeight != 0.3 {
		t.Errorf("fixed weight: auto=%v weight=%v err=%v", c.ForecastWeightAuto, c.ForecastWeight, err)
	}

	setEnv(t, map[string]string{"AI_API_KEY": "k"})
	if c, err = Load(); err != nil || c.CloseCategoryMinMarkets != 5 {
		t.Errorf("CLOSE_CATEGORY_MIN_MARKETS default = %d, err = %v", c.CloseCategoryMinMarkets, err)
	}
	setEnv(t, map[string]string{"AI_API_KEY": "k", "CLOSE_CATEGORY_MIN_MARKETS": "1"})
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "CLOSE_CATEGORY_MIN_MARKETS") {
		t.Errorf("CLOSE_CATEGORY_MIN_MARKETS=1: err = %v", err)
	}

	for _, bad := range []map[string]string{
		{"FORECAST_WEIGHT": "1.2"}, {"FORECAST_WEIGHT": "often"}, {"FORECAST_WEIGHT_PRIOR": "2"}, {"FORECAST_WEIGHT_PRIOR_MARKETS": "-1"},
	} {
		bad["AI_API_KEY"] = "k"
		setEnv(t, bad)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FORECAST_WEIGHT") {
			t.Errorf("%v: err = %v", bad, err)
		}
	}
}

func TestNeedsModelSetup(t *testing.T) {
	setEnv(t, nil)
	if !NeedsModelSetup() {
		t.Error("an empty environment should need setup")
	}
	for _, key := range []string{"AI_PROVIDER", "AI_API_KEY", "ANTHROPIC_API_KEY"} {
		setEnv(t, map[string]string{key: "x"})
		if NeedsModelSetup() {
			t.Errorf("%s is set but setup is still wanted", key)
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

func TestScreening(t *testing.T) {
	setEnv(t, map[string]string{"AI_API_KEY": "k"})
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.ScreenModel != "" || c.ScreenEdgeShare != 0.5 || c.ScreenMaxSearches != 1 || c.ReevalShare != 0.25 {
		t.Errorf("defaults: model=%q share=%v searches=%d reeval share=%v", c.ScreenModel, c.ScreenEdgeShare, c.ScreenMaxSearches, c.ReevalShare)
	}

	setEnv(t, map[string]string{"AI_API_KEY": "k", "AI_MODEL": "claude-sonnet-5-5", "SCREEN_MODEL": "claude-haiku-5-5"})
	if c, err = Load(); err != nil {
		t.Fatal(err)
	}
	if !c.ScreenWebSearch || c.ScreenPricing.InputPerMTok != 0.10 || c.ScreenPricing.OutputPerMTok != 0.50 ||
		c.ScreenPricing.PerSearch != c.Pricing.PerSearch || c.Pricing.InputPerMTok != 2 {
		t.Errorf("screen pricing = %+v, main = %+v, web search = %v", c.ScreenPricing, c.Pricing, c.ScreenWebSearch)
	}

	// A screen model with no known price is costed as the main model, so
	// spend is over-counted and not missed.
	setEnv(t, map[string]string{"AI_API_KEY": "k", "AI_MODEL": "claude-sonnet-5-5", "SCREEN_MODEL": "some-new-model"})
	if c, err = Load(); err != nil || c.ScreenPricing != c.Pricing {
		t.Errorf("screen pricing = %+v, want %+v; err = %v", c.ScreenPricing, c.Pricing, err)
	}

	setEnv(t, map[string]string{"AI_PROVIDER": "openai", "AI_API_KEY": "k", "AI_MODEL": "big", "SCREEN_MODEL": "small",
		"SCREEN_INPUT_USD_PER_MTOK": "0.2", "SCREEN_OUTPUT_USD_PER_MTOK": "0.8"})
	if c, err = Load(); err != nil || c.ScreenWebSearch || c.ScreenPricing.InputPerMTok != 0.2 || c.ScreenPricing.OutputPerMTok != 0.8 {
		t.Errorf("openai screen: web search = %v, pricing = %+v, err = %v", c.ScreenWebSearch, c.ScreenPricing, err)
	}

	for name, value := range map[string]string{"SCREEN_EDGE_SHARE": "1.5", "SCREEN_MAX_SEARCHES": "0", "REEVAL_INTERVAL_SHARE": "2"} {
		setEnv(t, map[string]string{"AI_API_KEY": "k", name: value})
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%s: err = %v", name, value, err)
		}
	}
}

func TestExampleFileListsExactlyTheSettingsTheBotReads(t *testing.T) {
	d, err := CompareDotEnv(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	if !d.Empty() {
		t.Errorf(".env.example is out of step with config.Load: missing %v, renamed %v, unknown %v", d.Missing, d.Renamed, d.Unknown)
	}
}

func TestExampleFileShowsTheDefaults(t *testing.T) {
	setEnv(t, map[string]string{"AI_API_KEY": "sk-test"})
	want, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	vars, err := readDotEnv(filepath.Join("..", "..", ".env.example"))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vars {
		if v.key != "AI_API_KEY" {
			t.Setenv(v.key, v.value)
		}
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loading .env.example changes the configuration from the defaults:\n got %+v\nwant %+v", got, want)
	}
}

func TestCompareDotEnv(t *testing.T) {
	names, _ := Settings()
	var b strings.Builder
	for _, name := range names {
		switch name {
		case "MIN_EDGE":
		case "AI_MODEL":
			b.WriteString("CLAUDE_MODEL=claude-sonnet-5-5\n")
		default:
			b.WriteString(name + "=\n")
		}
	}
	b.WriteString("MIN_EGDE=0.05\n")
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := CompareDotEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	want := EnvFileDiff{
		Missing: []string{"MIN_EDGE"},
		Renamed: []string{"CLAUDE_MODEL (now AI_MODEL)"},
		Unknown: []string{"MIN_EGDE"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if d, err := CompareDotEnv(filepath.Join(t.TempDir(), "missing.env")); err != nil || !d.Empty() {
		t.Errorf("a missing file should differ in nothing: %+v, %v", d, err)
	}
}
