/*
FILE: linears/trading_test.go

DESCRIPTION:
Exercise linear batch replies through the public trading methods with
in-memory V5 responses. No HTTP server or credentials are required.
*/

package linears

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"

	bybit "github.com/tonymontanov/go-bybit/v2"
	"github.com/tonymontanov/go-bybit/v2/internal/rest"
	"github.com/tonymontanov/go-bybit/v2/linears/types"
)

type batchReplyStub struct {
	*Client
	reply rest.Response
	next  []rest.Response
	err   error
	calls int
	opts  rest.Options
}

func (s *batchReplyStub) rest() restDoer { return s }

func (s *batchReplyStub) Do(_ context.Context, opts rest.Options) (rest.Response, map[string]string, error) {
	s.calls++
	s.opts = opts
	var reply rest.Response = s.reply
	if len(s.next) > 0 {
		s.reply = s.next[0]
		s.next = s.next[1:]
	}
	return reply, nil, s.err
}

func batchReply(ids, codes string) rest.Response {
	return rest.Response{
		Result:     []byte(`{"list":[` + ids + `]}`),
		RetExtInfo: []byte(`{"list":[` + codes + `]}`),
		Time:       1,
	}
}

const (
	resultA    = `{"orderId":"11","orderLinkId":"A","symbol":"BTCUSDT"}`
	resultB    = `{"orderId":"22","orderLinkId":"B","symbol":"BTCUSDT"}`
	rowOK      = `{"code":0,"msg":"OK"}`
	rowGone    = `{"code":110001,"msg":"order does not exist"}`
	rowLimited = `{"code":10006,"msg":"Too many visits"}`
)

func checkBatchMapping(t *testing.T, trader *TradingClient, clientID, orderID string, want bool) {
	t.Helper()
	var forward, found = trader.OrderIDByClientID(clientID)
	var reverse, linked = trader.ClientIDByOrderID(orderID)
	var _, dated = trader.createdAtMs[clientID]
	if found != want || linked != want || dated != want || (want && (forward != orderID || reverse != clientID)) {
		t.Errorf("mapping %s <-> %s: got %q / %q, dated=%t, want present=%t", clientID, orderID, forward, reverse, dated, want)
	}
}

// Existing callers treat a nonzero row code as a venue response.
func unansweredBatchRow(row types.BatchOrderResult) bool {
	return row.ReplyMissing && !row.IsOK() && row.Code == 0 && row.Message == "" &&
		row.Order.UpdatedAtMs == 0 && row.Order.Status == "" && row.Order.RejectReason == "" &&
		row.Order.Price.IsZero() && row.Order.Quantity.IsZero() && row.Order.LeavesQty.IsZero()
}

func submitClientBatch(ctx context.Context, trader *TradingClient, operation string, clientIDs ...string) ([]types.BatchOrderResult, error) {
	var i int
	if operation == "Cancel" {
		var reqs []types.CancelOrderRequest = make([]types.CancelOrderRequest, len(clientIDs))
		for i = range clientIDs {
			reqs[i] = types.CancelOrderRequest{Symbol: "BTCUSDT", ClientOrderID: clientIDs[i]}
		}
		return trader.CancelBatchOrders(ctx, reqs)
	}
	var reqs []types.ModifyOrderRequest = make([]types.ModifyOrderRequest, len(clientIDs))
	for i = range clientIDs {
		reqs[i] = types.ModifyOrderRequest{Symbol: "BTCUSDT", ClientOrderID: clientIDs[i], NewPrice: dq("105"), NewQuantity: dq("1")}
	}
	return trader.ModifyBatchOrders(ctx, reqs)
}

