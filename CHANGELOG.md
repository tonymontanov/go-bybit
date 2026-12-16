# Changelog

All notable changes to `github.com/tonymontanov/go-bybit` will be
documented in this file. The project follows [Semantic Versioning].

> **Module path note (v2.0.0+):** Per Go's
> [SIV rule](https://go.dev/ref/mod#major-version-suffixes), majors ≥ 2
> live under a `/v2` import path:
> `github.com/tonymontanov/go-bybit/v2`. v1.x stays importable at the
> unsuffixed path. The two majors can coexist in a single binary.

## [Unreleased]

## [v2.9.1] — 2026-12-11

- Closing a spot or linears stream prevents later subscriptions on both sockets, including when a first watch starts concurrently.

## [v2.9.0] — 2026-12-11

- Spot and linears expose `StreamClient.ReconnectPrivate` and
  `WsConfig.OnPrivateReconnect` for recovering private subscriptions and
  reconciling missed updates before delivery resumes.
- **WS: a failed write while resubscribing now ends the connection attempt.**
  The supervisor reconnects and retries the registered subscriptions instead
  of logging a warning and continuing with a partially subscribed connection.

## [v2.8.2] — 2026-12-08

Spot amend: retCode 10001 is an error again. Behaviour change, no API change.

### Fixed

- **Spot: `ModifyOrder` / `ModifyBatchOrders` no longer turn every retCode
  10001 into a success.** Bybit V5 answers 10001 to any "params error";
  "order not modified" (the new price / quantity equal the current ones)
  is only one of its messages. The spot client treated ANY 10001 as an
  idempotent no-op: `ModifyOrder` returned an `OrderInfo` built from the
  request with a nil error — also for a genuine parameter error — and
  `ModifyBatchOrders` left 10001 rows out of the aggregated error (no
  `RejectReason` on the row) and dropped a request-level 10001. Now 10001
  is returned like any other non-zero retCode: `*bybit.Error` with the
  venue message (single amend — a zero `OrderInfo`), a batch row carries
  `RejectReason` and is part of `errors.Join`. The linears client always
  worked this way.

  **Migration:** a consumer that relied on the success must check
  `BybitCode == "10001"` and the message text ("not modified") itself to
  recognise a no-op amend.

## [v2.8.1] — 2026-12-07

WebSocket connection lifetime. Non-breaking.

### Fixed

- **WS: a connection no longer dies with the ctx of the first `Watch*`.**
  The supervisor of a shared public / private connection ran on the ctx of
  the first caller; when that ctx was cancelled it exited for good and
  every other and every later subscription of the client silently received
  nothing (later `Subscribe` calls queued "until connect" with no error).
  A consumer hit it on a symbol hot-swap and when it cancelled a
  `WatchPositions` attempt to resubscribe. The connection now lives
  until `StreamClient.Close` (`context.WithoutCancel` in `ws.Conn.Start`,
  the same fix as go-okx v2.8.1); `Start` after `Close` is a no-op.
  Cancelling the ctx of a `Watch*` does not remove its subscription — it
  lives until `Unsubscribe` / `StreamClient.Close`, as it always did for
  every caller but the first.

## [v2.8.0] — 2026-11-24

Connection liveness: a stalled REST connection or WebSocket is replaced
within seconds instead of minutes. Non-breaking.

### Changed

- **REST: HTTP/2 connection health check.** All requests to a host share
  one HTTP/2 connection; when its flow stalled with the socket open (a
  proxy flow, a dropped NAT entry) every request waited its timeout until
  the connection died on its own — minutes. The transport now sends a PING
  after 1 s without incoming frames and closes the connection if it is not
  answered within 2 s; the next request dials a new one, so a request caught
  on a stalled connection fails within ~3 s.
- **WS: the reconnect backoff restarts after a healthy connection** (one
  that lived ≥ 30 s, as in go-bitget). Before, the backoff only grew over
  the process lifetime and after a handful of reconnects every later one
  waited `ReconnectMaxBackoff`. Callers that set a short
  `WS.ReadTimeout` (ping + a few seconds) to detect stalled sockets now
  redial promptly.

## [v2.7.2] — 2026-09-29

Bug fix, non-breaking for mainnet: endpoint resolution for Testnet /
Demo Trading.

### Fixed

- **`Config.Demo` / `Config.Testnet` ignored when starting from
  `DefaultConfig()`.** `DefaultConfig()` pre-fills every URL with the
  production value, and `NewClient` switched only empty URL fields, so
  `DefaultConfig()` + `Demo = true` (the pattern of
  `examples/internal/exhelp` and of the desk connector) kept production
  REST and the production private stream — demo keys against mainnet.
  A URL still equal to the production default now counts as unset and
  gets the environment default; explicit non-production URLs (mock
  server, gateway) are kept verbatim.
- **Demo Trading public WS stays on `wss://stream.bybit.com`** — pinned
  by a test for every public category. Demo has only a private stream
  (`wss://stream-demo.bybit.com/v5/private`); `stream-demo.bybit.com`
  answers a handshake on `/v5/public/*` with 404 (seen by the caller as
  `bad handshake`, i.e. no market data), per
  https://bybit-exchange.github.io/docs/v5/demo.
- **Testnet inverse / option public WS** now default to
  `stream-testnet.bybit.com/v5/public/{inverse,option}` (new
  `TestnetWsPublicInverseURL` / `TestnetWsPublicOptionURL`) instead of
  the production hosts.
- **Testnet + Demo together** resolve REST and WS from one environment
  (testnet); previously REST went to demo and WS to testnet.
- **WS tickers and orderbook snapshots carry the publish time**
  (linears + spot). `TickerUpdate.TsMs` and `OrderBookSnapshot.TsMs`
  were always 0 on the WS path: the dispatcher handed a subscription
  only topic / type / data and dropped the envelope `ts`. The internal
  `ws.Subscription` gains an optional `TimedHandler` that receives the
  frame time — the envelope `ts`, or the local receive time when a frame
  has none, never 0 — and `WatchTicker` / `WatchOrderBook` fill `TsMs`
  from it. Public signatures are unchanged; `Handler`-based
  subscriptions (trades, klines, private channels) work as before.
  Callers that used `TsMs` as the price time saw 0 (the trading core
  dropped every market-data snapshot of Bybit linears, 2026-09-29).

## [v2.7.1] — 2026-09-07

Bug fix, non-breaking: quantity precision on integer lot steps.

### Fixed

- **`SymbolInfo.QuantityPrecision` for integer steps** (linears + spot;
  `PricePrecision` is unchanged and still mirrors Bybit's price scale). The values were `-step.Exponent()`, and
  shopspring parses `"10"` with exponent 0, so a symbol with
  `qtyStep=10` reported precision 0 ("whole units") instead of -1
  ("tens"). A caller rounding to that precision sent 332 where Bybit
  accepts 330/340; Bybit truncates to the step silently and applies
  `minNotionalValue` afterwards, turning a 5.00 USDT order into
  `110094 Order does not meet minimum order value 5USDT` (IRYSUSDT
  linear, 2026-09-07). Precision is now derived from the normalised
  step via `internal/v5common.Precision`: `"10"` → -1, `"100"` → -2,
  `"0.0010"` → 3. Fractional steps without trailing zeros are
  unchanged.

## [v2.7.0] — 2026-08-30

Additive, non-breaking: RPI taker access on order placement.

### Added

- **`CreateOrderRequest.RPITakerAccess bool`** (linears + spot) — emits
  `rpiTakerAccess: true` in the `/v5/order/create` body, making the order
  eligible to match against RPI (Retail Price Improvement) quotes. The
  wire key is emitted only when the flag is `true`, so existing callers
  and accounts without RPI taker access see zero behaviour change. Batch
  create (`/v5/order/create-batch`) inherits the field automatically via
  the shared body builder. Amend is untouched: Bybit documents
  `rpiTakerAccess` for Place Order / SBE Order Entry only.

## [v2.6.1] — 2026-08-18

Additive, non-breaking: Retail Price Improvement TimeInForce.

### Added

- **`types.TimeInForceRPI = "RPI"`** — Bybit V5 Retail Price Improvement
  maker TIF (post-only, matches Web/App takers only). Re-exported from
  `linears/types` and `spot/types`. Place-order already forwards
  `timeInForce` verbatim, so no trading-path change.

## [v2.6.0] — 2026-07-02

Additive, non-breaking: dynamic per-topic unsubscribe on the linear stream.
Existing `Watch*`/`Close` APIs are unchanged.

### Added

- **`linears.StreamClient.Unsubscribe(topic string) error`** — cancels a single
  live subscription and, if the socket is up, sends a Bybit V5
  `{"op":"unsubscribe"}` frame so the server stops pushing that topic. Routes
  public (`orderbook.*`, `tickers.*`, `publicTrade.*`, `kline.*`) vs private
  (`order`, `position`, `execution`, `wallet`) topics to the correct
  connection. Idempotent (unknown topic / not-yet-connected socket → no-op).
  Complements `Watch*` for callers that multiplex many symbols over one
  persistent connection and need per-symbol teardown without tearing down the
  whole socket via `Close`.

## [v2.5.0] — 2026-05-24

Part C — broader Bybit V5 API coverage on top of the stable v2.1 line
(linears + spot). All new profiles follow the same factory pattern
(`Register*Factory` / `Client.*()`). Existing linears/spot APIs are
unchanged — **non-breaking** for current consumers.

### Added

- **`asset/` (new profile, C1)** — Bybit V5 funding-account REST:
  - `GetCoinInfo` — `/v5/asset/coin/query-info`
  - `GetAllCoinsBalance`, `GetSingleCoinBalance`, `GetTransferableCoins`
  - `CreateInternalTransfer`, `GetInternalTransferRecords`
  - `GetDepositAddress`, `GetDepositRecords`, `GetAllowedDepositCoins`, `SetDepositAccount`
  - `CreateWithdraw`, `CancelWithdraw`, `GetWithdrawRecords`, `GetWithdrawableAmount`
  - `asset/types/` — coin/transfer/deposit/withdraw domain types
  - `examples/asset-coin-info` — read-only smoke test
- **Root client** — `RegisterAssetFactory` / `Client.Asset()` lazy accessor
  (import `_ "github.com/tonymontanov/go-bybit/v2/asset"` or any asset import)
- **`account/` (new profile, C2)** — Bybit V5 extended account REST:
  - `GetAccountInfo` — `/v5/account/info`
  - `GetFeeRate` — `/v5/account/fee-rate`
  - `GetTransactionLog` — `/v5/account/transaction-log`
  - `GetCollateralInfo` — `/v5/account/collateral-info`
  - `GetBorrowHistory` — `/v5/account/borrow-history`
  - `GetCoinGreeks` — `/v5/asset/coin-greeks`
  - `SetMarginMode`, `SetCollateralCoin`, `SetHedgingMode`
  - `account/types/` — domain types
  - `examples/extended-account-info` — read-only smoke test
- **Root client** — `RegisterAccountFactory` / `Client.Account()` lazy accessor
  (import `_ "github.com/tonymontanov/go-bybit/v2/account"` or any account import)
- **`linears/` market extended (C3)**:
  - `GetFundingRateHistory` — `/v5/market/funding/history`
  - `GetOpenInterest` — `/v5/market/open-interest`
  - `linears/types/` — `FundingRateHistory`, `OpenInterestHistory` domain types
  - `examples/market-data` — extended with funding/OI dumps
- **`broker/` (new profile, C4)** — Bybit V5 exchange broker REST:
  - `GetAccountInfo` — `/v5/broker/account-info`
  - `GetEarnings` — `/v5/broker/earnings-info`
  - `GetSubMemberDepositRecords` — `/v5/broker/asset/query-sub-member-deposit-record`
  - `GetVoucherSpec`, `DistributeVoucher`, `GetVoucherDistribution`
  - `broker/types/` — domain types
  - `examples/broker-account-info` — read-only smoke test
- **Root client** — `RegisterBrokerFactory` / `Client.Broker()` lazy accessor
  (import `_ "github.com/tonymontanov/go-bybit/v2/broker"` or any broker import)
- **`affiliate/` (new profile, C5)** — Bybit V5 affiliate / referral REST:
  - `GetAffiliateUserList` — `/v5/affiliate/aff-user-list`
  - `GetAffiliateUserInfo` — `/v5/user/aff-customer-info`
  - `GetFriendReferrals` — `/v5/user/invitation/referrals`
  - `affiliate/types/` — domain types
  - `examples/affiliate-user-list` — read-only smoke test
- **Root client** — `RegisterAffiliateFactory` / `Client.Affiliate()` lazy accessor
  (import `_ "github.com/tonymontanov/go-bybit/v2/affiliate"` or any affiliate import)
- **`premarket/` (new profile, C6)** — Bybit V5 pre-market perpetual REST:
  - `GetInstruments`, `GetPreLaunchInstruments` — `/v5/market/instruments-info`
  - `GetRiskLimit` — `/v5/market/risk-limit`
  - `GetTickers` — `/v5/market/tickers` (preOpenPrice, preQty, curPreListingPhase)
  - `premarket/types/` — domain types with `preListingInfo` parsing
  - `examples/premarket-instruments` — read-only smoke test (no keys required)
- **Root client** — `RegisterPreMarketFactory` / `Client.PreMarket()` lazy accessor
  (import `_ "github.com/tonymontanov/go-bybit/v2/premarket"` or any premarket import)

### Changed

- **`types/enums.go`** — add `AccountTypeFund` / `AccountTypeEarn` for asset
  wallet partitions (FUND / EARN on `/v5/asset/*` wire).

## [v2.1.1] — 2026-05-24

Documentation-only patch on top of the complete v2 line (spot profile
in v2.0.0 + shared `types/` in v2.1.0). No API or wire-format changes.

### Changed

- **`spot/types/ticker-update.go`** — file-level WARNING + struct comment
  explaining that Bybit V5 spot `tickers.{symbol}` never populates
  `bid1Price` / `ask1Price` / `bid1Size` / `ask1Size` (verified live).
  Directs consumers to `StreamClient.WatchOrderBook(depth=1)` for
  top-of-book on spot.
- **`spot/stream.go`** — `WatchTicker` doc-block adds the same
  SPOT TOP-OF-BOOK CAVEAT.

## [v2.1.0] — 2026-05-23

Pulls the protocol-common type definitions out of `linears/types/` and
`spot/types/` into a new neutral package
`github.com/tonymontanov/go-bybit/v2/types/`. The two profile packages
become thin layer-2 wrappers (alias re-exports + profile-specific
types) on top of the layer-1 common package.

This eliminates ~9 files of byte-identical parallel copy-paste between
the two profiles and matches the layout of `github.com/tonymontanov/go-okx/v2`
(top-level `types/` + per-profile alias re-exports).

### Compatibility

The refactor is **non-breaking** at the Go API level:

- All previously-exported names under `linears/types` and `spot/types`
  remain accessible at the same paths.
- Aliases preserve type identity — `linears/types.OrderBookLevel` and
  `spot/types.OrderBookLevel` are now both spelled
  `github.com/tonymontanov/go-bybit/v2/types.OrderBookLevel` under the
  hood. Code that constructs / passes these values continues to
  compile unchanged.
- Constants are re-exported with `const X = commontypes.X`, so call
  sites like `linears/types.SideTypeBuy` or `spot/types.OrderStatusFilled`
  do not need updates.

### Added

- **`types/` (new package)** — protocol-common domain types shared
  across all V5 profiles:
  - `enums.go`: `Category`, `SideType`, `OrderType`,
    `TimeInForceType`, `OrderStatus` (base catalogue), `AccountType`.
  - `order-book-level.go`, `order-book-snapshot.go`,
    `timeframe.go`, `candle.go` (+ `Candles`),
    `trade-update.go`, `kline-update.go`,
    `cancel-order-request.go`, `balance.go` (+ `CoinBalance`).

### Changed

- **`linears/types/`** — `enums.go`, `order-book-level.go`,
  `order-book-snapshot.go`, `timeframe.go`, `candle.go`,
  `trade-update.go`, `kline-update.go`, `cancel-order-request.go`,
  `balance.go` rewritten as alias re-exports of the common package.
  Linears-only types (`PositionIdx`, `PositionMode`, trigger-only
  `OrderStatus` constants `Untriggered` / `Triggered`,
  `SymbolInfo`, `CreateOrderRequest`, `ModifyOrderRequest`,
  `OrderInfo`, `ExecutionInfo`, `TickerUpdate`, `PositionInfo`,
  `BatchOrderResult`) remain declared locally.
- **`spot/types/`** — same alias-rewrite for the protocol-common
  files. Spot-only types (`MarginTrading`, `MarketUnit`,
  `SymbolInfo`, `CreateOrderRequest`, `ModifyOrderRequest`,
  `OrderInfo`, `ExecutionInfo`, `TickerUpdate`, `BatchOrderResult`)
  remain declared locally. The spot profile no longer pulls in
  `linears/types` (the two profile packages are now siblings, not
  cousins).
- **Documentation** — `linears/types/doc.go` and `spot/types/doc.go`
  rewritten to describe the new layered model.

### Internal

- `internal/v5common/` is unchanged. The generic
  `ConvertOrderBookLevels[T]` helper continues to work because the
  per-profile `OrderBookLevel` types alias the same common type.
- The `orderbook/` engine continues to use its own internal `Level`
  type for engine-level isolation; profile packages adapt at the
  boundary as before.

## [v2.0.0] — 2026-05-23

Adds first-class **spot** category support and reorganises a small slice
of internals so the new profile and the existing `linears/` package can
share low-level helpers without breaking each other.

### Module path

Per Go's semantic-import-versioning rule, the module path moves to
`github.com/tonymontanov/go-bybit/v2`. Update consumers with:

```bash
go get github.com/tonymontanov/go-bybit/v2@v2.0.0
```

and rewrite imports `github.com/tonymontanov/go-bybit{,/<sub>}` →
`github.com/tonymontanov/go-bybit/v2{,/<sub>}`. The `linears/` public
type/method surface is otherwise byte-identical to v1.0.0; the rename
is mechanical (`gofmt -r 'a -> b'` works).

The major bump is driven by the import-path move, the new
`internal/v5common` package (changes the import graph), the `spot/`
package becoming a public API, and the `orderbook/` engine now exposing
its own `Level` type instead of `linears/types.OrderBookLevel` (callers
using the engine directly need a one-line conversion; callers using
`linears.Stream` are unaffected).

### Added

- **`spot/` profile** (Bybit V5 spot category).
  - REST: `Trading.{CreateOrder, ModifyOrder, CancelOrder, CreateBatchOrders,
    ModifyBatchOrders, CancelBatchOrders, CancelAllOrders, CancelForgottenOrders}`,
    `Account.{GetWalletBalance, GetOpenOrders}`,
    `MarketData.{GetSymbolInfo, GetOrderBook, GetHistoricalCandles}`.
  - Spot batch endpoints are UTA-only on Bybit; the SDK enforces
    `MaxBatchSize=10` (vs. 20 on linears) and surfaces idempotent
    "order not modified" / "leverage not modified" responses as
    successful no-ops, mirroring linears behaviour.
  - WebSocket: `Stream.{WatchOrderBook, WatchTicker, WatchTrades,
    WatchKline}` (public) and `Stream.{WatchOrders, WatchExecutions,
    WatchWallet}` (private; UTA-only on the wire). Public stream uses
    a dedicated spot WS endpoint (`Config.WS.PublicSpotURL`); the
    private endpoint is shared with linears per UID.
  - `spot/types/`: `SymbolInfo` exposes `MarginTrading` /
    `Innovation` / `BasePrecision` / `MinOrderAmt` / `MaxOrderAmt`;
    `OrderInfo` exposes `MarketUnit` / `IsLeverage`; `TickerUpdate`
    exposes `UsdIndexPrice` (no MarkPrice / FundingRate / OpenInterest
    on spot).
  - Hard-pinned `category=spot` on every REST call; the spot package
    is decoupled from `linears/types` to keep versioning independent.
- **Examples**: `examples/spot-{market-data, orderbook-watcher,
  public-streams, account-info, simple-trade, inventory-monitor}`,
  mirroring the linears examples one-for-one. `exhelp.NewSpotClient`
  helper added so each example stays a few lines of demonstration
  code.

### Changed

- **`internal/v5common/`** (new internal package). Houses numeric
  parsing (`Dec` / `Ms`), V5 reject-reason normalisation, the
  generic `ConvertOrderBookLevels[T]` helper, and the orderbook
  depth clamp. Both `linears/` and `spot/` route through it; per-
  profile thin aliases (`linears.dec`, `spot.dec`, etc.) preserve
  the existing call sites.
- **`orderbook/` engine** is no longer typed against
  `linears/types.OrderBookLevel`. `orderbook.Snapshot` and
  `orderbook.Delta` now use the in-package `orderbook.Level` struct.
  `linears/` and `spot/` ship a tiny conversion layer at the
  package boundary so callers using `Stream.WatchOrderBook` see
  no change. Callers driving the engine directly need to map
  between `orderbook.Level` and their own profile-specific level
  type — typically a single `for { … }` loop.
- **Root client** gains `RegisterSpotFactory` /
  `Client.Spot()` plumbing symmetric to `Linears()`. Importing the
  `spot` package (or any example that does) is what wires the
  factory; the root client remains free of an explicit `spot`
  import to avoid an import cycle.

### Tests

- Full contract suite for `spot/` against `httptest`: instrument
  parsing (Innovation / MarginTrading), depth clamping, paginated
  `GetOpenOrders`, `CreateOrder` happy + Rejected paths, idempotent
  vs. propagated `ModifyOrder` retCodes (10001 vs. 110001),
  `CancelAllOrders`, `CreateBatchOrders` partial-failure shapes.
- Validation suite covers all `build*Body` paths, the orderLinkID
  pattern, the batch-error filter and the depth clamp.

### Notes

- `linears/` users do not need to change anything to upgrade to
  `v2.0.0`. Direct users of the orderbook engine update their level
  type in one place.
- Spot rate-limit budgets are intentionally NOT bundled with the SDK;
  the connector layer in the consuming application owns them.

## [v1.0.0] — 2026-05-23

First **stable** release of the Bybit V5 Go SDK. Promotes the
`v1.0.0-alpha.*` line to GA after a multi-day production soak with
`market-making-desk-core` (Spread Quoter, Backrun Chase Order, Default
templates) — see `bybit-linears-22.5.2026_02.log` and
`bybit-linears-23.5.2026.log` for the qualifying runs.

No public-API changes since `v1.0.0-alpha.1`; this is a stability
checkpoint. Future SDK additions (spot profile, broader API coverage)
will ship under `v2.0.0` / `v2.5.0` per the project roadmap.

## [v1.0.0-alpha.1] — 2026-05-22

### Added

- `linears/types.SymbolInfo` now exposes `MinPrice` and `MaxPrice`
  (`decimal.Decimal`) parsed from Bybit V5 `priceFilter.minPrice` /
  `priceFilter.maxPrice`. Required by callers that must clamp client
  prices into the exchange-allowed band before submitting an order.
- Contract tests (`linears/contract_test.go::TestContract_GetSymbolInfo`)
  assert the new fields are wired through end-to-end.

### Changed

- `OrderInfo.RejectReason` is now normalized to an empty string when
  Bybit ships its `"EC_NoError"` sentinel for non-rejected orders.
  Other reason codes are surfaced verbatim. The change is symmetric
  across REST (`Account.GetOpenOrders` / `GetOrderHistory`) and the
  private `order` WebSocket stream. Callers can now reliably branch on
  `o.RejectReason != ""` without filtering "EC_NoError".
- `linears.TradingClient.ModifyOrder`: doc clarified — Bybit's
  `/v5/order/amend` response contains only `orderId / orderLinkId`,
  the SDK echoes the AMENDED fields (`NewPrice` / `NewQuantity`) into
  `OrderInfo`; untouched fields stay at zero. To get the full
  post-amend state poll `GetOpenOrders` or watch the `order` WS stream.

### Examples

- `examples/simple-trade`: amend output now prints only `newQty`
  (the amended field) instead of confusing `price=0`.
- `examples/market-data`: prints `requested=K returned=asks/bids=N`
  and caps the on-screen rows to TOP-10 — Bybit V5 only accepts depth
  in {1, 50, 200, 500}, so the SDK clamps to the nearest allowed
  level; the example now makes that explicit.
- `examples/inventory-tracker`: progress logs around `ClosePosition`
  with a 10-second per-call REST budget so a stuck request fails
  loudly instead of hanging the demo.

## [v1.0.0-alpha.0] — 2026-05-20

Initial public release of the Bybit V5 Go SDK. Covers the **linear**
category (USDT/USDC perpetuals + USDC futures); spot, inverse and option
profiles are out of scope for v1.

### Added

- **Root client / transport** (M0)
  - `bybit.Client` with lazy domain sub-clients (`Linears()`, `Spot()`).
  - HMAC-SHA256 signing for REST (`X-BAPI-*` headers) and WebSocket
    (`{"op":"auth","args":[apiKey, expires, signature]}`).
  - `internal/rest` HTTP client with V5 envelope parsing, rate-limit
    header forwarding (`X-Bapi-Limit-*`), and structured `RateLimitEvent`
    observer.
  - `internal/ws` connection: dial → auth → subscribe → app-level ping,
    transparent reconnect with exponential backoff + jitter, automatic
    resubscribe on every connect.
  - Typed `*bybit.Error` with orthogonal axes (Kind, HTTPStatus,
    BybitCode, Cause) and `Is*` predicates (`IsRateLimit`, `IsAuth`,
    `IsInvalidRequest`, `IsExchange`, `IsNetwork`).
  - `MapBybitCode` / `MapHTTPStatus` mapping with table-driven tests.

- **`linears/` REST core** (M1)
  - Trading: `CreateOrder`, `ModifyOrder`, `CancelOrder` and batch
    variants (chunked at `MaxBatchSize=20`), `CancelAllOrders` (per
    symbol), `CancelForgottenOrders` (age-based).
  - Account: `GetWalletBalance` (UNIFIED + CONTRACT), `GetPosition`,
    paginated `GetOpenOrders`, `SetLeverage`, `SetPositionMode`,
    `ClosePosition` (emulated as a market reduce-only order).
  - MarketData: `GetSymbolInfo`, `GetOrderBook` (depth clamped to
    1/50/200/500), `GetHistoricalCandles`.
  - Local validation surfaces `ErrorKindInvalidRequest` without
    contacting Bybit (orderLinkId pattern, qty > 0, etc.).

- **`orderbook/` engine** (M2)
  - L2 engine with `ApplySnapshot` / `ApplyDelta`, sequence- and
    service-restart-based gap detection (Bybit does not ship CRC32),
    `TopLevels` / `BestBidAsk` / `LastUpdateID` accessors. No locks on
    the read path.

- **`linears/` WebSocket streams** (M3)
  - Public: `WatchOrderBook` (engine-backed, snapshot-vs-delta routed
    via the envelope `type`), `WatchTicker` (delta merging on top of
    the last snapshot), `WatchTrades`, `WatchKline`.
  - Private: `WatchOrders`, `WatchPositions`, `WatchExecutions`,
    `WatchWallet`, all filtered to `category=linear`.
  - Mock-WS tests cover snapshot+delta, sequence gap, ticker delta
    merging, batched trades, kline decode, the auth handshake on the
    private endpoint, and the auth-required short-circuit when keys are
    missing.

- **Examples** (M4)
  - `examples/market-data`: public REST — instrument spec, orderbook
    snapshot, historical klines.
  - `examples/orderbook-watcher`: live order book over WS with a local
    engine (snapshot + deltas).
  - `examples/public-streams`: aggregated public WS (orderbook + ticker
    + trades + 1m klines).
  - `examples/account-info`: read-only signed REST — wallet, position,
    open orders.
  - `examples/inventory-monitor`: private WS — `order`, `position`,
    `execution`, `wallet`.
  - `examples/simple-trade`: signed PostOnly limit create → amend →
    cancel.
  - `examples/inventory-tracker`: end-to-end MARKET BUY → hold →
    `ClosePosition` with live private-stream updates.
  - Shared `examples/internal/exhelp` helper (.env loading, guards,
    classify).

### Notes

- Demo / Testnet support is wired in `Config.Testnet` / `Config.Demo` but
  exercised only superficially in v1.
- `spot/` profile is reserved for a future milestone (`M5+`).

[Semantic Versioning]: https://semver.org
[Unreleased]: https://github.com/tonymontanov/go-bybit/compare/v2.6.0...HEAD
[v2.6.0]: https://github.com/tonymontanov/go-bybit/releases/tag/v2.6.0
[v2.0.0]: https://github.com/tonymontanov/go-bybit/releases/tag/v2.0.0
[v1.0.0]: https://github.com/tonymontanov/go-bybit/releases/tag/v1.0.0
[v1.0.0-alpha.1]: https://github.com/tonymontanov/go-bybit/releases/tag/v1.0.0-alpha.1
[v1.0.0-alpha.0]: https://github.com/tonymontanov/go-bybit/releases/tag/v1.0.0-alpha.0
