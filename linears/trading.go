/*
FILE: linears/trading.go

DESCRIPTION:
Trading sub-client for the Bybit V5 linear category. Implements:

  - CreateOrder           : POST /v5/order/create
  - ModifyOrder           : POST /v5/order/amend
  - CancelOrder           : POST /v5/order/cancel
  - CreateBatchOrders     : POST /v5/order/create-batch    (≤ 20 per call)
  - ModifyBatchOrders     : POST /v5/order/amend-batch     (≤ 20)
  - CancelBatchOrders     : POST /v5/order/cancel-batch    (≤ 20)
  - CancelAllOrders       : POST /v5/order/cancel-all      (one symbol)
  - CancelForgottenOrders : age-based cancel via GetOpenOrders + cancel-batch.

BYBIT V5 SPECIFICS:
  - All trading endpoints take the same JSON envelope:
        { "category": "linear", "symbol": "...", ... }
    The category is hard-pinned in this package; the caller never passes it.
  - timeInForce=PostOnly is rewritten to (orderType=Limit, timeInForce=PostOnly)
    on the wire. Empty TIF defaults to GTC for Limit and IOC for Market.
  - orderLinkId pattern: 1..36 chars [A-Za-z0-9_.-]. The SDK validates and
    rejects locally without sending.
  - Batch endpoints return TWO parallel arrays in the response:
        result.list[i]      → the success-path identifiers,
        retExtInfo.list[i]  → {code, msg} per sub-request.
    A non-zero top-level retCode propagates as a fatal *bberr.Error;
    per-row failures are flattened into BatchOrderResult.

SDK-LEVEL INVARIANTS (validated before sending):
  - CreateOrder: Symbol/Side non-empty, Quantity > 0, Price > 0 for limit.
  - ModifyOrder: Symbol non-empty; exactly one of OrderID/ClientOrderID;
    at least one of NewQuantity/NewPrice non-zero.
  - CancelOrder: Symbol non-empty; exactly one of OrderID/ClientOrderID.

INTERNAL STATE:
  - clOrdToOrd / ordToClOrd / createdAtMs : ID mapping caches, mirroring the
    OKX/Binance trading clients. Removed synchronously on cancel/fill.
*/

package linears

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	bybit "github.com/tonymontanov/go-bybit/v2"
	"github.com/tonymontanov/go-bybit/v2/internal/codec"
	"github.com/tonymontanov/go-bybit/v2/internal/rest"
	"github.com/tonymontanov/go-bybit/v2/linears/types"
)

// MaxBatchSize — Bybit V5 limit on batch trade endpoints for the linear
// category. Spot caps at 10, options at 20; we expose only the linear
// limit here.
const MaxBatchSize = 20