func TestBatchReplyAlignment(t *testing.T) {
	var operation string
	for _, operation = range []string{"Modify", "Cancel"} {
		var cancel bool = operation == "Cancel"
		var path string = "/v5/order/amend-batch"
		var first string = rowGone
		if cancel {
			path = "/v5/order/cancel-batch"
			first = rowOK
		}
		type testCase struct {
			name, ids, codes     string
			answeredA, answeredB bool
		}
		var tc testCase
		for _, tc = range []testCase{
			{"full", resultA + "," + resultB, first + "," + rowOK, true, true},
			{"missing_result", resultA, first + "," + rowOK, true, false},
			{"missing_code_row", resultA + "," + resultB, first, false, false},
			{"missing_both", resultA, first, false, false},
			{"empty_result", resultA + ",{}", first + "," + rowOK, true, false},
			{"missing_code", resultA + "," + resultB, first + `,{"msg":"OK"}`, true, false},
			{"null_code", resultA + "," + resultB, first + `,{"code":null}`, true, false},
			{"null_row", resultA + "," + resultB, first + ",null", true, false},
			{"wrong_id", resultA + "," + resultA, first + "," + rowOK, true, false},
			{"wrong_order", resultA + `,{"orderId":"33","orderLinkId":"B"}`, first + "," + rowOK, true, false},
			{"wrong_symbol", resultA + `,{"orderLinkId":"B","symbol":"ETHUSDT"}`, first + "," + rowOK, true, false},
			{"wrong_category", resultA + `,{"orderLinkId":"B","category":"spot"}`, first + "," + rowOK, true, false},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				var stub *batchReplyStub = &batchReplyStub{reply: batchReply(tc.ids, tc.codes)}
				var trader *TradingClient = newTradingClient(stub)
				trader.rememberMapping("A", "11", 1)
				trader.rememberMapping("B", "22", 1)

				var rows, err = submitClientBatch(t.Context(), trader, operation, "A", "B")
				if stub.calls != 1 || stub.opts.Path != path || stub.opts.Meta.OrderCount != 2 || len(rows) != 2 {
					t.Fatalf("calls=%d path=%s sent=%d rows=%d", stub.calls, stub.opts.Path, stub.opts.Meta.OrderCount, len(rows))
				}
				var a, b = rows[0], rows[1]
				if !tc.answeredA {
					if !unansweredBatchRow(a) || a.Order.ClientOrderID != "A" || a.Order.OrderID != "" {
						t.Errorf("ambiguous code assigned to A: %+v", a)
					}
					if !cancel {
						var unassigned *bybit.Error
						if !errors.As(err, &unassigned) || unassigned.BybitCode != "110001" {
							t.Errorf("lost unassigned rejection: %v", err)
						}
					}
				} else if a.ReplyMissing || a.Order.OrderID != "11" || a.Order.ClientOrderID != "A" {
					t.Errorf("wrong first row: %+v", a)
				} else if cancel {
					if !a.IsOK() || a.Order.Status != types.OrderStatusCancelled || (err == nil) != tc.answeredB {
						t.Errorf("unexpected cancel A or batch error: %+v, %v", a, err)
					}
				} else {
					var rejection *bybit.Error
					if a.IsOK() || a.Code != 110001 || a.Message != "order does not exist" || a.Order.RejectReason != a.Message ||
						!errors.As(err, &rejection) || rejection.BybitCode != "110001" {
						t.Errorf("lost rejection A: %+v, %v", a, err)
					}
				}
				checkBatchMapping(t, trader, "A", "11", !cancel || !tc.answeredA)
				checkBatchMapping(t, trader, "B", "22", !cancel || !tc.answeredB)
				if !tc.answeredB {
					if !unansweredBatchRow(b) || b.Order.ClientOrderID != "B" || b.Order.OrderID != "" ||
						!errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) {
						t.Errorf("unconfirmed B: %+v, err=%v", b, err)
					}
					return
				}
				if b.ReplyMissing || !b.IsOK() || b.Message != "OK" || b.Order.OrderID != "22" || b.Order.ClientOrderID != "B" {
					t.Fatalf("lost success B: %+v", b)
				}
				if cancel {
					if b.Order.Status != types.OrderStatusCancelled {
						t.Errorf("cancel B: %+v", b)
					}
				} else if b.Order.UpdatedAtMs == 0 || !b.Order.Price.Equal(dq("105")) || !b.Order.LeavesQty.Equal(dq("1")) {
					t.Errorf("amend B: %+v", b)
				}
			})
		}
	}
}

