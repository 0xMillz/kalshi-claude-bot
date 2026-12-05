// Package config loads the bot's settings from environment variables.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"kalshi-claude-bot/internal/budget"
	"kalshi-claude-bot/internal/forecaster"
)

type Config struct {
	KalshiBaseURL        string
	KalshiKeyID          string
	KalshiPrivateKeyPath string

	// Provider is ProviderAnthropic or ProviderOpenAI; the latter is any
	// endpoint that speaks the OpenAI chat completions API.
	Provider string
	APIKey   string
	Model    string
	// BaseURL is the API root. Empty means the provider's own endpoint.
	BaseURL     string
	Effort      string
	WebSearch   bool
	MaxSearches int

	// ScreenModel, when set, forecasts each new market first with this
	// cheaper model; the full model runs only where the screen's forecast
	// leaves at least ScreenEdgeShare of MinEdge.
	ScreenModel       string
	ScreenWebSearch   bool
	ScreenMaxSearches int
	ScreenEdgeShare   float64
	// ScreenPricing is the main model's pricing when the screen model's
	// own price is not known, which overstates what screens cost.
	ScreenPricing budget.Pricing

	// MonthlyBudgetUSD paces model spend across the calendar month; 0 turns
	// pacing off.
	MonthlyBudgetUSD float64
	// Pricing is zero when the model's price is not known, in which case
	// costs are not reported.
	Pricing budget.Pricing

	BankrollUSD         float64
	MinEdge             float64
	MaxEdge             float64
	KellyFraction       float64
	MaxBetPct           float64
	MaxTotalExposurePct float64
	// MaxRelatedExposurePct caps the cost basis of positions whose series
	// share a tag, as a fraction of bankroll. Zero disables the cap.
	MaxRelatedExposurePct float64
	MaxDailyLossUSD       float64
	TakerFeeRate          float64

	// ForecastWeightAuto fits the trust placed in the forecast against the
	// market price from the bot's own resolved markets. Otherwise
	// ForecastWeight is used as given: 1 trades on the forecast alone.
	ForecastWeightAuto bool
	ForecastWeight     float64
	// ForecastWeightPrior is the weight assumed before any market has
	// resolved, and ForecastWeightPriorMarkets how many resolved markets
	// it counts for against the fitted value.
	ForecastWeightPrior        float64
	ForecastWeightPriorMarkets float64
	// CloseCategoryMinMarkets is how many resolved markets a category needs
	// before it can be closed for scoring clearly worse than the price.
	// Zero never closes one. It applies only when the weight is fitted.
	CloseCategoryMinMarkets int
	// NeverCloseCategories keep their fitted weight whatever their record.
	NeverCloseCategories []string

	MaxSpread       float64
	MinTimeToExpiry time.Duration
	MaxTimeToExpiry time.Duration
	MinVolume24h    float64
	SeriesTickers   []string
	// ExcludeCategories are Kalshi series categories the bot stays out of,
	// matched without regard to case.
	ExcludeCategories []string

	PollInterval   time.Duration
	ReevalInterval time.Duration
	// ReevalShare lets a forecast of a market the bot does not hold stand
	// for this share of the time left to expiry when that is longer than
	// ReevalInterval, up to ReviewMaxInterval. Zero keeps ReevalInterval.
	ReevalShare          float64
	StalePriceMove       float64
	OrderCooldown        time.Duration
	MaxForecastsPerCycle int
	MaxForecastsPerDay   int
	MaxForecastsPerEvent int
	MaxMarketsPerScan    int

	DryRun bool
	// AutoTransfer lets the bot move cash between Kalshi exchange shards to
	// fund an order. The API key needs the transfer scope.
	AutoTransfer bool
	// SellAboveForecast sells a position once the market bids more for it,
	// after the fee, than the latest forecast says it is worth.
	SellAboveForecast bool
	// ReviewPositions re-forecasts held positions so the exit rule works
	// from a current estimate.
	ReviewPositions bool
	// ReviewIntervalShare schedules a review once the forecast's age reaches
	// this share of the time left to settlement, up to ReviewMaxInterval.
	ReviewIntervalShare float64
	ReviewMaxInterval   time.Duration
	// ReviewMinValueMultiple skips a review of a position worth less than
	// this many times what a forecast costs. Zero disables it.
	ReviewMinValueMultiple float64
	DBPath                 string
	LogLevel               slog.Level
	LogFormat              string
}

