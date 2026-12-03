// Command bot scans Kalshi markets, forecasts them with Claude, and trades
// where the forecast and the price disagree by more than fees and a margin.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"kalshi-claude-bot/internal/bot"
	"kalshi-claude-bot/internal/config"
	"kalshi-claude-bot/internal/forecaster"
	"kalshi-claude-bot/internal/kalshi"
	"kalshi-claude-bot/internal/logging"
	"kalshi-claude-bot/internal/store"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	envFile := flag.String("env", ".env", "file of KEY=VALUE settings to load; variables already set in the environment win")
	once := flag.Bool("once", false, "run a single cycle and exit")
	reportOnly := flag.Bool("report", false, "print a Markdown report scoring past forecasts against how their markets resolved, then exit")
	flag.Parse()

	if err := config.LoadDotEnv(*envFile); err != nil {
		return fmt.Errorf("load %s: %w", *envFile, err)
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	logger := logging.New(os.Stderr, cfg.LogFormat, cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var signer *kalshi.Signer
	if cfg.HasKalshiCredentials() {
		if signer, err = kalshi.LoadSigner(cfg.KalshiKeyID, cfg.KalshiPrivateKeyPath); err != nil {
			return err
		}
	}
	client, err := kalshi.NewClient(cfg.KalshiBaseURL, signer, kalshi.WithLogger(logger))
	if err != nil {
		return err
	}

	st, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	fc := forecaster.NewClaude(forecaster.ClaudeConfig{
		APIKey:      cfg.AnthropicAPIKey,
		Model:       cfg.ClaudeModel,
		Effort:      cfg.ClaudeEffort,
		WebSearch:   cfg.ClaudeWebSearch,
		MaxSearches: cfg.ClaudeMaxSearches,
	})

	b := bot.New(cfg, client, fc, st, logger)
	if *reportOnly {
		return b.Report(ctx, os.Stdout)
	}
	logStartup(logger, cfg, client)
	if err := b.Preflight(ctx); err != nil {
		return err
	}

	if *once {
		err = b.RunCycle(ctx)
	} else {
		err = b.Run(ctx)
	}
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	if ctx.Err() != nil {
		logger.Info("shutdown signal received; stopped")
	}
	return err
}

func logStartup(logger *slog.Logger, cfg config.Config, client *kalshi.Client) {
	env := "production"
	if client.IsDemo() {
		env = "demo"
	}
	attrs := []any{
		"kalshi_env", env, "kalshi_base_url", cfg.KalshiBaseURL, "model", cfg.ClaudeModel,
		"web_search", cfg.ClaudeWebSearch, "bankroll_usd", cfg.BankrollUSD, "min_edge", cfg.MinEdge,
		"kelly_fraction", cfg.KellyFraction, "max_bet_pct", cfg.MaxBetPct,
		"max_daily_loss_usd", cfg.MaxDailyLossUSD, "poll_interval", cfg.PollInterval, "db", cfg.DBPath,
	}
	if cfg.MonthlyBudgetUSD > 0 {
		attrs = append(attrs, "monthly_budget_usd", cfg.MonthlyBudgetUSD)
	}
	if cfg.AutoTransfer {
		attrs = append(attrs, "auto_transfer", true)
	}
	if cfg.SellAboveForecast {
		attrs = append(attrs, "sell_above_forecast", true)
	}
	if cfg.ReviewPositions {
		attrs = append(attrs, "review_positions", true)
	}
	switch {
	case cfg.DryRun:
		logger.Info("starting in DRY RUN mode: orders are logged, never sent", attrs...)
	case env == "production":
		logger.Warn("starting in LIVE mode on PRODUCTION: real orders will be placed with real money", attrs...)
	default:
		logger.Info("starting in LIVE mode on the demo exchange", attrs...)
	}
}