func TestBatchCancelAmbiguousReplies(t *testing.T) {
	const resultC = `{"orderId":"33","orderLinkId":"C"}`
	type testCase struct {
		name, ids, codes string
		thirdOK          bool
	}
	var tc testCase
	for _, tc = range []testCase{
		// With no ID in the codes array, the second code could belong to C.
		{"missing_middle_code", resultA + "," + resultB + "," + resultC, rowGone + "," + rowOK, false},
		{"different_gaps", resultA + "," + resultB, rowGone + "," + rowOK, false},
		{"conflicting_pair", resultA + `,{"orderId":"11","orderLinkId":"B"},` + resultC, rowOK + "," + rowOK + "," + rowOK, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stub *batchReplyStub = &batchReplyStub{reply: batchReply(tc.ids, tc.codes)}
			var trader *TradingClient = newTradingClient(stub)
			trader.rememberMapping("A", "11", 1)
			trader.rememberMapping("C", "33", 1)
			var rows, err = trader.CancelBatchOrders(t.Context(), []types.CancelOrderRequest{
				{Symbol: "BTCUSDT", ClientOrderID: "A"},
				{Symbol: "BTCUSDT", ClientOrderID: "B"},
				{Symbol: "BTCUSDT", ClientOrderID: "C"},
			})
			if len(rows) != 3 || !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) ||
				!unansweredBatchRow(rows[0]) || !unansweredBatchRow(rows[1]) || rows[2].IsOK() != tc.thirdOK {
				t.Fatalf("ambiguous response: %+v, err=%v", rows, err)
			}
			checkBatchMapping(t, trader, "A", "11", true)
			checkBatchMapping(t, trader, "C", "33", !tc.thirdOK)
		})
	}
}

func TestBatchCancelChecksMappingsBeforeRemoval(t *testing.T) {
	const ids = `{"orderId":"11"},{"orderId":"11","orderLinkId":"B"}`
	var stub *batchReplyStub = &batchReplyStub{reply: batchReply(ids, rowOK+","+rowOK)}
	var trader *TradingClient = newTradingClient(stub)
	trader.rememberMapping("A", "11", 1)
	var rows, err = trader.CancelBatchOrders(t.Context(), []types.CancelOrderRequest{
		{Symbol: "BTCUSDT", OrderID: "11"},
		{Symbol: "BTCUSDT", ClientOrderID: "B"},
	})
	if !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) || len(rows) != 2 ||
		!rows[0].IsOK() || !unansweredBatchRow(rows[1]) {
		t.Fatalf("conflicting order ID: %+v, err=%v", rows, err)
	}
	checkBatchMapping(t, trader, "A", "11", false)
}

func TestBatchCancelMappingsAcrossChunks(t *testing.T) {
	type testCase struct {
		name               string
		first, later       types.CancelOrderRequest
		firstIDs, laterIDs string
		cached             bool
	}
	var tc testCase
	for _, tc = range []testCase{
		{
			"order_id",
			types.CancelOrderRequest{Symbol: "BTCUSDT", OrderID: "11"},
			types.CancelOrderRequest{Symbol: "BTCUSDT", ClientOrderID: "B"},
			`{"orderId":"11"}`, `{"orderId":"11","orderLinkId":"B"}`, true,
		},
		{
			"client_id",
			types.CancelOrderRequest{Symbol: "BTCUSDT", ClientOrderID: "A"},
			types.CancelOrderRequest{Symbol: "BTCUSDT", OrderID: "22"},
			`{"orderLinkId":"A"}`, `{"orderId":"22","orderLinkId":"A"}`, true,
		},
		{
			"pair_from_reply",
			types.CancelOrderRequest{Symbol: "BTCUSDT", OrderID: "11"},
			types.CancelOrderRequest{Symbol: "BTCUSDT", ClientOrderID: "B"},
			resultA, `{"orderId":"11","orderLinkId":"B"}`, false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reqs []types.CancelOrderRequest = make([]types.CancelOrderRequest, MaxBatchSize+2)
			var ids []string = make([]string, MaxBatchSize)
			reqs[0], ids[0] = tc.first, tc.firstIDs
			var i int
			for i = 1; i < MaxBatchSize; i++ {
				var id string = strconv.Itoa(100 + i)
				reqs[i] = types.CancelOrderRequest{Symbol: "BTCUSDT", OrderID: id}
				ids[i] = `{"orderId":"` + id + `"}`
			}
			reqs[MaxBatchSize] = tc.later
			reqs[MaxBatchSize+1] = types.CancelOrderRequest{Symbol: "BTCUSDT", ClientOrderID: "C"}
			var stub *batchReplyStub = &batchReplyStub{
				reply: batchReply(strings.Join(ids, ","), strings.Repeat(rowOK+",", MaxBatchSize-1)+rowOK),
				next:  []rest.Response{batchReply(tc.laterIDs+`,{"orderId":"33","orderLinkId":"C"}`, rowOK+","+rowOK)},
			}
			var trader *TradingClient = newTradingClient(stub)
			if tc.cached {
				trader.rememberMapping("A", "11", 1)
			}
			trader.rememberMapping("C", "33", 1)
			var rows, err = trader.CancelBatchOrders(t.Context(), reqs)
			if stub.calls != 2 || len(rows) != len(reqs) {
				t.Fatalf("calls=%d rows=%d", stub.calls, len(rows))
			}
			var later types.BatchOrderResult = rows[MaxBatchSize]
			if !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) || !unansweredBatchRow(later) ||
				later.Order.ClientOrderID != tc.later.ClientOrderID || later.Order.OrderID != tc.later.OrderID {
				t.Errorf("conflicting cancellation: %+v, err=%v", later, err)
			}
			for i = range rows {
				if i != MaxBatchSize && (!rows[i].IsOK() || rows[i].Order.Status != types.OrderStatusCancelled) {
					t.Errorf("lost cancellation at %d: %+v", i, rows[i])
				}
			}
			checkBatchMapping(t, trader, "A", "11", false)
			checkBatchMapping(t, trader, "C", "33", false)
		})
	}
}