const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"

	defaultAnthropicModel = "claude-sonnet-4-6"
)

// NeedsModelSetup reports whether nothing in the environment says which
// model API to use, the state of a first run.
func NeedsModelSetup() bool {
	for _, key := range []string{"AI_PROVIDER", "AI_API_KEY", "ANTHROPIC_API_KEY"} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return false
		}
	}
	return true
}

// HasKalshiCredentials reports whether signed requests are possible.
func (c Config) HasKalshiCredentials() bool {
	return c.KalshiKeyID != "" && c.KalshiPrivateKeyPath != ""
}

// Load reads the configuration from the environment, reporting every invalid
// or missing setting at once.
func Load() (Config, error) {
	c, r := load()
	return c, errors.Join(r.errs...)
}

// Settings returns the name of every variable Load reads, in the order it
// reads them, and the names some had before, each mapped to its current one.
func Settings() (names []string, renamed map[string]string) {
	_, r := load()
	return r.names, r.renamed
}

func load() (Config, *reader) {
	r := &reader{renamed: map[string]string{}}
	c := Config{
		KalshiBaseURL:        r.str("KALSHI_BASE_URL", "https://external-api.demo.kalshi.co/trade-api/v2"),
		KalshiKeyID:          r.str("KALSHI_KEY_ID", ""),
		KalshiPrivateKeyPath: r.str("KALSHI_PRIVATE_KEY_PATH", ""),

		Provider:    strings.ToLower(r.str("AI_PROVIDER", ProviderAnthropic)),
		APIKey:      r.str(r.either("AI_API_KEY", "ANTHROPIC_API_KEY"), ""),
		Model:       r.str(r.either("AI_MODEL", "CLAUDE_MODEL"), ""),
		BaseURL:     strings.TrimRight(r.str("AI_BASE_URL", ""), "/"),
		Effort:      strings.ToLower(r.str(r.either("AI_EFFORT", "CLAUDE_EFFORT"), "")),
		WebSearch:   r.boolean(r.either("AI_WEB_SEARCH", "CLAUDE_WEB_SEARCH"), true),
		MaxSearches: r.integer(r.either("AI_MAX_SEARCHES", "CLAUDE_MAX_SEARCHES"), 3),

		ScreenModel:       r.str("SCREEN_MODEL", ""),
		ScreenWebSearch:   r.boolean("SCREEN_WEB_SEARCH", true),
		ScreenMaxSearches: r.integer("SCREEN_MAX_SEARCHES", 1),
		ScreenEdgeShare:   r.float("SCREEN_EDGE_SHARE", 0.5),
		ScreenPricing: budget.Pricing{
			InputPerMTok:  r.float("SCREEN_INPUT_USD_PER_MTOK", 0),
			OutputPerMTok: r.float("SCREEN_OUTPUT_USD_PER_MTOK", 0),
		},

		MonthlyBudgetUSD: r.float("MONTHLY_BUDGET_USD", 0),
		Pricing: budget.Pricing{
			InputPerMTok:  r.float(r.either("AI_INPUT_USD_PER_MTOK", "CLAUDE_INPUT_USD_PER_MTOK"), 0),
			OutputPerMTok: r.float(r.either("AI_OUTPUT_USD_PER_MTOK", "CLAUDE_OUTPUT_USD_PER_MTOK"), 0),
			PerSearch:     r.float("WEB_SEARCH_USD_PER_1000", 10) / 1000,
		},

		BankrollUSD:           r.float("BANKROLL_USD", 100),
		MinEdge:               r.float("MIN_EDGE", 0.05),
		MaxEdge:               r.float("MAX_EDGE", 0.30),
		KellyFraction:         r.float("KELLY_FRACTION", 0.25),
		MaxBetPct:             r.float("MAX_BET_PCT", 0.02),
		MaxTotalExposurePct:   r.float("MAX_TOTAL_EXPOSURE_PCT", 0.50),
		MaxRelatedExposurePct: r.float("MAX_RELATED_EXPOSURE_PCT", 0.10),
		MaxDailyLossUSD:       r.float("MAX_DAILY_LOSS_USD", 10),
		TakerFeeRate:          r.float("TAKER_FEE_RATE", 0.07),

		ForecastWeightPrior:        r.float("FORECAST_WEIGHT_PRIOR", 0.5),
		ForecastWeightPriorMarkets: r.float("FORECAST_WEIGHT_PRIOR_MARKETS", 20),
		CloseCategoryMinMarkets:    r.integer("CLOSE_CATEGORY_MIN_MARKETS", 5),
		NeverCloseCategories:       r.list("NEVER_CLOSE_CATEGORIES"),

		MaxSpread:       r.float("MAX_SPREAD_CENTS", 10) / 100,
		MinTimeToExpiry: r.duration("MIN_HOURS_TO_EXPIRY", 24, time.Hour),
		MaxTimeToExpiry: r.duration("MAX_DAYS_TO_EXPIRY", 30, 24*time.Hour),
		MinVolume24h:    r.float("MIN_VOLUME_24H", 500),
		SeriesTickers:   r.list("SERIES_TICKERS"),

		ExcludeCategories: r.list("EXCLUDE_CATEGORIES"),

		PollInterval:         r.duration("POLL_INTERVAL_SECONDS", 300, time.Second),
		ReevalInterval:       r.duration("REEVAL_INTERVAL_HOURS", 6, time.Hour),
		ReevalShare:          r.float("REEVAL_INTERVAL_SHARE", 0.25),
		StalePriceMove:       r.float("STALE_PRICE_MOVE_CENTS", 5) / 100,
		OrderCooldown:        r.duration("ORDER_COOLDOWN_HOURS", 24, time.Hour),
		MaxForecastsPerCycle: r.integer("MAX_FORECASTS_PER_CYCLE", 10),
		MaxForecastsPerDay:   r.integer("MAX_FORECASTS_PER_DAY", 200),
		MaxForecastsPerEvent: r.integer("MAX_FORECASTS_PER_EVENT", 2),
		MaxMarketsPerScan:    r.integer("MAX_MARKETS_PER_SCAN", 10000),

		DryRun:       r.boolean("DRY_RUN", true),
		AutoTransfer: r.boolean("AUTO_TRANSFER", false),

		SellAboveForecast:      r.boolean("SELL_ABOVE_FORECAST", false),
		ReviewPositions:        r.boolean("REVIEW_POSITIONS", false),
		ReviewIntervalShare:    r.float("REVIEW_INTERVAL_SHARE", 0.5),
		ReviewMaxInterval:      r.duration("REVIEW_MAX_INTERVAL_DAYS", 7, 24*time.Hour),
		ReviewMinValueMultiple: r.float("REVIEW_MIN_VALUE_MULTIPLE", 10),
		DBPath:                 r.str("DB_PATH", "kalshi-bot.db"),
		LogFormat:              strings.ToLower(r.str("LOG_FORMAT", "auto")),
	}
	if raw := strings.ToLower(r.str("FORECAST_WEIGHT", "auto")); raw == "auto" {
		c.ForecastWeightAuto = true
	} else {
		c.ForecastWeight = r.float("FORECAST_WEIGHT", 1)
	}
	switch c.Provider {
	case ProviderAnthropic:
		if c.Model == "" {
			c.Model = defaultAnthropicModel
		}
		if !c.Pricing.Known() {
			c.Pricing.InputPerMTok, c.Pricing.OutputPerMTok, _ = budget.ListPrice(c.Model)
		}
		if !c.ScreenPricing.Known() {
			c.ScreenPricing.InputPerMTok, c.ScreenPricing.OutputPerMTok, _ = budget.ListPrice(c.ScreenModel)
		}
	case ProviderOpenAI:
		if c.BaseURL == "" {
			c.BaseURL = forecaster.DefaultOpenAIBaseURL
		}
		// The chat completions API has no search tool that works across
		// the services that implement it.
		c.WebSearch = false
		c.ScreenWebSearch = false
	}
	c.ScreenPricing.PerSearch = c.Pricing.PerSearch
	if !c.ScreenPricing.Known() {
		c.ScreenPricing = c.Pricing
	}
	if err := c.LogLevel.UnmarshalText([]byte(r.str("LOG_LEVEL", "info"))); err != nil {
		r.fail("LOG_LEVEL", "must be debug, info, warn, or error")
	}
	r.errs = append(r.errs, c.validate()...)
	return c, r
}

