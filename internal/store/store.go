// Package store persists the bot's state in SQLite: forecast history (which
// doubles as the evaluation cache), every order decision, and the daily
// equity baseline behind the loss circuit breaker.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS forecasts (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	ticker          TEXT    NOT NULL,
	event_ticker    TEXT    NOT NULL DEFAULT '',
	model           TEXT    NOT NULL DEFAULT '',
	probability     REAL    NOT NULL DEFAULT 0,
	settlement_risk TEXT    NOT NULL DEFAULT '',
	confidence      TEXT    NOT NULL DEFAULT '',
	reasoning       TEXT    NOT NULL DEFAULT '',
	error           TEXT    NOT NULL DEFAULT '',
	fee_rate        REAL    NOT NULL DEFAULT 0,
	yes_mid         REAL    NOT NULL DEFAULT 0,
	input_tokens    INTEGER NOT NULL DEFAULT 0,
	output_tokens   INTEGER NOT NULL DEFAULT 0,
	web_searches    INTEGER NOT NULL DEFAULT 0,
	evaluated_at    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS forecasts_ticker_time ON forecasts (ticker, evaluated_at DESC);
CREATE INDEX IF NOT EXISTS forecasts_time ON forecasts (evaluated_at);

CREATE TABLE IF NOT EXISTS orders (
	client_order_id TEXT    PRIMARY KEY,
	order_id        TEXT    NOT NULL DEFAULT '',
	ticker          TEXT    NOT NULL,
	event_ticker    TEXT    NOT NULL DEFAULT '',
	side            TEXT    NOT NULL,
	price           REAL    NOT NULL,
	contracts       INTEGER NOT NULL,
	filled          REAL    NOT NULL DEFAULT 0,
	cost_usd        REAL    NOT NULL DEFAULT 0,
	fee_usd         REAL    NOT NULL DEFAULT 0,
	status          TEXT    NOT NULL,
	dry_run         INTEGER NOT NULL,
	probability     REAL    NOT NULL DEFAULT 0,
	net_edge        REAL    NOT NULL DEFAULT 0,
	error           TEXT    NOT NULL DEFAULT '',
	closes_at       INTEGER NOT NULL DEFAULT 0,
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS orders_ticker_time ON orders (ticker, created_at);
CREATE INDEX IF NOT EXISTS orders_status ON orders (status);

CREATE TABLE IF NOT EXISTS outcomes (
	ticker      TEXT    PRIMARY KEY,
	result      TEXT    NOT NULL,
	title       TEXT    NOT NULL DEFAULT '',
	category    TEXT    NOT NULL DEFAULT '',
	settled_at  INTEGER NOT NULL DEFAULT 0,
	recorded_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS daily_equity (
	day         TEXT    PRIMARY KEY,
	start_cents INTEGER NOT NULL,
	last_cents  INTEGER NOT NULL,
	halted_at   INTEGER NOT NULL DEFAULT 0
);
`

type OrderStatus string

const (
	// OrderPending is written before the request is sent, so a crash between
	// the write and the response still leaves a record to reconcile.
	OrderPending         OrderStatus = "pending"
	OrderFilled          OrderStatus = "filled"
	OrderPartiallyFilled OrderStatus = "partially_filled"
	OrderUnfilled        OrderStatus = "unfilled"
	OrderRejected        OrderStatus = "rejected"
	// OrderUnknown means the exchange may or may not have processed the order.
	OrderUnknown  OrderStatus = "unknown"
	OrderNotFound OrderStatus = "not_found"
	OrderDryRun   OrderStatus = "dry_run"
)

var ErrDuplicateOrder = errors.New("store: order with this client_order_id already recorded")

type Store struct {
	db *sql.DB
}

// Open creates or opens the database at path. Use ":memory:" for tests.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	// One connection serialises writes and keeps an in-memory database alive
	// for the lifetime of the Store.
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: apply schema: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate adds columns introduced after a database was first created.
func migrate(ctx context.Context, db *sql.DB) error {
	for _, c := range []struct{ table, column, definition string }{
		{"orders", "action", "TEXT NOT NULL DEFAULT 'buy'"},
		{"forecasts", "stage", "TEXT NOT NULL DEFAULT ''"},
	} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.column).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.ExecContext(ctx, `ALTER TABLE `+c.table+` ADD COLUMN `+c.column+` `+c.definition); err != nil {
				return err
			}
		}
	}
	return nil
}

// StageScreen marks a forecast made by the cheaper screening model to decide
// whether a market is worth a full forecast. Full forecasts have no stage.
const StageScreen = "screen"

func (s *Store) Close() error { return s.db.Close() }

type ForecastRecord struct {
	// Stage is empty for a full forecast or StageScreen.
	Stage          string
	Ticker         string
	EventTicker    string
	Model          string
	Probability    float64
	SettlementRisk string
	Confidence     string
	Reasoning      string
	// Error is set when the evaluation failed. Failures are cached too, so a
	// market the model cannot forecast is not retried on every poll.
	Error string
	// FeeRate is the taker fee rate in force for the market at evaluation.
	FeeRate float64
	// YesMid is the YES mid price at evaluation. It is never shown to the
	// model; it lets the bot detect that the market has since moved.
	YesMid       float64
	InputTokens  int64
	OutputTokens int64
	WebSearches  int64
	EvaluatedAt  time.Time
}

func (s *Store) SaveForecast(ctx context.Context, r ForecastRecord) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO forecasts (stage, ticker, event_ticker, model, probability, settlement_risk, confidence,
			reasoning, error, fee_rate, yes_mid, input_tokens, output_tokens, web_searches, evaluated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Stage, r.Ticker, r.EventTicker, r.Model, r.Probability, r.SettlementRisk, r.Confidence,
		r.Reasoning, r.Error, r.FeeRate, r.YesMid, r.InputTokens, r.OutputTokens, r.WebSearches, r.EvaluatedAt.Unix())
	if err != nil {
		return fmt.Errorf("store: save forecast: %w", err)
	}
	return nil
}

// LatestForecast returns the most recent full evaluation of ticker, if any.
func (s *Store) LatestForecast(ctx context.Context, ticker string) (ForecastRecord, bool, error) {
	return s.latest(ctx, ticker, "")
}

// LatestScreen returns the most recent screening forecast of ticker, if any.
func (s *Store) LatestScreen(ctx context.Context, ticker string) (ForecastRecord, bool, error) {
	return s.latest(ctx, ticker, StageScreen)
}

func (s *Store) latest(ctx context.Context, ticker, stage string) (ForecastRecord, bool, error) {
	var (
		r  ForecastRecord
		at int64
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT stage, ticker, event_ticker, model, probability, settlement_risk, confidence, reasoning, error,
			fee_rate, yes_mid, input_tokens, output_tokens, web_searches, evaluated_at
		FROM forecasts WHERE ticker = ? AND stage = ? ORDER BY evaluated_at DESC, id DESC LIMIT 1`, ticker, stage).
		Scan(&r.Stage, &r.Ticker, &r.EventTicker, &r.Model, &r.Probability, &r.SettlementRisk, &r.Confidence, &r.Reasoning,
			&r.Error, &r.FeeRate, &r.YesMid, &r.InputTokens, &r.OutputTokens, &r.WebSearches, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return ForecastRecord{}, false, nil
	}
	if err != nil {
		return ForecastRecord{}, false, fmt.Errorf("store: latest forecast: %w", err)
	}
	r.EvaluatedAt = time.Unix(at, 0).UTC()
	return r, true, nil
}