func TestBatchExtraStatuses(t *testing.T) {
	type testCase struct {
		name, codes string
		wantGone    bool
	}
	var operation string
	for _, operation = range []string{"Modify", "Cancel"} {
		var tc testCase
		for _, tc = range []testCase{
			{"trailing_limit", rowOK + "," + rowLimited, false},
			{"leading_limit", rowLimited + "," + rowOK, false},
			{"multiple_errors", "{},null," + strings.Repeat(rowOK+",", MaxBatchSize) + rowLimited + "," + rowGone, true},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				var stub *batchReplyStub = &batchReplyStub{reply: batchReply(resultA, tc.codes)}
				var trader *TradingClient = newTradingClient(stub)
				trader.rememberMapping("A", "11", 1)
				var rows, err = submitClientBatch(t.Context(), trader, operation, "A")
				var first *bybit.Error
				if len(rows) != 1 || !unansweredBatchRow(rows[0]) || rows[0].Order.ClientOrderID != "A" || rows[0].Order.OrderID != "" ||
					!errors.As(err, &first) || first.BybitCode != "10006" || !bybit.IsRateLimit(err) ||
					!errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) ||
					errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindInvalidRequest}) != tc.wantGone {
					t.Fatalf("unexpected rows or unassigned errors: %+v, err=%v", rows, err)
				}
				checkBatchMapping(t, trader, "A", "11", true)
			})
		}
	}
}

func TestBatchModifyChunkErrors(t *testing.T) {
	var stub *batchReplyStub = &batchReplyStub{
		reply: batchReply("", ""),
		next:  []rest.Response{batchReply(resultB, rowGone)},
	}
	var trader *TradingClient = newTradingClient(stub)
	var reqs []types.ModifyOrderRequest = make([]types.ModifyOrderRequest, MaxBatchSize+1)
	var i int
	for i = range reqs {
		reqs[i] = types.ModifyOrderRequest{Symbol: "BTCUSDT", ClientOrderID: fmt.Sprintf("A%d", i), NewPrice: dq("105")}
	}
	reqs[MaxBatchSize].ClientOrderID = "B"
	var rows, err = trader.ModifyBatchOrders(t.Context(), reqs)
	var rejection *bybit.Error
	if stub.calls != 2 || len(rows) != len(reqs) || !unansweredBatchRow(rows[0]) || rows[MaxBatchSize].Code != 110001 ||
		!errors.As(err, &rejection) || rejection.BybitCode != "110001" || !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) {
		t.Fatalf("missing rejection or unknown outcome across chunks: %v", err)
	}
}