func (c Config) validate() []error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	switch c.Provider {
	case ProviderAnthropic:
		check(c.APIKey != "", "AI_API_KEY (or ANTHROPIC_API_KEY) is required")
		switch c.Effort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			check(false, "AI_EFFORT must be low, medium, high, xhigh, or max")
		}
	case ProviderOpenAI:
		check(c.Model != "", "AI_MODEL is required when AI_PROVIDER=openai")
		// Local servers such as Ollama take no key.
		check(c.APIKey != "" || c.BaseURL != forecaster.DefaultOpenAIBaseURL, "AI_API_KEY is required")
	default:
		check(false, "AI_PROVIDER must be anthropic or openai")
	}
	check((c.KalshiKeyID == "") == (c.KalshiPrivateKeyPath == ""),
		"KALSHI_KEY_ID and KALSHI_PRIVATE_KEY_PATH must be set together")
	check(c.DryRun || c.HasKalshiCredentials(),
		"KALSHI_KEY_ID and KALSHI_PRIVATE_KEY_PATH are required when DRY_RUN=false")
	check(c.BankrollUSD > 0, "BANKROLL_USD must be positive")
	check(c.MinEdge > 0 && c.MinEdge < 1, "MIN_EDGE must be between 0 and 1 (dollars of edge per contract)")
	check(c.MaxEdge == 0 || c.MaxEdge > c.MinEdge, "MAX_EDGE must be greater than MIN_EDGE, or 0 to disable")
	check(c.KellyFraction > 0 && c.KellyFraction <= 1, "KELLY_FRACTION must be in (0, 1]")
	check(c.MaxBetPct > 0 && c.MaxBetPct <= 1, "MAX_BET_PCT must be in (0, 1]")
	check(!c.ReviewPositions || c.SellAboveForecast, "REVIEW_POSITIONS needs SELL_ABOVE_FORECAST=true; a review only matters if it can lead to a sale")
	check(c.ReviewIntervalShare > 0 && c.ReviewIntervalShare <= 1, "REVIEW_INTERVAL_SHARE must be in (0, 1]")
	check(c.ReviewMaxInterval > 0, "REVIEW_MAX_INTERVAL_DAYS must be positive")
	check(c.ReviewMinValueMultiple >= 0, "REVIEW_MIN_VALUE_MULTIPLE must not be negative")
	check(c.MaxTotalExposurePct > 0 && c.MaxTotalExposurePct <= 1, "MAX_TOTAL_EXPOSURE_PCT must be in (0, 1]")
	check(c.MaxRelatedExposurePct >= 0 && c.MaxRelatedExposurePct <= 1, "MAX_RELATED_EXPOSURE_PCT must be in [0, 1]; 0 disables the cap")
	check(c.MaxDailyLossUSD > 0, "MAX_DAILY_LOSS_USD must be positive")
	check(c.ForecastWeight >= 0 && c.ForecastWeight <= 1, "FORECAST_WEIGHT must be auto or a number from 0 to 1")
	check(c.ForecastWeightPrior >= 0 && c.ForecastWeightPrior <= 1, "FORECAST_WEIGHT_PRIOR must be from 0 to 1")
	check(c.ForecastWeightPriorMarkets >= 0, "FORECAST_WEIGHT_PRIOR_MARKETS must not be negative")
	check(c.CloseCategoryMinMarkets == 0 || c.CloseCategoryMinMarkets >= 2,
		"CLOSE_CATEGORY_MIN_MARKETS must be at least 2, or 0 to disable")
	check(c.TakerFeeRate >= 0 && c.TakerFeeRate < 1, "TAKER_FEE_RATE must be in [0, 1)")
	check(c.MaxSpread > 0 && c.MaxSpread < 1, "MAX_SPREAD_CENTS must be between 0 and 100")
	check(c.MinTimeToExpiry >= 0, "MIN_HOURS_TO_EXPIRY must not be negative")
	check(c.MaxTimeToExpiry == 0 || c.MaxTimeToExpiry > c.MinTimeToExpiry,
		"MAX_DAYS_TO_EXPIRY must be later than MIN_HOURS_TO_EXPIRY, or 0 to disable")
	check(c.PollInterval >= 10*time.Second, "POLL_INTERVAL_SECONDS must be at least 10")
	check(c.ReevalInterval > 0, "REEVAL_INTERVAL_HOURS must be positive")
	check(c.ReevalShare >= 0 && c.ReevalShare <= 1, "REEVAL_INTERVAL_SHARE must be from 0 to 1")
	check(c.ScreenEdgeShare >= 0 && c.ScreenEdgeShare <= 1, "SCREEN_EDGE_SHARE must be from 0 to 1")
	check(c.ScreenMaxSearches > 0, "SCREEN_MAX_SEARCHES must be positive")
	check(c.ScreenPricing.InputPerMTok >= 0 && c.ScreenPricing.OutputPerMTok >= 0,
		"SCREEN_INPUT_USD_PER_MTOK and SCREEN_OUTPUT_USD_PER_MTOK must not be negative")
	check(c.StalePriceMove >= 0, "STALE_PRICE_MOVE_CENTS must not be negative")
	check(c.OrderCooldown >= 0, "ORDER_COOLDOWN_HOURS must not be negative")
	check(c.MaxForecastsPerCycle > 0, "MAX_FORECASTS_PER_CYCLE must be positive")
	check(c.MaxForecastsPerDay > 0, "MAX_FORECASTS_PER_DAY must be positive")
	check(c.MaxForecastsPerEvent > 0, "MAX_FORECASTS_PER_EVENT must be positive")
	check(c.MaxMarketsPerScan > 0, "MAX_MARKETS_PER_SCAN must be positive")
	check(c.MaxSearches > 0, "AI_MAX_SEARCHES must be positive")
	check(c.MonthlyBudgetUSD >= 0, "MONTHLY_BUDGET_USD must not be negative")
	check(c.Pricing.InputPerMTok >= 0 && c.Pricing.OutputPerMTok >= 0 && c.Pricing.PerSearch >= 0,
		"AI_INPUT_USD_PER_MTOK, AI_OUTPUT_USD_PER_MTOK and WEB_SEARCH_USD_PER_1000 must not be negative")
	check(c.MonthlyBudgetUSD == 0 || c.Pricing.Known(),
		"MONTHLY_BUDGET_USD needs a price for AI_MODEL %q: set AI_INPUT_USD_PER_MTOK and AI_OUTPUT_USD_PER_MTOK", c.Model)
	check(slices.Contains([]string{"auto", "pretty", "text", "json"}, c.LogFormat), "LOG_FORMAT must be auto, pretty, text or json")
	return errs
}