// CountModelCallsSince counts evaluations that reached the model, successful
// or not and screens included, since t. It backs the daily forecast budget.
func (s *Store) CountModelCallsSince(ctx context.Context, t time.Time) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM forecasts WHERE evaluated_at >= ? AND model != ''`, t.Unix()).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count forecasts: %w", err)
	}
	return n, nil
}

// Usage is what the model consumed across a set of forecasts.
type Usage struct {
	Model string
	// Stage separates a model's screening calls from its full forecasts,
	// which can be priced differently.
	Stage        string
	Calls        int
	InputTokens  int64
	OutputTokens int64
	WebSearches  int64
}

// UsageSince totals model usage per model from t onward.
func (s *Store) UsageSince(ctx context.Context, t time.Time) ([]Usage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT model, stage, COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(web_searches), 0)
		FROM forecasts WHERE evaluated_at >= ? AND model != '' GROUP BY model, stage ORDER BY model, stage`, t.Unix())
	if err != nil {
		return nil, fmt.Errorf("store: model usage: %w", err)
	}
	defer rows.Close()
	var out []Usage
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.Model, &u.Stage, &u.Calls, &u.InputTokens, &u.OutputTokens, &u.WebSearches); err != nil {
			return nil, fmt.Errorf("store: model usage: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

const (
	ActionBuy  = "buy"
	ActionSell = "sell"
)

type OrderRecord struct {
	ClientOrderID string
	OrderID       string
	Ticker        string
	EventTicker   string
	// Action is ActionBuy or ActionSell; empty is recorded as a buy.
	Action string
	Side   string
	// Price is the limit price per contract on Side, in dollars.
	Price     float64
	Contracts int64
	Filled    float64
	// CostUSD is what the filled contracts cost, or for a sell what they
	// fetched, excluding fees.
	CostUSD     float64
	FeeUSD      float64
	Status      OrderStatus
	DryRun      bool
	Probability float64
	NetEdge     float64
	Error       string
	ClosesAt    time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (s *Store) InsertOrder(ctx context.Context, r OrderRecord) error {
	if r.Action == "" {
		r.Action = ActionBuy
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO orders (client_order_id, order_id, ticker, event_ticker, action, side, price, contracts, filled,
			cost_usd, fee_usd, status, dry_run, probability, net_edge, error, closes_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (client_order_id) DO NOTHING`,
		r.ClientOrderID, r.OrderID, r.Ticker, r.EventTicker, r.Action, r.Side, r.Price, r.Contracts, r.Filled,
		r.CostUSD, r.FeeUSD, string(r.Status), r.DryRun, r.Probability, r.NetEdge, r.Error,
		r.ClosesAt.Unix(), r.CreatedAt.Unix(), r.CreatedAt.Unix())
	if err != nil {
		return fmt.Errorf("store: insert order: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDuplicateOrder
	}
	return nil
}

// OrderUpdate is the outcome of an order once the exchange has answered.
type OrderUpdate struct {
	ClientOrderID string
	OrderID       string
	Status        OrderStatus
	Filled        float64
	CostUSD       float64
	FeeUSD        float64
	Error         string
	At            time.Time
}

func (s *Store) UpdateOrder(ctx context.Context, u OrderUpdate) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE orders SET order_id = CASE WHEN ? != '' THEN ? ELSE order_id END,
			status = ?, filled = ?, cost_usd = ?, fee_usd = ?, error = ?, updated_at = ?
		WHERE client_order_id = ?`,
		u.OrderID, u.OrderID, string(u.Status), u.Filled, u.CostUSD, u.FeeUSD, u.Error, u.At.Unix(), u.ClientOrderID)
	if err != nil {
		return fmt.Errorf("store: update order: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: update order: no order with client_order_id %q", u.ClientOrderID)
	}
	return nil
}

const orderColumns = `client_order_id, order_id, ticker, event_ticker, action, side, price, contracts, filled, cost_usd,
	fee_usd, status, dry_run, probability, net_edge, error, closes_at, created_at, updated_at`

func (s *Store) queryOrders(ctx context.Context, where string, args ...any) ([]OrderRecord, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+orderColumns+" FROM orders WHERE "+where+" ORDER BY created_at", args...)
	if err != nil {
		return nil, fmt.Errorf("store: query orders: %w", err)
	}
	defer rows.Close()
	var out []OrderRecord
	for rows.Next() {
		var (
			r                        OrderRecord
			status                   string
			closes, created, updated int64
		)
		if err := rows.Scan(&r.ClientOrderID, &r.OrderID, &r.Ticker, &r.EventTicker, &r.Action, &r.Side, &r.Price, &r.Contracts,
			&r.Filled, &r.CostUSD, &r.FeeUSD, &status, &r.DryRun, &r.Probability, &r.NetEdge, &r.Error,
			&closes, &created, &updated); err != nil {
			return nil, fmt.Errorf("store: scan order: %w", err)
		}
		r.Status = OrderStatus(status)
		r.ClosesAt = time.Unix(closes, 0).UTC()
		r.CreatedAt = time.Unix(created, 0).UTC()
		r.UpdatedAt = time.Unix(updated, 0).UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// UnresolvedOrders returns live orders whose outcome was never confirmed.
func (s *Store) UnresolvedOrders(ctx context.Context) ([]OrderRecord, error) {
	return s.queryOrders(ctx, "dry_run = 0 AND status IN (?, ?)", string(OrderPending), string(OrderUnknown))
}

// LiveFills returns the live orders on a market that traded at least one
// contract. Together they give the position the bot itself built there.
func (s *Store) LiveFills(ctx context.Context, ticker string) ([]OrderRecord, error) {
	return s.queryOrders(ctx, "ticker = ? AND dry_run = 0 AND filled > 0", ticker)
}

// OrdersSince returns every order decision recorded since t in the given
// mode. The bot uses it to enforce the per-market cooldown.
func (s *Store) OrdersSince(ctx context.Context, t time.Time, dryRun bool) ([]OrderRecord, error) {
	return s.queryOrders(ctx, "created_at >= ? AND dry_run = ?", t.Unix(), dryRun)
}

// OpenPaperOrders returns dry-run orders on markets that have not closed yet.
// They stand in for positions when no real account is involved.
func (s *Store) OpenPaperOrders(ctx context.Context, now time.Time) ([]OrderRecord, error) {
	return s.queryOrders(ctx, "dry_run = 1 AND closes_at > ?", now.Unix())
}

const (
	ResultYes = "yes"
	ResultNo  = "no"
)

// Outcome is how a market the bot forecast or traded was resolved.
type Outcome struct {
	Ticker string
	// Result is ResultYes or ResultNo.
	Result     string
	Title      string
	Category   string
	SettledAt  time.Time
	RecordedAt time.Time
}

func (s *Store) SaveOutcome(ctx context.Context, o Outcome) error {
	var settled int64
	if !o.SettledAt.IsZero() {
		settled = o.SettledAt.Unix()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO outcomes (ticker, result, title, category, settled_at, recorded_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (ticker) DO UPDATE SET result = excluded.result, title = excluded.title,
			category = excluded.category, settled_at = excluded.settled_at, recorded_at = excluded.recorded_at`,
		o.Ticker, o.Result, o.Title, o.Category, settled, o.RecordedAt.Unix())
	if err != nil {
		return fmt.Errorf("store: save outcome: %w", err)
	}
	return nil
}

// UnresolvedMarket is a market with a usable forecast or an order but no
// recorded outcome.
type UnresolvedMarket struct {
	Ticker      string
	EventTicker string
}

func (s *Store) UnresolvedMarkets(ctx context.Context) ([]UnresolvedMarket, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT ticker, MAX(event_ticker) FROM (
			SELECT ticker, event_ticker FROM forecasts WHERE error = '' AND stage = ''
			UNION ALL
			SELECT ticker, event_ticker FROM orders
		)
		WHERE ticker NOT IN (SELECT ticker FROM outcomes)
		GROUP BY ticker ORDER BY ticker`)
	if err != nil {
		return nil, fmt.Errorf("store: unresolved markets: %w", err)
	}
	defer rows.Close()
	var out []UnresolvedMarket
	for rows.Next() {
		var m UnresolvedMarket
		if err := rows.Scan(&m.Ticker, &m.EventTicker); err != nil {
			return nil, fmt.Errorf("store: scan unresolved market: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ResolvedForecast is a successful forecast of a market whose outcome is
// known.
type ResolvedForecast struct {
	ForecastRecord
	Outcome Outcome
}

// ResolvedForecasts returns every successful forecast of a resolved market,
// oldest first.
func (s *Store) ResolvedForecasts(ctx context.Context) ([]ResolvedForecast, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT f.ticker, f.event_ticker, f.model, f.probability, f.settlement_risk, f.confidence, f.yes_mid,
			f.evaluated_at, o.result, o.title, o.category, o.settled_at
		FROM forecasts f JOIN outcomes o ON o.ticker = f.ticker
		WHERE f.error = '' AND f.stage = '' ORDER BY f.evaluated_at, f.id`)
	if err != nil {
		return nil, fmt.Errorf("store: resolved forecasts: %w", err)
	}
	defer rows.Close()
	var out []ResolvedForecast
	for rows.Next() {
		var (
			r           ResolvedForecast
			at, settled int64
		)
		if err := rows.Scan(&r.Ticker, &r.EventTicker, &r.Model, &r.Probability, &r.SettlementRisk, &r.Confidence,
			&r.YesMid, &at, &r.Outcome.Result, &r.Outcome.Title, &r.Outcome.Category, &settled); err != nil {
			return nil, fmt.Errorf("store: scan resolved forecast: %w", err)
		}
		r.EvaluatedAt = time.Unix(at, 0).UTC()
		r.Outcome.Ticker = r.Ticker
		if settled > 0 {
			r.Outcome.SettledAt = time.Unix(settled, 0).UTC()
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResolvedOrder is an order that traded on a market whose outcome is known.
type ResolvedOrder struct {
	OrderRecord
	Result string
}

// ResolvedOrders returns live and paper orders that traded at least one
// contract on a resolved market.
func (s *Store) ResolvedOrders(ctx context.Context) ([]ResolvedOrder, error) {
	orders, err := s.queryOrders(ctx, "filled > 0 AND ticker IN (SELECT ticker FROM outcomes)")
	if err != nil {
		return nil, err
	}
	results := make(map[string]string)
	rows, err := s.db.QueryContext(ctx, `SELECT ticker, result FROM outcomes`)
	if err != nil {
		return nil, fmt.Errorf("store: outcomes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ticker, result string
		if err := rows.Scan(&ticker, &result); err != nil {
			return nil, fmt.Errorf("store: scan outcome: %w", err)
		}
		results[ticker] = result
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ResolvedOrder, len(orders))
	for i, o := range orders {
		out[i] = ResolvedOrder{OrderRecord: o, Result: results[o.Ticker]}
	}
	return out, nil
}

// Totals counts what the store holds, resolved or not.
type Totals struct {
	Forecasts       int
	ForecastMarkets int
	FirstForecast   time.Time
	LastForecast    time.Time
}

func (s *Store) Totals(ctx context.Context) (Totals, error) {
	var t Totals
	var first, last sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT ticker), MIN(evaluated_at), MAX(evaluated_at) FROM forecasts WHERE error = '' AND stage = ''`).
		Scan(&t.Forecasts, &t.ForecastMarkets, &first, &last)
	if err != nil {
		return t, fmt.Errorf("store: totals: %w", err)
	}
	if first.Valid {
		t.FirstForecast, t.LastForecast = time.Unix(first.Int64, 0).UTC(), time.Unix(last.Int64, 0).UTC()
	}
	return t, nil
}

// DayEquity is the account equity baseline for one UTC day.
type DayEquity struct {
	Day        string
	StartCents int64
	LastCents  int64
	HaltedAt   time.Time
}

// LossCents is the drawdown from the day's first observation; negative when
// the account is up.
func (d DayEquity) LossCents() int64 { return d.StartCents - d.LastCents }

func (d DayEquity) Halted() bool { return !d.HaltedAt.IsZero() }

// ObserveEquity records the latest equity for day, establishing the day's
// starting equity on the first call.
func (s *Store) ObserveEquity(ctx context.Context, day string, equityCents int64) (DayEquity, error) {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO daily_equity (day, start_cents, last_cents) VALUES (?, ?, ?)
		ON CONFLICT (day) DO UPDATE SET last_cents = excluded.last_cents`, day, equityCents, equityCents)
	if err != nil {
		return DayEquity{}, fmt.Errorf("store: observe equity: %w", err)
	}
	d := DayEquity{Day: day}
	var halted int64
	err = s.db.QueryRowContext(ctx,
		`SELECT start_cents, last_cents, halted_at FROM daily_equity WHERE day = ?`, day).
		Scan(&d.StartCents, &d.LastCents, &halted)
	if err != nil {
		return DayEquity{}, fmt.Errorf("store: read equity: %w", err)
	}
	if halted != 0 {
		d.HaltedAt = time.Unix(halted, 0).UTC()
	}
	return d, nil
}

// HaltDay latches the circuit breaker for day. It stays tripped even if
// equity later recovers.
func (s *Store) HaltDay(ctx context.Context, day string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE daily_equity SET halted_at = ? WHERE day = ? AND halted_at = 0`, at.Unix(), day)
	if err != nil {
		return fmt.Errorf("store: halt day: %w", err)
	}
	return nil
}