func TestBatchCancelOrderIDs(t *testing.T) {
	const ids = `{"orderId":"11","orderLinkId":"B"},{},{"orderId":"33"}`
	var stub *batchReplyStub = &batchReplyStub{reply: batchReply(ids, rowOK+","+rowGone+","+rowOK)}
	var trader *TradingClient = newTradingClient(stub)
	trader.rememberMapping("A", "11", 1)
	trader.rememberMapping("B", "22", 1)
	trader.rememberMapping("C", "33", 1)

	var rows, err = trader.CancelBatchOrders(t.Context(), []types.CancelOrderRequest{
		{Symbol: "BTCUSDT", OrderID: "11"},
		{Symbol: "BTCUSDT", OrderID: "22"},
		{Symbol: "BTCUSDT", OrderID: "33"},
	})
	var rejection *bybit.Error
	if !errors.As(err, &rejection) || rejection.BybitCode != "110001" || !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) {
		t.Fatalf("expected rejection and unknown outcome, got %v", err)
	}
	if len(rows) != 3 || !unansweredBatchRow(rows[0]) || rows[1].ReplyMissing ||
		rows[1].Code != 110001 || rows[1].Order.Status != "" || rows[1].Order.RejectReason != "order does not exist" ||
		!rows[2].IsOK() || rows[2].Order.Status != types.OrderStatusCancelled {
		t.Fatalf("unexpected cancel rows: %+v", rows)
	}
	checkBatchMapping(t, trader, "A", "11", true)
	checkBatchMapping(t, trader, "B", "22", true)
	checkBatchMapping(t, trader, "C", "33", false)
}

func TestBatchModifyFilteredInput(t *testing.T) {
	var stub *batchReplyStub = &batchReplyStub{reply: batchReply(resultB, rowOK)}
	var trader *TradingClient = newTradingClient(stub)
	var rows, err = trader.ModifyBatchOrders(t.Context(), []types.ModifyOrderRequest{
		{Symbol: "BTCUSDT", OrderID: "11"},
		{Symbol: "BTCUSDT", OrderID: "22", NewPrice: dq("105")},
	})
	if !bybit.IsInvalidRequest(err) || stub.opts.Meta.OrderCount != 1 || len(rows) != 2 ||
		!unansweredBatchRow(rows[0]) || !rows[1].IsOK() || rows[1].Order.OrderID != "22" ||
		rows[1].Order.UpdatedAtMs == 0 || !rows[1].Order.Price.Equal(dq("105")) {
		t.Fatalf("filtered input: %+v, err=%v", rows, err)
	}
}

func TestBatchCancelRequestFailure(t *testing.T) {
	var stub *batchReplyStub = &batchReplyStub{err: bybit.NewError(bybit.ErrorKindNetwork, "", "timeout", nil)}
	var trader *TradingClient = newTradingClient(stub)
	trader.rememberMapping("A", "11", 1)
	var rows, err = trader.CancelBatchOrders(t.Context(), []types.CancelOrderRequest{{Symbol: "BTCUSDT", OrderID: "11"}})
	if !errors.Is(err, stub.err) || len(rows) != 1 || !unansweredBatchRow(rows[0]) {
		t.Fatalf("request failure: %+v, err=%v", rows, err)
	}
	checkBatchMapping(t, trader, "A", "11", true)
}

