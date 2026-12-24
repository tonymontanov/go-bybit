# Product: go-bybit

High-performance Go SDK for the Bybit V5 exchange API, targeting HFT / algorithmic trading.

- Module path: `github.com/tonymontanov/go-bybit/v2`
- Status: linear and spot categories are covered end-to-end; inverse and option categories remain out of scope.
- Project specification: [docs/TS-SINGLE-EXCHANGE-SDK-EN.md](TS-SINGLE-EXCHANGE-SDK-EN.md).

## Who it is for

Go engineers building trading connectors and low-latency services on Bybit; the desk's trading core and sibling tools.

## What it provides

- REST and WebSocket primitives, authentication and transport for the V5 API.
- Section clients such as [linears](../linears/) and [spot](../spot/), shared types in [types](../types/), shared conversions in [internal/v5common](../internal/v5common/), and an order book engine in [orderbook](../orderbook/).

## Boundaries

- Single exchange: cross-exchange unification, routing and budgeting stay with the caller.
- Inverse and option categories are not part of the current scope; do not infer them from the roadmap.
- Live services, publication, tagging, committing and pushing require authorization ([SECURITY.md](SECURITY.md)).

## Success

A change preserves section-specific field meanings, exchange category names, decimal precision, return codes and item-level results, and passes a local contract test.
