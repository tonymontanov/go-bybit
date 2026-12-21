/*
FILE: linears/types/batch-result.go

DESCRIPTION:
Bybit V5 batch endpoints (POST /v5/order/{create,amend,cancel}-batch)
return per-request status under TWO keys: result.list[i] holds the
"happy-path" identifiers (orderId, orderLinkId, ...), and
retExtInfo.list[i] holds the per-request {code, msg} pair. Even when the
top-level retCode is 0, individual rows can be rejected.

BatchOrderResult flattens these two slices into a single shape that the
caller can iterate over directly. Use IsOK to check for success.
*/

package types

// BatchOrderResult — result of a single sub-request inside a batch call.
type BatchOrderResult struct {
	// Order may contain request identifiers even without a reply.
	Order OrderInfo
	// Code is the Bybit retCode for this sub-request. It stays zero
	// when there is no reliable reply.
	Code int
	// Message is the Bybit retMsg for this sub-request.
	Message string
	// ReplyMissing is true when ModifyBatchOrders or CancelBatchOrders
	// could not establish a per-order outcome. Inspect the batch error
	// before deciding whether to retry. An explicit rejection is a reply.
	ReplyMissing bool `json:",omitempty"`
}

// IsOK reports whether the sub-request completed successfully.
func (b BatchOrderResult) IsOK() bool {
	return !b.ReplyMissing && b.Code == 0
}