func TestBatchHTTPFailure(t *testing.T) {
	type testCase struct {
		name       string
		httpStatus int
		kind       bybit.ErrorKind
	}
	var tc testCase
	for _, tc = range []testCase{
		{"Modify", 502, bybit.ErrorKindNetwork},
		{"Cancel", 429, bybit.ErrorKindRateLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requestErr *bybit.Error = &bybit.Error{Kind: bybit.MapHTTPStatus(tc.httpStatus), HTTPStatus: tc.httpStatus}
			var stub *batchReplyStub = &batchReplyStub{err: requestErr}
			var trader *TradingClient = newTradingClient(stub)
			trader.rememberMapping("A", "11", 1)
			var rows []types.BatchOrderResult
			var err error
			if tc.name == "Modify" {
				rows, err = trader.ModifyBatchOrders(t.Context(), []types.ModifyOrderRequest{
					{Symbol: "BTCUSDT", OrderID: "11", NewPrice: dq("105")},
				})
			} else {
				rows, err = trader.CancelBatchOrders(t.Context(), []types.CancelOrderRequest{
					{Symbol: "BTCUSDT", OrderID: "11"},
				})
			}
			var got *bybit.Error
			if !errors.As(err, &got) || got != requestErr || got.Kind != tc.kind || got.HTTPStatus != tc.httpStatus ||
				stub.calls != 1 || len(rows) != 1 {
				t.Fatalf("HTTP %d: calls=%d rows=%d err=%v", tc.httpStatus, stub.calls, len(rows), err)
			}
			var row types.BatchOrderResult = rows[0]
			if !unansweredBatchRow(row) || row.Order.OrderID != "11" {
				t.Errorf("HTTP %d produced a row response: %+v", tc.httpStatus, row)
			}
			checkBatchMapping(t, trader, "A", "11", true)
		})
	}
}

func TestBatchRejectionWithoutIDs(t *testing.T) {
	var operation string
	for _, operation = range []string{"Modify", "Cancel"} {
		var ids string
		for _, ids = range []string{"", "{}"} {
			t.Run(operation+"/["+ids+"]", func(t *testing.T) {
				var stub *batchReplyStub = &batchReplyStub{reply: batchReply(ids, rowLimited)}
				var trader *TradingClient = newTradingClient(stub)
				trader.rememberMapping("A", "11", 1)
				var rows, err = submitClientBatch(t.Context(), trader, operation, "A")
				var rejection *bybit.Error
				if len(rows) != 1 || !errors.As(err, &rejection) || rejection.BybitCode != "10006" || !bybit.IsRateLimit(err) {
					t.Fatalf("missing rate limit error: rows=%d err=%v", len(rows), err)
				}
				var row types.BatchOrderResult = rows[0]
				if row.ReplyMissing || row.Code != 10006 || row.Message != "Too many visits" || row.Order.RejectReason != row.Message ||
					row.Order.ClientOrderID != "A" || row.Order.OrderID != "" ||
					row.IsOK() || row.Order.Status != "" || row.Order.UpdatedAtMs != 0 || errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) {
					t.Errorf("lost row rejection: %+v, err=%v", row, err)
				}
				checkBatchMapping(t, trader, "A", "11", true)
			})
		}
	}
}

func TestBatchCancelShortResultsAfterValidation(t *testing.T) {
	var stub *batchReplyStub = &batchReplyStub{reply: batchReply(resultA, rowOK+","+rowLimited+","+rowOK)}
	var trader *TradingClient = newTradingClient(stub)
	trader.rememberMapping("A", "11", 1)
	trader.rememberMapping("B", "22", 1)
	trader.rememberMapping("C", "33", 1)
	var rows, err = trader.CancelBatchOrders(t.Context(), []types.CancelOrderRequest{
		{Symbol: "BTCUSDT", OrderID: "11"},
		{Symbol: "BTCUSDT"}, // filtered before submission
		{Symbol: "BTCUSDT", OrderID: "22"},
		{Symbol: "BTCUSDT", OrderID: "33"},
	})
	if len(rows) != 4 || stub.opts.Meta.OrderCount != 3 || !bybit.IsInvalidRequest(err) ||
		!errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindRateLimit}) || !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) {
		t.Fatalf("unexpected batch errors: rows=%d err=%v", len(rows), err)
	}
	if !rows[0].IsOK() || rows[0].Order.Status != types.OrderStatusCancelled || !unansweredBatchRow(rows[1]) ||
		rows[2].ReplyMissing || rows[2].Code != 10006 || rows[2].Order.OrderID != "22" || rows[2].Order.Status != "" ||
		!unansweredBatchRow(rows[3]) || rows[3].Order.OrderID != "33" {
		t.Fatalf("misaligned responses: %+v", rows)
	}
	checkBatchMapping(t, trader, "A", "11", false)
	checkBatchMapping(t, trader, "B", "22", true)
	checkBatchMapping(t, trader, "C", "33", true)
}