// either returns the first of the keys that is set, so a setting keeps
// working under the name it had before other providers were supported.
func (r *reader) either(key, former string) string {
	r.renamed[former] = key
	r.note(key)
	if strings.TrimSpace(os.Getenv(key)) == "" && strings.TrimSpace(os.Getenv(former)) != "" {
		return former
	}
	return key
}

type reader struct {
	errs    []error
	names   []string
	renamed map[string]string
}

func (r *reader) note(key string) {
	if _, former := r.renamed[key]; !former && !slices.Contains(r.names, key) {
		r.names = append(r.names, key)
	}
}

func (r *reader) fail(key, problem string) {
	r.errs = append(r.errs, fmt.Errorf("%s %s", key, problem))
}

func (r *reader) str(key, fallback string) string {
	r.note(key)
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func (r *reader) float(key string, fallback float64) float64 {
	raw := r.str(key, "")
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		r.fail(key, "must be a number")
		return fallback
	}
	return v
}

func (r *reader) integer(key string, fallback int) int {
	raw := r.str(key, "")
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		r.fail(key, "must be a whole number")
		return fallback
	}
	return v
}

func (r *reader) boolean(key string, fallback bool) bool {
	raw := r.str(key, "")
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		r.fail(key, "must be true or false")
		return fallback
	}
	return v
}

