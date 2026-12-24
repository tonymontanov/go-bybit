# Design principles: go-bybit

The invariants are in [AGENTS.md](../AGENTS.md); this page names the boundaries to preserve.

## Layering

- Start at [NewClient](../client.go) and select the V5 category and section, such as [linears](../linears/) or [spot](../spot/).
- Shared conversions live in [internal/v5common](../internal/v5common/), protocol types in [types](../types/), transport in [internal/rest](../internal/rest/) or [internal/ws](../internal/ws/), authentication in [internal/auth](../internal/auth/).
- Implement a shared operation once in the common layer and specialize it in each section. Never import one product section into another. Preserve factory registration, lazy initialization and section-specific types.

## Contract

- Preserve section-specific field meanings and the exchange's category names.
- Preserve decimal precision, exchange return codes and item-level results.
- For a book update distinguish update ID, cross sequence and timestamp; trace the snapshot through the [book engine](../orderbook/) before changing continuity logic.
- Follow the [README](../README.md) for typed declarations and file headers. Use [codec](../internal/codec/) for JSON and pass the caller's context through the request.

## Hot path

- Do not add reflection or allocations to hot paths; measure the affected operation before and after under identical conditions.
- Keep the module path, supported Go version and public signatures unless the task specifically changes them.