// orderLinkIDPattern — allowed characters and length for orderLinkId.
// Bybit V5 docs §Trade > Place Order: max 36 chars, [A-Za-z0-9_.-].
var orderLinkIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,36}$`)

type tradingParent interface {
	rest() restDoer
	Account() *AccountClient
	signerEnabled() bool
}

// TradingClient — trading sub-client.
type TradingClient struct {
	c tradingParent

	mu          sync.RWMutex
	clOrdToOrd  map[string]string
	ordToClOrd  map[string]string
	createdAtMs map[string]int64 // clOrdId → ms; powers CancelForgottenOrders
}

func newTradingClient(c tradingParent) *TradingClient {
	return &TradingClient{
		c:           c,
		clOrdToOrd:  make(map[string]string, 1024),
		ordToClOrd:  make(map[string]string, 1024),
		createdAtMs: make(map[string]int64, 1024),
	}
}

// ---------------------------------------------------------------------
// Single-order endpoints.
// ---------------------------------------------------------------------

// CreateOrder places a single order.
//
// On success returns OrderInfo with OrderID/ClientOrderID/CreatedAtMs and
// RateLimits populated (Bybit echoes orderId+orderLinkId only, the SDK
// fills the request-side fields in Side/OrderType/Price/Quantity for
// caller convenience).
//
// SDK-side validation runs before the request — invalid inputs return
// *bberr.Error with Kind=InvalidRequest WITHOUT contacting Bybit.
func (t *TradingClient) CreateOrder(ctx context.Context, req types.CreateOrderRequest) (types.OrderInfo, error) {
	var info types.OrderInfo

	var body map[string]any
	var err error
	body, err = t.buildCreateOrderBody(req)
	if err != nil {
		return info, err
	}

	var resp rest.Response
	var rateLimits map[string]string
	resp, rateLimits, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/create",
		Body:   body,
		Signed: true,
		Meta: rest.RequestMeta{
			OrderCount: 1,
			Symbols:    []string{req.Symbol},
			Category:   string(bybit.RateLimitCategoryPlace),
		},
	})
	if err != nil {
		return info, err
	}

	var ack orderAckPayload
	if err = resp.UnmarshalResult(&ack); err != nil {
		return info, bybit.NewError(bybit.ErrorKindUnknown, "", "trading.CreateOrder: parse", err)
	}

	var now int64 = time.Now().UnixMilli()
	info = types.OrderInfo{
		OrderID:       ack.OrderID,
		ClientOrderID: ack.OrderLinkID,
		Symbol:        req.Symbol,
		Side:          req.Side,
		OrderType:     resolveOrderType(req),
		TimeInForce:   resolveTimeInForce(req),
		Price:         req.Price,
		Quantity:      req.Quantity,
		LeavesQty:     req.Quantity,
		Status:        types.OrderStatusNew,
		PositionIdx:   req.PositionIdx,
		ReduceOnly:    req.ReduceOnly,
		CreatedAtMs:   now,
		UpdatedAtMs:   now,
		RateLimits:    rateLimits,
	}
	t.rememberMapping(ack.OrderLinkID, ack.OrderID, now)
	return info, nil
}

// ModifyOrder amends a single order. Bybit only allows changing
// qty / price (and the TPSL pair, not exposed in v1) — side, type and
// timeInForce are immutable; for those the order must be cancelled and
// re-created.
//
// Note on the returned OrderInfo: Bybit's /v5/order/amend response body
// carries ONLY orderId and orderLinkId. The SDK fills the returned
// OrderInfo with those plus the AMENDED fields from the request
// (NewPrice / NewQuantity); fields that were not part of the amend
// request (Side, OrderType, Status, Avg, Leaves, ...) stay at their
// zero values. Callers that need the full post-amend state must fetch
// it via Account().GetOpenOrders / GetOrderHistory or rely on the
// private "order" WebSocket stream, both of which Bybit publishes
// authoritatively.
func (t *TradingClient) ModifyOrder(ctx context.Context, req types.ModifyOrderRequest) (types.OrderInfo, error) {
	var info types.OrderInfo

	var body map[string]any
	var err error
	body, err = buildModifyOrderBody(req)
	if err != nil {
		return info, err
	}

	var resp rest.Response
	var rateLimits map[string]string
	resp, rateLimits, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/amend",
		Body:   body,
		Signed: true,
		Meta: rest.RequestMeta{
			OrderCount: 1,
			Symbols:    []string{req.Symbol},
			Category:   string(bybit.RateLimitCategoryAmend),
		},
	})
	if err != nil {
		return info, err
	}

	var ack orderAckPayload
	if err = resp.UnmarshalResult(&ack); err != nil {
		return info, bybit.NewError(bybit.ErrorKindUnknown, "", "trading.ModifyOrder: parse", err)
	}

	info = types.OrderInfo{
		OrderID:       ack.OrderID,
		ClientOrderID: ack.OrderLinkID,
		Symbol:        req.Symbol,
		Price:         req.NewPrice,
		Quantity:      req.NewQuantity,
		LeavesQty:     req.NewQuantity,
		UpdatedAtMs:   time.Now().UnixMilli(),
		RateLimits:    rateLimits,
	}
	return info, nil
}

// CancelOrder cancels a single order. Exactly one of OrderID / ClientOrderID
// must be set.
func (t *TradingClient) CancelOrder(ctx context.Context, req types.CancelOrderRequest) error {
	var body map[string]any
	var err error
	body, err = buildCancelOrderBody(req)
	if err != nil {
		return err
	}

	var resp rest.Response
	resp, _, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/cancel",
		Body:   body,
		Signed: true,
		Meta: rest.RequestMeta{
			OrderCount: 1,
			Symbols:    []string{req.Symbol},
			Category:   string(bybit.RateLimitCategoryCancel),
		},
	})
	if err != nil {
		return err
	}

	var ack orderAckPayload
	if err = resp.UnmarshalResult(&ack); err != nil {
		return bybit.NewError(bybit.ErrorKindUnknown, "", "trading.CancelOrder: parse", err)
	}
	t.forgetMappingByClOrdOrOrd(ack.OrderLinkID, ack.OrderID)
	t.forgetMappingByClOrdOrOrd(req.ClientOrderID, req.OrderID)
	return nil
}

// ---------------------------------------------------------------------
// Batch endpoints.
// ---------------------------------------------------------------------

// CreateBatchOrders places a batch of orders. Slices longer than
// MaxBatchSize are submitted in chunks. Per-row results are returned in
// the same order as the input requests; errors from individual rows
// (retExtInfo.list[i].code != 0) populate BatchOrderResult.Code/Message
// without aborting the whole batch.
//
// The aggregated error (errors.Join of per-row failures) is returned
// alongside the result slice so the caller can branch on err while still
// inspecting the per-row outcome.
func (t *TradingClient) CreateBatchOrders(ctx context.Context, reqs []types.CreateOrderRequest) ([]types.BatchOrderResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	var out []types.BatchOrderResult = make([]types.BatchOrderResult, 0, len(reqs))
	var aggErrs []error

	var chunkStart int
	for chunkStart = 0; chunkStart < len(reqs); chunkStart += MaxBatchSize {
		var chunkEnd int = chunkStart + MaxBatchSize
		if chunkEnd > len(reqs) {
			chunkEnd = len(reqs)
		}
		var chunkResult []types.BatchOrderResult
		var err error
		chunkResult, err = t.createBatchChunk(ctx, reqs[chunkStart:chunkEnd])
		out = append(out, chunkResult...)
		if err != nil {
			aggErrs = append(aggErrs, err)
		}
	}
	if len(aggErrs) > 0 {
		return out, errors.Join(aggErrs...)
	}
	return out, nil
}

func (t *TradingClient) createBatchChunk(ctx context.Context, chunk []types.CreateOrderRequest) ([]types.BatchOrderResult, error) {
	var bodies []map[string]any = make([]map[string]any, 0, len(chunk))
	var bodyErrs []error
	var keptIdx []int
	var i int
	for i = 0; i < len(chunk); i++ {
		var b map[string]any
		var err error
		b, err = t.buildCreateOrderBody(chunk[i])
		if err != nil {
			bodyErrs = append(bodyErrs, fmt.Errorf("batch[%d]: %w", i, err))
			continue
		}
		// In a batch payload Bybit infers `category` from the top-level
		// envelope; per-row `category` keys are tolerated but redundant.
		// We strip them to keep the wire compact.
		delete(b, "category")
		bodies = append(bodies, b)
		keptIdx = append(keptIdx, i)
	}
	var out []types.BatchOrderResult = placeholderBatchResults(chunk)
	if len(bodies) == 0 {
		// Nothing valid to send — surface the local validation errors.
		annotateBatchResults(out, bodyErrs, chunk, nil)
		return out, errors.Join(bodyErrs...)
	}

	var envelope = map[string]any{
		"category": string(types.CategoryLinear),
		"request":  bodies,
	}
	var resp rest.Response
	var rateLimits map[string]string
	var err error
	resp, rateLimits, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/create-batch",
		Body:   envelope,
		Signed: true,
		Meta: rest.RequestMeta{
			OrderCount: len(bodies),
			Symbols:    uniqSortedSymbolsCreate(chunk),
			Category:   string(bybit.RateLimitCategoryPlace),
		},
	})
	if err != nil {
		annotateBatchResults(out, bodyErrs, chunk, rateLimits)
		return out, err
	}

	var resultPayload batchListPayload
	if err = resp.UnmarshalResult(&resultPayload); err != nil {
		annotateBatchResults(out, bodyErrs, chunk, rateLimits)
		return out, bybit.NewError(bybit.ErrorKindUnknown, "", "trading.CreateBatchOrders: parse result", err)
	}
	var extPayload batchExtListPayload
	if err = unmarshalRetExt(resp, &extPayload); err != nil {
		annotateBatchResults(out, bodyErrs, chunk, rateLimits)
		return out, bybit.NewError(bybit.ErrorKindUnknown, "", "trading.CreateBatchOrders: parse retExtInfo", err)
	}

	var aggErrs []error = bodyErrs
	var now int64 = time.Now().UnixMilli()
	var rowIdx int
	for rowIdx = 0; rowIdx < len(keptIdx); rowIdx++ {
		var inputIdx int = keptIdx[rowIdx]
		var src types.CreateOrderRequest = chunk[inputIdx]

		var orderID string
		var orderLinkID string
		if rowIdx < len(resultPayload.List) {
			orderID = resultPayload.List[rowIdx].OrderID
			orderLinkID = resultPayload.List[rowIdx].OrderLinkID
		}

		var code int
		var msg string
		if rowIdx < len(extPayload.List) {
			code = extPayload.List[rowIdx].Code
			msg = extPayload.List[rowIdx].Msg
		}

		var info types.OrderInfo = types.OrderInfo{
			OrderID:       orderID,
			ClientOrderID: orderLinkID,
			Symbol:        src.Symbol,
			Side:          src.Side,
			OrderType:     resolveOrderType(src),
			TimeInForce:   resolveTimeInForce(src),
			Price:         src.Price,
			Quantity:      src.Quantity,
			LeavesQty:     src.Quantity,
			Status:        types.OrderStatusNew,
			PositionIdx:   src.PositionIdx,
			ReduceOnly:    src.ReduceOnly,
			CreatedAtMs:   now,
			UpdatedAtMs:   now,
			RateLimits:    rateLimits,
		}
		if code != 0 {
			info.Status = ""
			info.RejectReason = msg
			aggErrs = append(aggErrs, &bybit.Error{
				Kind:      bybit.MapBybitCode(strconv.Itoa(code), msg),
				BybitCode: strconv.Itoa(code),
				Message:   msg,
			})
		} else if orderLinkID != "" && orderID != "" {
			t.rememberMapping(orderLinkID, orderID, now)
		}
		out[inputIdx] = types.BatchOrderResult{
			Order:   info,
			Code:    code,
			Message: msg,
		}
	}

	if len(aggErrs) > 0 {
		return out, errors.Join(aggErrs...)
	}
	return out, nil
}

// ModifyBatchOrders amends a batch of orders. Rows without a reliable
// reply have ReplyMissing set and no update timestamp.
// A status count mismatch makes the entire chunk ambiguous.
func (t *TradingClient) ModifyBatchOrders(ctx context.Context, reqs []types.ModifyOrderRequest) ([]types.BatchOrderResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	var out []types.BatchOrderResult = placeholderBatchModifyResults(reqs)
	var aggErrs []error

	var batch batchReplyState
	for batch.offset = 0; batch.offset < len(reqs); batch.offset += MaxBatchSize {
		var chunkEnd int = batch.offset + MaxBatchSize
		if chunkEnd > len(reqs) {
			chunkEnd = len(reqs)
		}
		batch.rows = out[batch.offset:chunkEnd]
		var err error = t.modifyBatchChunk(ctx, reqs[batch.offset:chunkEnd], &batch)
		if err != nil {
			aggErrs = append(aggErrs, err)
		}
	}
	return out, batch.joinErrors(aggErrs)
}

func (t *TradingClient) modifyBatchChunk(ctx context.Context, chunk []types.ModifyOrderRequest, batch *batchReplyState) error {
	var bodies []map[string]any = make([]map[string]any, 0, len(chunk))
	var bodyErrs []error
	var keptIdx []int = make([]int, 0, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		var b map[string]any
		var err error
		b, err = buildModifyOrderBody(chunk[i])
		if err != nil {
			bodyErrs = append(bodyErrs, fmt.Errorf("batch[%d]: %w", i, err))
			continue
		}
		delete(b, "category")
		bodies = append(bodies, b)
		keptIdx = append(keptIdx, i)
	}
	if len(bodies) == 0 {
		return errors.Join(bodyErrs...)
	}

	var envelope = map[string]any{
		"category": string(types.CategoryLinear),
		"request":  bodies,
	}
	var resp rest.Response
	var rateLimits map[string]string
	var err error
	resp, rateLimits, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/amend-batch",
		Body:   envelope,
		Signed: true,
		Meta: rest.RequestMeta{
			OrderCount: len(bodies),
			Symbols:    uniqSortedSymbolsModify(chunk),
			Category:   string(bybit.RateLimitCategoryAmend),
		},
	})
	if err != nil {
		return err
	}

	err = t.applyBatchReply(resp, rateLimits, keptIdx, bodyErrs, batch)
	var now int64 = time.Now().UnixMilli()
	for i = range batch.rows {
		if batch.rows[i].IsOK() {
			var order *types.OrderInfo = &batch.rows[i].Order
			order.Price = chunk[i].NewPrice
			order.Quantity = chunk[i].NewQuantity
			order.LeavesQty = chunk[i].NewQuantity
			order.UpdatedAtMs = now
		}
	}
	return err
}

// CancelBatchOrders cancels a batch of orders. Rows without a reliable
// reply have ReplyMissing set and keep their cached ID mappings.
// A status count mismatch makes the entire chunk ambiguous.
func (t *TradingClient) CancelBatchOrders(ctx context.Context, reqs []types.CancelOrderRequest) ([]types.BatchOrderResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	var out []types.BatchOrderResult = placeholderBatchCancelResults(reqs)
	var aggErrs []error

	var batch batchReplyState = batchReplyState{cancel: true}
	if len(reqs) > MaxBatchSize {
		// Earlier chunks remove live mappings before the next REST call.
		// Keep confirmed pairs local to this call for later conflict checks.
		batch.cancelledByClient = make(map[string]string, len(reqs))
		batch.cancelledByOrder = make(map[string]string, len(reqs))
	}
	for batch.offset = 0; batch.offset < len(reqs); batch.offset += MaxBatchSize {
		var chunkEnd int = batch.offset + MaxBatchSize
		if chunkEnd > len(reqs) {
			chunkEnd = len(reqs)
		}
		batch.rows = out[batch.offset:chunkEnd]
		var err error = t.cancelBatchChunk(ctx, reqs[batch.offset:chunkEnd], &batch)
		if err != nil {
			aggErrs = append(aggErrs, err)
		}
	}
	return out, batch.joinErrors(aggErrs)
}

func (t *TradingClient) cancelBatchChunk(ctx context.Context, chunk []types.CancelOrderRequest, batch *batchReplyState) error {
	var bodies []map[string]any = make([]map[string]any, 0, len(chunk))
	var bodyErrs []error
	var keptIdx []int = make([]int, 0, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		var b map[string]any
		var err error
		b, err = buildCancelOrderBody(chunk[i])
		if err != nil {
			bodyErrs = append(bodyErrs, fmt.Errorf("batch[%d]: %w", i, err))
			continue
		}
		delete(b, "category")
		bodies = append(bodies, b)
		keptIdx = append(keptIdx, i)
	}
	if len(bodies) == 0 {
		return errors.Join(bodyErrs...)
	}

	var envelope = map[string]any{
		"category": string(types.CategoryLinear),
		"request":  bodies,
	}
	var resp rest.Response
	var rateLimits map[string]string
	var err error
	resp, rateLimits, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/cancel-batch",
		Body:   envelope,
		Signed: true,
		Meta: rest.RequestMeta{
			OrderCount: len(bodies),
			Symbols:    uniqSortedSymbolsCancel(chunk),
			Category:   string(bybit.RateLimitCategoryCancel),
		},
	})
	if err != nil {
		return err
	}

	return t.applyBatchReply(resp, rateLimits, keptIdx, bodyErrs, batch)
}

// Keep validation and exchange errors ahead of missing replies across all
// chunks so errors.As still finds the original failure.
type batchReplyState struct {
	rows        []types.BatchOrderResult // current chunk of the final result
	cancel      bool
	offset      int
	unknownErrs []error

	cancelledByClient map[string]string
	cancelledByOrder  map[string]string
}

func (batch *batchReplyState) joinErrors(errs []error) error {
	errs = append(errs, batch.unknownErrs...)
	return errors.Join(errs...)
}

// applyBatchReply aligns both lists with the requests actually sent.
// A placeholder stays unknown until its own reply has been verified.
func (t *TradingClient) applyBatchReply(resp rest.Response, rateLimits map[string]string, keptIdx []int, aggErrs []error, batch *batchReplyState) error {
	var operation string = "trading.ModifyBatchOrders"
	if batch.cancel {
		operation = "trading.CancelBatchOrders"
	}
	var result batchListPayload
	result.List = make([]batchListEntry, 0, len(keptIdx))
	if err := resp.UnmarshalResult(&result); err != nil {
		return bybit.NewError(bybit.ErrorKindUnknown, "", operation+": parse result", err)
	}
	var statuses batchReplyStatuses
	if err := statuses.decode(resp, len(keptIdx)); err != nil {
		return bybit.NewError(bybit.ErrorKindUnknown, "", operation+": parse retExtInfo", err)
	}

	// Statuses have no IDs. With a missing status, even equally short
	// lists cannot show that the same request was omitted from both.
	if len(statuses.list) == len(keptIdx) {
		if len(result.List) > len(keptIdx) {
			// Extra identifiers make the success positions ambiguous.
			result.List = nil
		}
		t.alignBatchReply(batch, keptIdx, result.List, &statuses)
	}

	var inputIdx int
	for _, inputIdx = range keptIdx {
		var row *types.BatchOrderResult = &batch.rows[inputIdx]
		row.Order.RateLimits = rateLimits
		if row.ReplyMissing {
			batch.unknownErrs = append(batch.unknownErrs, bybit.NewError(bybit.ErrorKindUnknown, "",
				fmt.Sprintf("%s[%d]: missing or mismatched batch reply", operation, batch.offset+inputIdx), nil))
		}
	}
	// Preserve every exchange error in wire order, including extra
	// statuses that cannot be attributed to individual requests.
	var status batchExtListEntry
	for _, status = range statuses.list {
		if status.Code != 0 {
			var code string = strconv.Itoa(status.Code)
			aggErrs = append(aggErrs, bybit.NewError(bybit.MapBybitCode(code, status.Msg), code, status.Msg, nil))
		}
	}
	return errors.Join(aggErrs...)
}

// Validate every row against the same mapping snapshot before removing
// any IDs. Keep decoding and error construction outside the lock.
func (t *TradingClient) alignBatchReply(batch *batchReplyState, keptIdx []int, ids []batchListEntry, statuses *batchReplyStatuses) {
	var conflicts [MaxBatchSize]bool = conflictingBatchIDs(ids)
	if batch.cancel {
		t.mu.Lock()
		defer t.mu.Unlock()
	} else {
		t.mu.RLock()
		defer t.mu.RUnlock()
	}
	var i int
	for i = range statuses.list {
		if statuses.missing[i] {
			continue
		}
		var row *types.BatchOrderResult = &batch.rows[keptIdx[i]]
		var status batchExtListEntry = statuses.list[i]
		// A full status list identifies rejections by request index. The
		// result list can omit rejected orders and shift later IDs left.
		// Never copy a foreign ID or confirm a success without a match.
		var matched bool = i < len(ids) && !conflicts[i] && ids[i].matches(&row.Order) &&
			t.matchesMappingLocked(ids[i].OrderLinkID, ids[i].OrderID, batch)
		if status.Code == 0 && !matched {
			continue
		}
		row.ReplyMissing = false
		row.Code = status.Code
		row.Message = status.Msg
		if matched {
			row.Order.OrderID = ids[i].OrderID
			row.Order.ClientOrderID = ids[i].OrderLinkID
		}
		if row.Code != 0 {
			row.Order.RejectReason = row.Message
		}
	}
	if batch.cancel {
		for _, i = range keptIdx {
			var row *types.BatchOrderResult = &batch.rows[i]
			if row.IsOK() {
				row.Order.Status = types.OrderStatusCancelled
				var clientID, orderID = t.forgetMappingLocked(row.Order.ClientOrderID, row.Order.OrderID)
				if batch.cancelledByClient != nil && clientID != "" && orderID != "" {
					batch.cancelledByClient[clientID] = orderID
					batch.cancelledByOrder[orderID] = clientID
				}
			}
		}
	}
}

// Check the whole reply before a cancellation can erase evidence of a
// conflicting pair. The bound is MaxBatchSize, independent of input size.
func conflictingBatchIDs(ids []batchListEntry) (conflicts [MaxBatchSize]bool) {
	var i, j int
	for i = 0; i < len(ids) && i < MaxBatchSize; i++ {
		if ids[i].OrderID == "" || ids[i].OrderLinkID == "" {
			continue
		}
		for j = 0; j < i; j++ {
			if ids[j].OrderID == "" || ids[j].OrderLinkID == "" {
				continue
			}
			if (ids[i].OrderID == ids[j].OrderID) != (ids[i].OrderLinkID == ids[j].OrderLinkID) {
				conflicts[i], conflicts[j] = true, true
			}
		}
	}
	return conflicts
}

func (ids batchListEntry) matches(order *types.OrderInfo) bool {
	if (ids.Symbol != "" && ids.Symbol != order.Symbol) ||
		(ids.Category != "" && ids.Category != string(types.CategoryLinear)) {
		return false
	}
	if order.OrderID != "" {
		return ids.OrderID == order.OrderID
	}
	return ids.OrderLinkID == order.ClientOrderID
}

// ---------------------------------------------------------------------
// Bulk endpoints.
// ---------------------------------------------------------------------

// CancelAllOrders cancels every open order for `symbol` in the linear
// category. Returns the cancelled (orderId, orderLinkId) pairs as
// BatchOrderResult; an empty slice means there were no live orders.
//
// Symbol is REQUIRED; calling /v5/order/cancel-all without a symbol on
// derivatives requires the (baseCoin OR settleCoin) filter, which we
// keep out of v1 to prevent accidental account-wide cancels.
func (t *TradingClient) CancelAllOrders(ctx context.Context, symbol string) ([]types.BatchOrderResult, error) {
	if symbol == "" {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CancelAllOrders: symbol is empty", nil)
	}
	var body = map[string]any{
		"category": string(types.CategoryLinear),
		"symbol":   symbol,
	}
	var resp rest.Response
	var rateLimits map[string]string
	var err error
	resp, rateLimits, err = t.c.rest().Do(ctx, rest.Options{
		Method: "POST",
		Path:   "/v5/order/cancel-all",
		Body:   body,
		Signed: true,
		Meta: rest.RequestMeta{
			Symbols:  []string{symbol},
			Category: string(bybit.RateLimitCategoryCancel),
		},
	})
	if err != nil {
		return nil, err
	}

	var payload batchListPayload
	if err = resp.UnmarshalResult(&payload); err != nil {
		return nil, bybit.NewError(bybit.ErrorKindUnknown, "", "trading.CancelAllOrders: parse", err)
	}

	var out []types.BatchOrderResult = make([]types.BatchOrderResult, 0, len(payload.List))
	var i int
	for i = 0; i < len(payload.List); i++ {
		var row = payload.List[i]
		var info types.OrderInfo = types.OrderInfo{
			OrderID:       row.OrderID,
			ClientOrderID: row.OrderLinkID,
			Symbol:        symbol,
			Status:        types.OrderStatusCancelled,
			RateLimits:    rateLimits,
		}
		t.forgetMappingByClOrdOrOrd(row.OrderLinkID, row.OrderID)
		out = append(out, types.BatchOrderResult{Order: info})
	}
	return out, nil
}

// CancelForgottenOrders cancels every open order whose CreatedAtMs is
// older than maxAge. Returns the list of orders that the SDK attempted
// to cancel. Check IsOK on each result to see which requests succeeded.
func (t *TradingClient) CancelForgottenOrders(ctx context.Context, symbol string, maxAge time.Duration) ([]types.BatchOrderResult, error) {
	if symbol == "" {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CancelForgottenOrders: symbol is empty", nil)
	}
	if maxAge <= 0 {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CancelForgottenOrders: maxAge must be positive", nil)
	}

	var open []types.OrderInfo
	var err error
	open, err = t.c.Account().GetOpenOrders(ctx, symbol)
	if err != nil {
		return nil, err
	}

	var threshold int64 = time.Now().UnixMilli() - maxAge.Milliseconds()
	var reqs []types.CancelOrderRequest
	var i int
	for i = 0; i < len(open); i++ {
		if open[i].CreatedAtMs > 0 && open[i].CreatedAtMs <= threshold {
			reqs = append(reqs, types.CancelOrderRequest{
				Symbol:  symbol,
				OrderID: open[i].OrderID,
			})
		}
	}
	if len(reqs) == 0 {
		return nil, nil
	}
	return t.CancelBatchOrders(ctx, reqs)
}

// ---------------------------------------------------------------------
// Body builders + helpers.
// ---------------------------------------------------------------------

// buildCreateOrderBody validates a CreateOrderRequest and returns the
// JSON body for /v5/order/create. The body INCLUDES the "category" key
// for single-order endpoints; the batch builder strips it on copy.
func (t *TradingClient) buildCreateOrderBody(req types.CreateOrderRequest) (map[string]any, error) {
	if req.Symbol == "" {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CreateOrder: Symbol is empty", nil)
	}
	if req.Side != types.SideTypeBuy && req.Side != types.SideTypeSell {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CreateOrder: Side must be Buy/Sell", nil)
	}
	if req.Quantity.IsZero() || req.Quantity.IsNegative() {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CreateOrder: Quantity must be positive", nil)
	}
	if req.ClientOrderID != "" && !orderLinkIDPattern.MatchString(req.ClientOrderID) {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CreateOrder: invalid ClientOrderID (1..36 chars [A-Za-z0-9_.-])", nil)
	}

	var orderType types.OrderType = resolveOrderType(req)
	var tif types.TimeInForceType = resolveTimeInForce(req)

	if orderType == types.OrderTypeLimit && (req.Price.IsZero() || req.Price.IsNegative()) {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CreateOrder: Price must be positive for limit orders", nil)
	}

	var body map[string]any = make(map[string]any, 12)
	body["category"] = string(types.CategoryLinear)
	body["symbol"] = req.Symbol
	body["side"] = string(req.Side)
	body["orderType"] = string(orderType)
	body["qty"] = req.Quantity.String()
	if orderType == types.OrderTypeLimit {
		body["price"] = req.Price.String()
	}
	if tif != "" {
		body["timeInForce"] = string(tif)
	}
	if req.ClientOrderID != "" {
		body["orderLinkId"] = req.ClientOrderID
	}
	if req.PositionIdx != types.PositionIdxOneWay {
		body["positionIdx"] = int(req.PositionIdx)
	}
	if req.ReduceOnly {
		body["reduceOnly"] = true
	}
	if req.CloseOnTrigger {
		body["closeOnTrigger"] = true
	}
	// rpiTakerAccess is emitted only when true: RPI taker access is a
	// symbol-level permission, absent-key keeps legacy behaviour intact.
	if req.RPITakerAccess {
		body["rpiTakerAccess"] = true
	}
	return body, nil
}

// buildModifyOrderBody — shared body constructor for /v5/order/amend.
func buildModifyOrderBody(req types.ModifyOrderRequest) (map[string]any, error) {
	if req.Symbol == "" {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.ModifyOrder: Symbol is empty", nil)
	}
	if (req.OrderID == "" && req.ClientOrderID == "") || (req.OrderID != "" && req.ClientOrderID != "") {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.ModifyOrder: exactly one of OrderID/ClientOrderID must be set", nil)
	}
	if req.NewQuantity.IsZero() && req.NewPrice.IsZero() {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.ModifyOrder: NewQuantity or NewPrice must be set", nil)
	}
	var body map[string]any = make(map[string]any, 6)
	body["category"] = string(types.CategoryLinear)
	body["symbol"] = req.Symbol
	if req.OrderID != "" {
		body["orderId"] = req.OrderID
	}
	if req.ClientOrderID != "" {
		body["orderLinkId"] = req.ClientOrderID
	}
	if !req.NewQuantity.IsZero() {
		body["qty"] = req.NewQuantity.String()
	}
	if !req.NewPrice.IsZero() {
		body["price"] = req.NewPrice.String()
	}
	return body, nil
}

// buildCancelOrderBody — shared body constructor for /v5/order/cancel.
func buildCancelOrderBody(req types.CancelOrderRequest) (map[string]any, error) {
	if req.Symbol == "" {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CancelOrder: Symbol is empty", nil)
	}
	if (req.OrderID == "" && req.ClientOrderID == "") || (req.OrderID != "" && req.ClientOrderID != "") {
		return nil, bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.CancelOrder: exactly one of OrderID/ClientOrderID must be set", nil)
	}
	var body map[string]any = map[string]any{
		"category": string(types.CategoryLinear),
		"symbol":   req.Symbol,
	}
	if req.OrderID != "" {
		body["orderId"] = req.OrderID
	}
	if req.ClientOrderID != "" {
		body["orderLinkId"] = req.ClientOrderID
	}
	return body, nil
}

// resolveOrderType decides the effective OrderType for a request.
//   - explicit OrderType is honoured.
//   - when OrderType is empty, TIF=PostOnly maps to Limit (Bybit forbids
//     PostOnly on market orders); everything else maps to Limit too.
func resolveOrderType(req types.CreateOrderRequest) types.OrderType {
	if req.OrderType != "" {
		return req.OrderType
	}
	return types.OrderTypeLimit
}

// resolveTimeInForce decides the effective TimeInForce string sent to
// Bybit. PostOnly stays as "PostOnly"; everything else stays verbatim.
// Empty TIF stays empty so Bybit applies its server-side default
// (GTC for Limit, IOC for Market).
func resolveTimeInForce(req types.CreateOrderRequest) types.TimeInForceType {
	return req.TimeInForce
}

// ---------------------------------------------------------------------
// Internal payload structs.
// ---------------------------------------------------------------------

// orderAckPayload — the success-path body of Bybit's
// /v5/order/{create,amend,cancel} (single-order endpoints).
type orderAckPayload struct {
	OrderID     string `json:"orderId"`
	OrderLinkID string `json:"orderLinkId"`
}

// batchListPayload — result.list[] of /v5/order/{create,amend,cancel}-batch
// and /v5/order/cancel-all.
type batchListPayload struct {
	List []batchListEntry `json:"list"`
}

type batchListEntry struct {
	Category    string `json:"category"`
	Symbol      string `json:"symbol"`
	OrderID     string `json:"orderId"`
	OrderLinkID string `json:"orderLinkId"`
	CreateAt    string `json:"createAt"`
}

// batchExtListPayload — retExtInfo.list[] of batch endpoints.
type batchExtListPayload struct {
	List []batchExtListEntry `json:"list"`
}

type batchExtListEntry struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

type batchReplyStatuses struct {
	list    []batchExtListEntry
	missing [MaxBatchSize]bool
}

func (s *batchReplyStatuses) decode(resp rest.Response, count int) error {
	// The codec leaves absent or null integer fields untouched. Seed the
	// existing elements to distinguish an explicit zero without allocating
	// a pointer per row on the normal path.
	var payload batchExtListPayload
	payload.List = make([]batchExtListEntry, count)
	var i int
	for i = range payload.List {
		payload.List[i].Code = math.MinInt
	}
	if err := unmarshalRetExt(resp, &payload); err != nil {
		return err
	}
	s.list = payload.List
	var limit int = min(count, len(s.list))
	for i = 0; i < limit; i++ {
		if s.list[i].Code != math.MinInt {
			continue
		}
		// The seed itself is a valid integer. Only on this uncommon path,
		// decode again with zero defaults. Explicit codes agree in both.
		var check batchExtListPayload
		if err := unmarshalRetExt(resp, &check); err != nil {
			return err
		}
		var j int
		for j = i; j < limit; j++ {
			s.missing[j] = j >= len(check.List) || s.list[j].Code != check.List[j].Code
		}
		// Keep only wire codes in the list used for error aggregation.
		// Missing codes now have their zero default and a separate flag.
		s.list = check.List
		break
	}
	return nil
}

// unmarshalRetExt safely decodes resp.RetExtInfo into dest. Empty / null
// retExtInfo is treated as "no per-row info" — not an error.
func unmarshalRetExt(resp rest.Response, dest any) error {
	if len(resp.RetExtInfo) == 0 {
		return nil
	}
	if string(resp.RetExtInfo) == "null" {
		return nil
	}
	return codec.Unmarshal(resp.RetExtInfo, dest)
}

// placeholderBatchResults pre-allocates a slice of BatchOrderResult with
// the request-side fields filled in. Per-row failures and successful
// rows alike overwrite specific positions in this slice.
func placeholderBatchResults(chunk []types.CreateOrderRequest) []types.BatchOrderResult {
	var out []types.BatchOrderResult = make([]types.BatchOrderResult, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		out[i] = types.BatchOrderResult{
			Order: types.OrderInfo{
				Symbol:        chunk[i].Symbol,
				Side:          chunk[i].Side,
				OrderType:     resolveOrderType(chunk[i]),
				TimeInForce:   resolveTimeInForce(chunk[i]),
				Price:         chunk[i].Price,
				Quantity:      chunk[i].Quantity,
				ClientOrderID: chunk[i].ClientOrderID,
				PositionIdx:   chunk[i].PositionIdx,
				ReduceOnly:    chunk[i].ReduceOnly,
			},
		}
	}
	return out
}

func placeholderBatchModifyResults(chunk []types.ModifyOrderRequest) []types.BatchOrderResult {
	var out []types.BatchOrderResult = make([]types.BatchOrderResult, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		out[i] = types.BatchOrderResult{
			ReplyMissing: true,
			Order: types.OrderInfo{
				Symbol:        chunk[i].Symbol,
				OrderID:       chunk[i].OrderID,
				ClientOrderID: chunk[i].ClientOrderID,
			},
		}
	}
	return out
}

func placeholderBatchCancelResults(chunk []types.CancelOrderRequest) []types.BatchOrderResult {
	var out []types.BatchOrderResult = make([]types.BatchOrderResult, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		out[i] = types.BatchOrderResult{
			ReplyMissing: true,
			Order: types.OrderInfo{
				Symbol:        chunk[i].Symbol,
				OrderID:       chunk[i].OrderID,
				ClientOrderID: chunk[i].ClientOrderID,
			},
		}
	}
	return out
}

// annotateBatchResults attaches local-validation errors and rate-limit
// headers to the placeholder results when the batch never reached Bybit.
func annotateBatchResults(out []types.BatchOrderResult, _ []error, _ []types.CreateOrderRequest, rateLimits map[string]string) {
	if rateLimits == nil {
		return
	}
	var i int
	for i = 0; i < len(out); i++ {
		out[i].Order.RateLimits = rateLimits
	}
}

func uniqSortedSymbolsCreate(chunk []types.CreateOrderRequest) []string {
	if len(chunk) == 0 {
		return nil
	}
	var set map[string]struct{} = make(map[string]struct{}, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		if chunk[i].Symbol == "" {
			continue
		}
		set[chunk[i].Symbol] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	var out []string = make([]string, 0, len(set))
	var s string
	for s = range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func uniqSortedSymbolsModify(chunk []types.ModifyOrderRequest) []string {
	if len(chunk) == 0 {
		return nil
	}
	var set map[string]struct{} = make(map[string]struct{}, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		if chunk[i].Symbol == "" {
			continue
		}
		set[chunk[i].Symbol] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	var out []string = make([]string, 0, len(set))
	var s string
	for s = range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func uniqSortedSymbolsCancel(chunk []types.CancelOrderRequest) []string {
	if len(chunk) == 0 {
		return nil
	}
	var set map[string]struct{} = make(map[string]struct{}, len(chunk))
	var i int
	for i = 0; i < len(chunk); i++ {
		if chunk[i].Symbol == "" {
			continue
		}
		set[chunk[i].Symbol] = struct{}{}
	}
	if len(set) == 0 {
		return nil
	}
	var out []string = make([]string, 0, len(set))
	var s string
	for s = range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------
// ID mapping helpers.
// ---------------------------------------------------------------------

func (t *TradingClient) rememberMapping(clOrdID, ordID string, createdAtMs int64) {
	if clOrdID == "" || ordID == "" {
		return
	}
	t.mu.Lock()
	t.clOrdToOrd[clOrdID] = ordID
	t.ordToClOrd[ordID] = clOrdID
	t.createdAtMs[clOrdID] = createdAtMs
	t.mu.Unlock()
}

func (t *TradingClient) forgetMappingByClOrdOrOrd(clOrdID, ordID string) {
	if clOrdID == "" && ordID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.forgetMappingLocked(clOrdID, ordID)
}

func (t *TradingClient) resolveMappingLocked(clOrdID, ordID string) (string, string) {
	if clOrdID == "" {
		clOrdID = t.ordToClOrd[ordID]
	}
	if ordID == "" {
		ordID = t.clOrdToOrd[clOrdID]
	}
	return clOrdID, ordID
}

func (t *TradingClient) forgetMappingLocked(clOrdID, ordID string) (string, string) {
	clOrdID, ordID = t.resolveMappingLocked(clOrdID, ordID)
	delete(t.clOrdToOrd, clOrdID)
	delete(t.ordToClOrd, ordID)
	delete(t.createdAtMs, clOrdID)
	return clOrdID, ordID
}

func (t *TradingClient) matchesMappingLocked(clOrdID, ordID string, batch *batchReplyState) bool {
	clOrdID, ordID = t.resolveMappingLocked(clOrdID, ordID)
	if clOrdID == "" || ordID == "" {
		return true
	}
	return matchesIDPair(clOrdID, ordID, t.clOrdToOrd, t.ordToClOrd) &&
		(batch.cancelledByClient == nil || matchesIDPair(clOrdID, ordID, batch.cancelledByClient, batch.cancelledByOrder))
}

func matchesIDPair(clOrdID, ordID string, byClient, byOrder map[string]string) bool {
	var knownOrder string = byClient[clOrdID]
	var knownClient string = byOrder[ordID]
	return (knownOrder == "" || knownOrder == ordID) && (knownClient == "" || knownClient == clOrdID)
}

// OrderIDByClientID returns the exchange OrderID for a known
// orderLinkId. Reports false if the SDK has not seen the mapping.
func (t *TradingClient) OrderIDByClientID(clOrdID string) (string, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var v string
	var ok bool
	v, ok = t.clOrdToOrd[clOrdID]
	return v, ok
}

// ClientIDByOrderID returns the orderLinkId for a known exchange OrderID.
func (t *TradingClient) ClientIDByOrderID(ordID string) (string, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var v string
	var ok bool
	v, ok = t.ordToClOrd[ordID]
	return v, ok
}

// SyncOrderMappings reconciles the in-process ID map with the open
// orders Bybit reports. Stale entries (orders no longer live) are
// dropped from the map; new entries are added.
func (t *TradingClient) SyncOrderMappings(ctx context.Context, symbol string) error {
	if symbol == "" {
		return bybit.NewError(bybit.ErrorKindInvalidRequest, "", "trading.SyncOrderMappings: symbol is empty", nil)
	}
	var open []types.OrderInfo
	var err error
	open, err = t.c.Account().GetOpenOrders(ctx, symbol)
	if err != nil {
		return err
	}
	var seen map[string]struct{} = make(map[string]struct{}, len(open))
	var i int
	for i = 0; i < len(open); i++ {
		if open[i].ClientOrderID != "" && open[i].OrderID != "" {
			t.rememberMapping(open[i].ClientOrderID, open[i].OrderID, open[i].CreatedAtMs)
			seen[open[i].ClientOrderID] = struct{}{}
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var clOrdID, ordID string
	for clOrdID, ordID = range t.clOrdToOrd {
		if _, ok := seen[clOrdID]; !ok {
			delete(t.clOrdToOrd, clOrdID)
			delete(t.ordToClOrd, ordID)
			delete(t.createdAtMs, clOrdID)
		}
	}
	return nil
}

// ensureSigned surfaces a clear typed error when the SDK is configured
// without API credentials.
func (t *TradingClient) ensureSigned() error {
	if !t.c.signerEnabled() {
		return bybit.NewError(bybit.ErrorKindAuth, "", "trading: APIKey/SecretKey not configured", nil)
	}
	return nil
}

// _ — keep ensureSigned referenced; M3 wires it into every private
// endpoint pre-check.
var _ = (*TradingClient).ensureSigned