func TestBatchRejectionBeforeShiftedResult(t *testing.T) {
	var operation string
	for _, operation = range []string{"Modify", "Cancel"} {
		var tc struct{ name, ids string }
		for _, tc = range []struct{ name, ids string }{
			{"missing_first", resultB},
			{"extra_result", resultA + "," + resultB + "," + resultA},
		} {
			t.Run(operation+"/"+tc.name, func(t *testing.T) {
				var stub *batchReplyStub = &batchReplyStub{reply: batchReply(tc.ids, rowLimited+","+rowOK)}
				var trader *TradingClient = newTradingClient(stub)
				trader.rememberMapping("A", "11", 1)
				trader.rememberMapping("B", "22", 1)
				var rows, err = submitClientBatch(t.Context(), trader, operation, "A", "B")
				if len(rows) != 2 || !bybit.IsRateLimit(err) || !errors.Is(err, &bybit.Error{Kind: bybit.ErrorKindUnknown}) ||
					rows[0].ReplyMissing || rows[0].Code != 10006 || rows[0].Order.ClientOrderID != "A" || rows[0].Order.OrderID != "" ||
					!unansweredBatchRow(rows[1]) || rows[1].Order.ClientOrderID != "B" {
					t.Fatalf("shifted IDs: %+v, err=%v", rows, err)
				}
				checkBatchMapping(t, trader, "A", "11", true)
				checkBatchMapping(t, trader, "B", "22", true)
			})
		}
	}
}

func TestBatchExplicitCodeAndMissingCode(t *testing.T) {
	// No integer value is reserved for an absent wire field.
	var code string = strconv.Itoa(math.MinInt)
	var stub *batchReplyStub = &batchReplyStub{reply: batchReply("", `{"code":`+code+`},{},{"code":null}`)}
	var trader *TradingClient = newTradingClient(stub)
	var rows, err = submitClientBatch(t.Context(), trader, "Modify", "A", "B", "C")
	var rejection *bybit.Error
	if !errors.As(err, &rejection) || rejection.BybitCode != code || len(rows) != 3 ||
		rows[0].ReplyMissing || rows[0].Code != math.MinInt || !unansweredBatchRow(rows[1]) || !unansweredBatchRow(rows[2]) {
		t.Fatalf("explicit and missing codes: %+v, err=%v", rows, err)
	}
}

// BenchmarkBatchReplyAlignment measures request preparation, decoding,
// alignment and cache updates for a complete in-memory response.
func BenchmarkBatchReplyAlignment(b *testing.B) {
	var size int
	for _, size = range []int{2, MaxBatchSize} {
		var modify []types.ModifyOrderRequest
		var cancel []types.CancelOrderRequest
		var ids, codes []string
		var i int
		for i = 0; i < size; i++ {
			var id string = fmt.Sprintf("%d", i+1)
			modify = append(modify, types.ModifyOrderRequest{Symbol: "BTCUSDT", OrderID: id, NewPrice: dq("105")})
			cancel = append(cancel, types.CancelOrderRequest{Symbol: "BTCUSDT", OrderID: id})
			ids = append(ids, fmt.Sprintf(`{"orderId":"%s","orderLinkId":"L%s","symbol":"BTCUSDT"}`, id, id))
			codes = append(codes, rowOK)
		}
		var reply rest.Response = batchReply(strings.Join(ids, ","), strings.Join(codes, ","))
		b.Run(fmt.Sprintf("Modify/%d", size), func(b *testing.B) {
			var trader *TradingClient = newTradingClient(&batchReplyStub{reply: reply})
			for b.Loop() {
				var rows, err = trader.ModifyBatchOrders(b.Context(), modify)
				if err != nil || len(rows) != size || !rows[size-1].IsOK() {
					b.Fatal("unexpected modify result", err)
				}
			}
		})
		b.Run(fmt.Sprintf("Cancel/%d", size), func(b *testing.B) {
			var trader *TradingClient = newTradingClient(&batchReplyStub{reply: reply})
			for b.Loop() {
				var rows, err = trader.CancelBatchOrders(b.Context(), cancel)
				if err != nil || len(rows) != size || !rows[size-1].IsOK() {
					b.Fatal("unexpected cancel result", err)
				}
			}
		})
	}
}
