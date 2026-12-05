# kalshi-claude-bot

An automated trading bot for [Kalshi](https://kalshi.com) event contracts. It asks a language model
(Claude by default) for an independent probability on each market, compares that with the live price, and buys when the gap
is larger than fees plus a configurable margin. Positions are sized with fractional Kelly and held
to settlement.

> **This software places real orders with real money when `DRY_RUN=false` on the production URL.**
> It is not financial advice and comes with no warranty. A language model's forecasts can be
> confidently wrong, and a well-calibrated forecast can still lose. Start in dry-run, then the
> demo exchange, and only risk money you can afford to lose.

## How it works

Every `POLL_INTERVAL_SECONDS` the bot runs one cycle:

1. **Account** (live only). Read balance and positions. If equity has dropped
   `MAX_DAILY_LOSS_USD` from the day's first reading, stop here until the next UTC day.
2. **Scan**. List open markets (`GET /markets`, paginated, multivariate combos excluded).
3. **Pre-filter**, with no model calls: binary and active, two-sided quote, spread at most
   `MAX_SPREAD_CENTS`, at least `MIN_HOURS_TO_EXPIRY` left, enough 24h volume, not already held,
   not in an event already held, not on order cooldown. Survivors are ranked by 24h volume.
   `MIN_HOURS_TO_EXPIRY` defaults to 24, which keeps the bot out of same-day markets: by then
   the price reflects readings from the day itself (rainfall so far, the morning's gas price, the
   current bitcoin price) that a web search lags. Daily markets that open less than 24 hours
   before they close are never traded at that setting.
4. **Forecast**. Reuse the cached forecast if it is still fresh; otherwise ask the model (a
   cheaper screening model first, if one is set), within the per-cycle, per-event and per-day
   budgets. The model never sees the price.
5. **Decide**. Blend the forecast with the market's mid price, by a weight fitted from how the
   bot's past forecasts scored against prices. Compute the fee-adjusted edge of that blend on YES
   and on NO, take the better side, and size it. This runs first against the listing quote, then
   again against a fresh orderbook.
6. **Execute**. Record the decision in SQLite, then either log it (`DRY_RUN=true`) or submit an
   immediate-or-cancel limit order at the top-of-book price.

```
cmd/bot              entrypoint, flags, signal handling
internal/config      environment and .env loading, validation
internal/kalshi      REST client: signing, retries, markets, orderbook, portfolio, V2 orders
internal/forecaster  Claude and OpenAI-compatible clients, prompt, forecast validation
internal/strategy    fees, Kelly sizing, filters, decision engine (pure functions)
internal/store       SQLite: forecast history, orders, daily equity baseline
internal/logging     logger setup and the console log format
internal/bot         the cycle that ties the above together
```

## Quick start (dry run)

Requires Go 1.26 or newer. No Kalshi account is needed for a dry run: market data is public.

```bash
cp .env.example .env
```

Set `AI_API_KEY` in `.env` (see below), then run a single cycle:

```bash
go run ./cmd/bot -once
```

Or leave it polling until you press Ctrl-C:

```bash
go run ./cmd/bot
```

In dry-run the bot logs each intended order as `DRY RUN: would place order` and records it as a
paper trade, so sizing, exposure limits and cooldowns behave as they would live. Nothing is sent to
`POST /portfolio/events/orders`.

The default `KALSHI_BASE_URL` is the demo exchange, whose prices are not realistic. For a
meaningful dry run, point it at production market data, still with `DRY_RUN=true`:

```
KALSHI_BASE_URL=https://external-api.kalshi.com/trade-api/v2
```

Every forecast is a paid model API call. The defaults allow up to 10 per cycle and 200 per day;
lower `MAX_FORECASTS_PER_CYCLE` and `MAX_FORECASTS_PER_DAY` while you are experimenting.

## Model API key

If no model API is configured when the bot starts in a terminal, it asks which provider to use,
the model, and the API key (typed without echo), and appends the answers to `.env`. You can also
set them yourself.

### Anthropic (default)

Create a key in the Claude Console at <https://platform.claude.com/settings/keys> and put it in `.env`:

```
AI_PROVIDER=anthropic
AI_API_KEY=sk-ant-...
```

The default model is `claude-sonnet-4-6`. Any model with adaptive thinking works, so
`AI_MODEL=claude-sonnet-5-5` (newer and cheaper per token) or `claude-opus-5-5` are drop-in
changes. With `AI_WEB_SEARCH=true` the model can look up current facts before answering; web
search is billed per search on top of tokens.

`ANTHROPIC_API_KEY` and the `CLAUDE_*` names these settings had before are still read; an `AI_*`
setting wins when both are present.

### OpenAI-compatible APIs

`AI_PROVIDER=openai` talks to any service that implements OpenAI's chat completions API: OpenAI,
OpenRouter, Groq, Mistral, xAI, a local Ollama server, and others.

```
AI_PROVIDER=openai
AI_BASE_URL=https://openrouter.ai/api/v1
AI_MODEL=<model ID as the service names it>
AI_API_KEY=...
```

`AI_BASE_URL` defaults to `https://api.openai.com/v1`. `AI_MODEL` has no default, and the model
must support tool calling. A local server that needs no key can leave `AI_API_KEY` empty.

Differences from the Anthropic provider:

- **No web search.** The chat completions API has no search tool that works across services, so
  the model forecasts from what it already knows and is told to stay near base rates and report
  low confidence. Expect more low-confidence forecasts and less use on markets that turn on recent
  events.
- **No built-in prices.** Set `AI_INPUT_USD_PER_MTOK` and `AI_OUTPUT_USD_PER_MTOK` to have costs
  reported; `MONTHLY_BUDGET_USD` requires them.
- **Effort.** `AI_EFFORT` is sent as `reasoning_effort`; leave it empty for models that do not
  accept one.

Forecast quality depends on the model. The report (`-report`) scores all forecasts together, so
start a new `DB_PATH` when you switch models if you want to judge one on its own.

## Kalshi demo API keys

Demo and production are separate environments with separate accounts and keys.

1. Create a demo account at <https://demo.kalshi.co>.
2. Open **Account & security → API Keys** and click **Create Key**.
3. Choose **RSA** (Ed25519 is selected by default; this bot supports both).
4. Save the private key file that downloads. It cannot be shown again. Copy the **Key ID**.

```bash
mkdir -p ~/.kalshi && mv ~/Downloads/<downloaded-key-file> ~/.kalshi/demo.key && chmod 600 ~/.kalshi/demo.key
```

Alternatively, generate the key pair yourself so the private key never leaves your machine, and
paste the public key into the same API Keys page:

```bash
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out ~/.kalshi/demo.key
```

```bash
openssl rsa -in ~/.kalshi/demo.key -pubout -out ~/.kalshi/demo.pub
```

Then in `.env`:

```
KALSHI_BASE_URL=https://external-api.demo.kalshi.co/trade-api/v2
KALSHI_KEY_ID=<the Key ID>
KALSHI_PRIVATE_KEY_PATH=/Users/you/.kalshi/demo.key
```

The key needs the `read` and `write::trade` scopes, which a key created in the UI has by default.
PKCS#1 (`BEGIN RSA PRIVATE KEY`) and PKCS#8 (`BEGIN PRIVATE KEY`) PEM files are both accepted;
password-protected keys are not. On startup the bot calls `GET /portfolio/balance` to verify the
credentials and logs the balance.

## Tests

```bash
go test ./...
```

The suite needs no network access or credentials. It covers RSA-PSS and Ed25519 signing (verified
against the public key), PEM parsing, retry behaviour, the V2 order body, fee and Kelly math, every
filter, forecast validation, the Claude request shape (against a local fake API), the SQLite store,
and full bot cycles against a fake exchange: dry-run, live placement, the circuit breaker, forecast
caching and budgets, and reconciliation of orders with an unknown outcome.

## Going live

1. Run in dry-run against production data for a while and read the `forecast` and
   `DRY RUN: would place order` log lines. Check whether you would have taken those trades.
2. Trade the demo exchange: demo keys, demo URL, `DRY_RUN=false`.
3. Only then switch to production keys and the production URL, with a small `BANKROLL_USD` and
   `MAX_DAILY_LOSS_USD`.

`DRY_RUN` defaults to `true`, and the bot refuses to start live without Kalshi credentials. Use a
separate `DB_PATH` per environment so demo history does not mix with production.

Kalshi splits trading across exchange shards, and an API order can only spend cash held on its
market's shard (the website moves cash for you; the API does not). The startup log shows
`balance_by_shard_usd` when the account has more than one shard. By default the bot skips markets
on a shard with no cash and sizes each order from its own shard's cash; move cash yourself at
<https://kalshi.com/account/exchange-indexes> (most non-sports markets are on shard 0).

With `AUTO_TRANSFER=true` the bot treats the account's cash as one pool. Before a live order it
moves the shortfall, to the cent, from the shards holding the most cash, waits for it to arrive,
and only then sends the order. This needs an API key with the Transfers scope, which is a wider
grant than trading alone. Transfers stay inside your Kalshi account.

## Exits

By default the bot only buys, and every position is held until its market settles.

With `SELL_ABOVE_FORECAST=true`, each live cycle starts by checking the positions the bot opened.
For each one it reads the best bid on the side held and the latest stored forecast for that
market. If the bid, less the taker fee, is above what the position is judged to be worth, the
position is worth more sold than held, and the bot sells into that bid with an
immediate-or-cancel, reduce-only order. A position larger than the bid is sold over several cycles.

- "Worth" is the forecast probability of that side winning, blended with the side's mid price by
  the same weight as for buying (see [Weighing the forecast against the price](#weighing-the-forecast-against-the-price)).
  The less the forecast is trusted, the closer that is to the mid, which is always above what a
  sale nets, so a position is sold less readily. At a weight of 0 nothing is sold or reviewed.
- Only contracts the bot bought are sold. A position opened by hand is left alone.
- Without `REVIEW_POSITIONS`, the forecast is the one that justified the buy, so the exit does
  not react to news the model has not seen.
- There is no price-based stop-loss: a position whose price falls is held unless a review lowers
  the forecast below the bid.
- Dry runs do not simulate exits.

### Reviewing held positions

With `REVIEW_POSITIONS=true` the bot forecasts a held market again, with fresh web searches, and
the sell rule then compares the bid with the new probability. That covers both directions: a price
that has run past the estimate is sold for a profit, and an estimate that news has cut below the
bid is sold to limit the loss. As with every forecast, the model is not shown the market price.

A position is reviewed when either of these is true:

- **Scheduled:** the forecast's age has reached `REVIEW_INTERVAL_SHARE` of the time left to
  settlement, capped at `REVIEW_MAX_INTERVAL_DAYS`. With the defaults, a market six hours out is
  reviewed about every three hours, one two days out daily, and anything more than two weeks out
  weekly.
- **Price move:** the YES mid has moved more than `STALE_PRICE_MOVE_CENTS` since the forecast.

Reviews are at least an hour apart, stop inside `MIN_HOURS_TO_EXPIRY` of settlement, and are
retried after an hour if the forecast failed. A review is skipped, whatever prompted it, when the
position is worth less at the bid than `REVIEW_MIN_VALUE_MULTIPLE` times the cost of a forecast: a
review can only lead to a sale, and a sale recovers at most that value. Reviews run before new markets are forecast, draw on the same daily limit and monthly budget,
and take at most half of `MAX_FORECASTS_PER_CYCLE`.

## Scoring the forecasts

```sh
go run ./cmd/bot -report > report.md
```

This places no orders and calls no model. It asks Kalshi how every market the bot has forecast or
traded resolved, stores the results, and prints a Markdown report:

- **Model against the market.** Brier score and log loss of the model's probability and of the YES
  mid price at the moment of the forecast, with a 95% interval on the difference. This is the
  number that says whether the forecasts carry any edge: the bot only makes money if the model is
  better than the price it trades against.
- **Calibration.** How often markets given, say, 20 to 40% resolved YES.
- **By category.**
- **Weight given to the forecast.** The weight each category's orders are sized on, and the weight
  that would have scored best.
- **Trading.** Profit on resolved markets, live and paper separately, after fees, and the same
  figure less everything spent on the model so far.

Each market counts once, on its first forecast. A running bot also records outcomes hourly, so
results are kept even after Kalshi archives a market. With fewer than 100 resolved markets the
report says so, and its figures should not be read as evidence either way.

## Weighing the forecast against the price

A forecast that differs from the price is not an edge unless the forecast is the better of the
two, and a liquid market's price is hard to beat. So orders are not sized on the model's
probability directly but on a blend:

```
p = w × forecast + (1 - w) × YES mid price
```

`w` is the weight on the forecast. At 1 the bot trades on the forecast alone; at 0 it agrees with
the price and never trades. The model is still never shown the price: the blend happens after the
forecast is made.

With `FORECAST_WEIGHT=auto` (the default) the weight comes from the bot's own record. On the
markets that have resolved, each counted once on its first forecast, it finds the weight that
would have given the blend the lowest squared error against the outcomes, limited to 0 to 1. That
"best fit" is then pulled toward a starting value so that a handful of markets cannot swing it:

```
overall weight  = (n × best fit + k × FORECAST_WEIGHT_PRIOR) / (n + k)
category weight = (n_c × category best fit + k × overall weight) / (n_c + k)
```

`n` is the number of resolved markets, and `k` is `FORECAST_WEIGHT_PRIOR_MARKETS` (20). A category
with no resolved markets uses the overall weight, and a new database starts at
`FORECAST_WEIGHT_PRIOR` (0.5). The fit is redone every cycle as outcomes come in, and `-report`
prints the current weights.

At a low weight the bot trades rarely, and only when the forecast is far from the price: at a
weight of 0.2 and a price of 50¢, the forecast has to be above roughly 90% or below 10% to leave a
5¢ edge after the fee. The weight rises only if forecasts start beating prices on new markets.

`FORECAST_WEIGHT` also takes a fixed number from 0 to 1. `FORECAST_WEIGHT=1` restores trading on
the forecast alone.

**The two limits together.** Blending shrinks every gap, so at a low weight only a forecast far
from the price clears `MIN_EDGE`. `MAX_EDGE` is measured on the forecast itself, because those are
the forecasts most likely to be missing something the market knows. Before fees and the spread,
an order needs the forecast to be between `MIN_EDGE / weight` and `MAX_EDGE` from the price: with
the defaults, 10 to 30 points at a weight of 0.5, and nothing at all below a weight of about 0.2.
When that window is empty the bot says so in the log, keeps forecasting and scoring, and starts
ordering again if the weight rises.

**Closing a category.** The pull toward the overall weight is slow to give up on a category the
model is bad at. So once a category has `CLOSE_CATEGORY_MIN_MARKETS` (5) resolved markets and the
95% interval on its Brier score against the market's lies wholly on the market's side, it is
closed: nothing in it is forecast or bought. The bot logs a warning when that happens and
`-report` marks the category `closed`. Three things to know:

- A closed category collects no new forecasts, so its record cannot improve and it stays closed
  until `CLOSE_CATEGORY_MIN_MARKETS` is raised, or set to `0` to turn closing off.
- `NEVER_CLOSE_CATEGORIES` lists categories to keep trading whatever their record, for example
  when the record comes from a kind of market the bot no longer enters. They keep their fitted
  weight, and `-report` marks them `kept open`.
- Markets in one category often move together (seven bitcoin thresholds are close to one bet), so
  five markets is less evidence than it sounds. The rule leans toward closing early because
  staying out costs nothing but a missed chance.
- Positions already held there are kept to settlement: at a weight of zero the price is taken as
  fair, so selling at the bid is never worth the fee.

Stated confidence is not used to pick trades beyond skipping `low`. It is recorded with every
forecast, so whether `high` forecasts score better than the rest can be checked in the database
before relying on it.

## The decision in detail

For a probability `p` of YES (the blend above), a YES ask `a_yes` and a NO ask `a_no` (the NO ask is one
minus the best YES bid):

| | YES | NO |
| - | - | - |
| Win probability `q` | `p` | `1 - p` |
| Price `c` | `a_yes` | `a_no` |
| Fee per contract `f` | `rate × c × (1 - c)` | `rate × c × (1 - c)` |
| Net edge | `q - c - f` | `q - c - f` |

`rate` is `TAKER_FEE_RATE` (0.07) times the series' `fee_multiplier` from the API, with any
event-level override applied. Series on the flat fee schedule are skipped.

The side with the larger net edge is taken if that edge is at least `MIN_EDGE`. Size is then:

```
all-in cost   = c + f
full Kelly    = (q - all-in cost) / (1 - all-in cost)
stake share   = min(full Kelly × KELLY_FRACTION, MAX_BET_PCT)     (halved for medium settlement risk)
budget        = min(bankroll × stake share, available cash, remaining exposure budget)
contracts     = min(floor(budget / all-in cost), contracts available at the ask)
```

Kalshi rounds the fee up to the next cent on the whole order, which matters for small orders (one
contract at 50¢ pays 2¢, not 1.75¢). After sizing, the bot recomputes the net edge with the actual
rounded fee and drops the trade if it no longer clears `MIN_EDGE`.

Example: `p = 0.65`, YES ask 50¢, bankroll $1,000, quarter Kelly, 5% cap. Fee is 1.75¢, so the net
edge is 13.25¢. Full Kelly is `0.1325 / 0.4825 = 27.5%`; a quarter of that is 6.9%, capped at 5% =
$50, which buys 96 contracts for $48.00 plus $1.68 in fees.

A trade is skipped when:

- settlement risk is `high`, or the model reports `low` confidence in its own information;
- the forecast itself, before blending, is more than `MAX_EDGE` above the price of the side it
  favours (a 30-point disagreement with a liquid market usually means the model is missing news,
  not that it found free money);
- the market's category has been closed on its record (see "Weighing the forecast against the
  price");
- the spread, time to expiry, or volume limits fail;
- there is no size at the ask, no cash, or no room under `MAX_TOTAL_EXPOSURE_PCT` or
  `MAX_RELATED_EXPOSURE_PCT`;
- the bot already holds the market, or any market in the same event.

## Forecasting

Each request gives the model the current UTC time, the series, event and market titles, the YES
outcome label, both rules texts, the close and expiration times, any early-close condition, and
the settlement sources. It returns, through a `submit_forecast` tool call:

| Field | Meaning |
| - | - |
| `estimated_probability` | Probability of YES, clamped to 0.01–0.99 |
| `settlement_risk` | `low` / `medium` / `high`: chance the market settles against a plain reading of the question |
| `confidence` | `low` / `medium` / `high`: how well-informed the estimate is |
| `reasoning` | Two or three sentences tied to the resolution rules |

**Keeping prices away from the model.** The prompt is built from a `MarketContext` struct that has
no price, size or volume fields, so there is nothing to leak; a test fails if such a field is ever
added. Web search results exclude Kalshi, Polymarket, PredictIt, Metaculus, Manifold and several
odds sites, and the prompt tells the model to disregard any odds it does come across. The search
block list is best-effort: it cannot guarantee the model never reads a number that tracks the
market.

**Caching.** Every evaluation is stored. A forecast of a market the bot does not hold is reused
until the first of:

- its lifetime has passed. That is `REEVAL_INTERVAL_HOURS`, or `REEVAL_INTERVAL_SHARE` (a quarter)
  of the time that remained until expiry when it was made if that is longer, up to
  `REVIEW_MAX_INTERVAL_DAYS`. A market three weeks from settling is re-forecast about every five
  days, not four times a day; one two days out, every twelve hours. `REEVAL_INTERVAL_SHARE=0`
  uses `REEVAL_INTERVAL_HOURS` for every market;
- a quarter of the time that remained until expiry has passed (minimum 15 minutes), so forecasts
  refresh faster as a market approaches resolution;
- the YES mid has moved more than `STALE_PRICE_MOVE_CENTS` since it was made, which suggests the
  market has learned something the forecast has not;
- it is older than `REEVAL_INTERVAL_HOURS` and the price has drifted to where it would now produce
  an order. The bot does not trade on a forecast older than that; it gets a fresh one first.

Failures specific to a market (a refusal, invalid output) are cached for an hour. API outages and
bad credentials are not held against the market: an outage stops forecasting for the rest of the
cycle, and a rejected key or model fails the cycle with a clear error.

## Model spend and budget

Forecasts are the only thing that costs money to run; scanning Kalshi is free. Each forecast is
priced from the token and search counts the API reports, at the list price for a Claude `AI_MODEL`
(override with `AI_INPUT_USD_PER_MTOK` and `AI_OUTPUT_USD_PER_MTOK`, which other providers require), and logged as
`cost_usd`. With web search on, a forecast on Claude Sonnet 5.5 costs roughly $0.10 to $0.15,
almost all of it input tokens from search results.

### Spending less per trade

Most forecasts end in no trade, because most forecasts land near the price. Three things keep
that from being paid for at full price:

- **No forecast where none could trade.** With a low `FORECAST_WEIGHT`, a market can be priced so
  that not even a 1% or 99% forecast would leave `MIN_EDGE` after blending, even before fees.
  Those are skipped before any model call and counted as `no_edge_possible` in the cycle log.
  This only bites at weights below roughly 0.15.
- **Far-off markets are re-forecast less often**, as described under "Caching".
- **A cheaper model can screen first.** Set `SCREEN_MODEL` (for example `claude-haiku-5-5` beside
  a Sonnet `AI_MODEL`) and each new market is forecast by that model first, with
  `SCREEN_MAX_SEARCHES` searches (1). The main model is asked only when the screen's forecast,
  blended with the price in the usual way, leaves at least `SCREEN_EDGE_SHARE` (half) of
  `MIN_EDGE`. Orders are sized on the main model's forecast only, and reviews of held positions
  always use the main model.

Screening is off by default. It uses the same provider and key as the main model. A screen is
stored and cached like a forecast, counts as one call against `MAX_FORECASTS_PER_CYCLE`,
`MAX_FORECASTS_PER_EVENT` and `MAX_FORECASTS_PER_DAY`, and is priced at the screening model's
list price (`SCREEN_INPUT_USD_PER_MTOK` and `SCREEN_OUTPUT_USD_PER_MTOK` override it). It does
not enter the forecast scores or the fitted weight. The cost of screening is the trades it
prevents: a market the cheaper model wrongly puts near the price is never shown to the main
model. The cycle log reports `screens` and `screened_out`.

### Monthly budget

Set `MONTHLY_BUDGET_USD` to pace that spend across the UTC calendar month:

- The budget accrues linearly. A forecast is made only when the amount accrued so far covers what
  has been spent this month plus the estimated cost of the next forecast, so the budget lasts
  exactly as long as the month does.
- Allowance left unspent, for example while the bot was off, is carried forward and used at no
  more than twice the even daily rate in any 24 hours, instead of in one burst.
- The estimate is the average cost of the last seven days' forecasts.

Every cycle logs a `model budget` line with the month's spend, the allowance accrued to date and
whether the bot is on pace or waiting. The count caps (`MAX_FORECASTS_PER_CYCLE`,
`MAX_FORECASTS_PER_DAY`) still apply on top.

The bot only sees its own spend, taken from its database. Other use of the same API key is not
counted, and neither is a call that fails before the API reports usage. Treat the Anthropic
Console as the source of truth and keep a spend limit there as the backstop.

```bash
sqlite3 kalshi-bot.db "select date(evaluated_at,'unixepoch') day, model, stage, count(*) calls, sum(input_tokens) input, sum(output_tokens) output, sum(web_searches) searches from forecasts where model != '' group by day, model, stage order by day desc limit 28"
```

## Safety controls

- **Dry run** by default. Paper orders go to the same store as live ones, flagged `dry_run`.
- **Daily loss circuit breaker.** In live mode the first equity reading of each UTC day (cash plus
  position value, from `GET /portfolio/balance`) is the baseline. Once equity is
  `MAX_DAILY_LOSS_USD` below it, new orders stop until the next UTC day, even if equity recovers.
  This counts unrealised losses and fees, not only settled ones. Deposits applied and withdrawals
  requested during the day are taken out of the comparison, so moving money does not look like
  profit or loss. If that history cannot be read, the bot warns and compares raw equity.
- **Requests are paced** to stay inside the rate limits of Kalshi's Basic tier: about 16 reads and
  8 order writes a second, and one balance read and one transfer a second. When a response's
  `X-RateLimit-*` headers show a bucket too empty for another request, the next one waits for the
  refill those headers imply. A `429` is still retried with backoff, and logged at debug level with
  the bucket's figures.
- **Limit orders only**, immediate-or-cancel at the price read from the book. Nothing rests, so
  there are no stale orders to manage, and the fill can never be worse than the limit.
- **Orders are never blindly retried.** A `429` is retried because the exchange did not process it.
  A `5xx`, timeout or dropped connection is recorded as `unknown`; the market stays blocked and the
  next cycle reads the order back from `GET /portfolio/orders` by its `client_order_id`.
- **Deterministic `client_order_id`**, a hash of ticker, side and the forecast's timestamp. One
  forecast can produce at most one order per side. The ID is written to SQLite before the request
  is sent, so a crash mid-request leaves a record to reconcile.
- **Exposure caps** per position (`MAX_BET_PCT`), across the portfolio (`MAX_TOTAL_EXPOSURE_PCT`),
  across related markets (`MAX_RELATED_EXPOSURE_PCT`), and one position per event.
- **Related markets** are those in the same series or in series sharing one of Kalshi's tags.
  The daily, yearly and barrier bitcoin markets are separate events, but all carry the `BTC` tag,
  so one price move hits them together. Tags are Kalshi's and some are broad (`Crypto`, `Trump`,
  `Hourly`), so the cap sometimes groups markets that are only loosely linked. A market whose
  group is full is skipped before it is forecast.
- **Graceful shutdown.** SIGINT or SIGTERM stops the loop; an order already in flight is allowed to
  finish so its outcome is recorded.

## Configuration

All settings are environment variables; `.env` is loaded if present (`-env <path>` to use another
file). [.env.example](.env.example) documents every one, and a test fails if it stops matching what
the bot reads. At startup the bot warns when the settings file lacks a setting that `.env.example`
has, uses a name that has since changed, or holds a name that is not a setting. The main ones:

| Variable | Default | Purpose |
| - | - | - |
| `KALSHI_BASE_URL` | demo | API root including `/trade-api/v2` |
| `KALSHI_KEY_ID`, `KALSHI_PRIVATE_KEY_PATH` | empty | Required for live trading |
| `AI_PROVIDER` | `anthropic` | `anthropic`, or `openai` for any OpenAI-compatible API |
| `AI_API_KEY` | none | Required, except for a local server that needs none |
| `AI_MODEL` | `claude-sonnet-4-6` | Forecasting model; required with `AI_PROVIDER=openai` |
| `AI_BASE_URL` | provider's own | API root for `AI_PROVIDER=openai` |
| `DRY_RUN` | `true` | Log orders instead of sending them |
| `BANKROLL_USD` | `100` | Capital to size against |
| `MIN_EDGE` | `0.05` | Minimum net edge per contract, in dollars |
| `FORECAST_WEIGHT` | `auto` | Weight on the forecast against the price: fitted from resolved markets, or a fixed 0 to 1 |
| `MAX_EDGE` | `0.30` | Skip an order when the forecast itself is further than this from the price. `0` disables |
| `CLOSE_CATEGORY_MIN_MARKETS` | `5` | Resolved markets a category needs before it can be closed for scoring clearly worse than the price. `0` never closes one |
| `NEVER_CLOSE_CATEGORIES` | empty | Categories exempt from that rule |
| `KELLY_FRACTION` | `0.25` | Share of full Kelly |
| `MAX_BET_PCT` | `0.02` | Per-position cap, share of bankroll |
| `MAX_DAILY_LOSS_USD` | `10` | Circuit breaker threshold |
| `POLL_INTERVAL_SECONDS` | `300` | Time between cycles |
| `REEVAL_INTERVAL_HOURS` | `6` | Shortest forecast cache lifetime, and the oldest forecast an order may be placed on |
| `REEVAL_INTERVAL_SHARE` | `0.25` | A forecast of an unheld market also stands for this share of the time left to expiry. `0` disables |
| `SCREEN_MODEL` | empty | Cheaper model that forecasts each new market first; the main model runs only where it shows an edge. See "Model spend and budget" |
| `SCREEN_EDGE_SHARE` | `0.5` | Share of `MIN_EDGE` a screen must show for the main model to be asked |
| `SERIES_TICKERS` | empty | Restrict the scan to these series |
| `EXCLUDE_CATEGORIES` | empty | Kalshi categories never forecast or traded, e.g. `Sports`. The newest markets are almost all sports, so raise `MAX_MARKETS_PER_SCAN` (e.g. `200000`) when excluding them |
| `AUTO_TRANSFER` | `false` | Move cash between Kalshi exchange shards to fund an order. Needs the Transfers scope on the API key; see "Going live" |
| `SELL_ABOVE_FORECAST` | `false` | Sell a position once the bid, after the fee, is above the forecast probability of it winning. See "Exits" |
| `REVIEW_POSITIONS` | `false` | Re-forecast held positions so the sell rule uses a current estimate. Needs `SELL_ABOVE_FORECAST=true`. See "Exits" |
| `REVIEW_INTERVAL_SHARE` | `0.5` | A review is due when the forecast's age reaches this share of the time left to settlement |
| `REVIEW_MAX_INTERVAL_DAYS` | `7` | Longest gap between scheduled reviews |
| `REVIEW_MIN_VALUE_MULTIPLE` | `10` | Skip a review of a position worth less than this many forecasts' cost. `0` disables |
| `MONTHLY_BUDGET_USD` | `0` | Model spend to pace evenly over the calendar month; `0` turns pacing off |
| `LOG_FORMAT` | `auto` | `pretty`, `text` (logfmt) or `json`. `auto` is `pretty` on a terminal and `text` when output is redirected |

## Inspecting state

The database is plain SQLite:

```bash
sqlite3 kalshi-bot.db "select datetime(evaluated_at,'unixepoch'), ticker, probability, settlement_risk, confidence, reasoning from forecasts order by id desc limit 10"
```

```bash
sqlite3 kalshi-bot.db "select datetime(created_at,'unixepoch'), ticker, side, contracts, price, status, round(net_edge,4), dry_run from orders order by created_at desc limit 20"
```

The `forecasts` table keeps every evaluation, not just the latest, so you can score the model's
calibration against how markets actually resolved before trusting it with money.

## Notes on the Kalshi API

A few things differ from older descriptions of the API, and the client follows the current docs:

- **Orders use V2.** `POST /portfolio/orders` now returns `410 Gone`. Orders go to
  `POST /portfolio/events/orders`, which quotes everything from the YES side: buying YES is a
  `bid`, and buying NO at price `c` is an `ask` at `1 - c`.
- **Prices and sizes are fixed-point strings** (`"0.5600"`, `"10.00"`). The client keeps prices as
  integers in units of $0.0001 so an order is sent at exactly the level read from the book. The bot
  trades whole contracts only.
- **The orderbook holds bids only**, sorted ascending. The YES ask is one minus the best NO bid.
- **Markets have no single expiration time.** The bot uses the earlier of `close_time` and
  `expected_expiration_time`; for markets that can close early, `close_time` is often days after
  the event actually resolves.
- **Signing** covers `timestamp_ms + METHOD + path`, where the path includes `/trade-api/v2` and
  excludes the query string. Each retry is re-signed, because Kalshi rejects timestamps more than
  30 seconds old.

## Limitations

- The bot only opens positions. It does not exit early, hedge, or rebalance; capital is tied up
  until settlement.
- It takes liquidity at the ask and only the top level of the book, so it pays the spread and the
  taker fee on every trade.
- `MAX_MARKETS_PER_SCAN` caps the scan at the newest markets. Kalshi lists many thousands, so
  set `SERIES_TICKERS` to focus on the areas you want.
- Fee waivers and maker rebates are ignored, which overstates costs slightly.
- The circuit breaker is per UTC day and resets at midnight UTC.
- The live order path is covered by tests against a fake exchange built from Kalshi's published
  schema. Exercise it on the demo exchange before production.

## License

Copyright (C) 2026 0xMillz

This program is free software: you can redistribute it and/or modify it under the terms of the
GNU Affero General Public License, version 3, as published by the Free Software Foundation. It is
distributed without any warranty. See [LICENSE](LICENSE) for the full text.