// duration reads a number expressed in unit, e.g. hours or seconds.
func (r *reader) duration(key string, fallback float64, unit time.Duration) time.Duration {
	return time.Duration(r.float(key, fallback) * float64(unit))
}

func (r *reader) list(key string) []string {
	var out []string
	for _, item := range strings.Split(r.str(key, ""), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// LoadDotEnv sets variables from a KEY=VALUE file without overriding ones
// already present in the environment. A missing file is not an error.
func LoadDotEnv(path string) error {
	vars, err := readDotEnv(path)
	if err != nil {
		return err
	}
	for _, v := range vars {
		if _, set := os.LookupEnv(v.key); !set {
			if err := os.Setenv(v.key, v.value); err != nil {
				return fmt.Errorf("%s:%d: %w", path, v.line, err)
			}
		}
	}
	return nil
}

// EnvFileDiff is how the names in a KEY=VALUE file differ from the settings
// the bot reads.
type EnvFileDiff struct {
	// Missing settings are not in the file and run on their defaults.
	Missing []string
	// Renamed entries still work under a former name, given as "OLD (now NEW)".
	Renamed []string
	// Unknown entries are not settings and have no effect.
	Unknown []string
}

func (d EnvFileDiff) Empty() bool {
	return len(d.Missing)+len(d.Renamed)+len(d.Unknown) == 0
}

// CompareDotEnv reports how the names in the file at path differ from
// Settings. A missing file differs in nothing.
func CompareDotEnv(path string) (EnvFileDiff, error) {
	vars, err := readDotEnv(path)
	if err != nil || vars == nil {
		return EnvFileDiff{}, err
	}
	names, renamed := Settings()
	present := map[string]bool{}
	var d EnvFileDiff
	for _, v := range vars {
		switch now, former := renamed[v.key]; {
		case former:
			present[now] = true
			d.Renamed = append(d.Renamed, fmt.Sprintf("%s (now %s)", v.key, now))
		case slices.Contains(names, v.key):
			present[v.key] = true
		default:
			d.Unknown = append(d.Unknown, v.key)
		}
	}
	for _, name := range names {
		if !present[name] {
			d.Missing = append(d.Missing, name)
		}
	}
	return d, nil
}

type envVar struct {
	key, value string
	line       int
}

// readDotEnv returns nil for a missing file.
func readDotEnv(path string) ([]envVar, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	vars := []envVar{}
	scanner := bufio.NewScanner(f)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, n)
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		} else if i := strings.Index(value, " #"); i >= 0 {
			value = strings.TrimSpace(value[:i])
		}
		vars = append(vars, envVar{key, value, n})
	}
	return vars, scanner.Err()
}
