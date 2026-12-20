package service

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// lookupRefundReplay validates persisted refund details before acknowledging a retry.
func lookupRefundReplay(ctx context.Context, tx *sqlx.Tx, storeID, paymentID uuid.UUID, in RefundPaymentInput, reason string) (int64, bool, error) {
	var prior struct {
		ID        uuid.UUID `db:"id"`
		PaymentID uuid.UUID `db:"payment_id"`
		Amount    int64     `db:"amount"`
		Method    string    `db:"method"`
		Reason    string    `db:"reason"`
	}
	err := tx.GetContext(ctx, &prior, `SELECT id, payment_id, amount, method, reason FROM payment_refunds
		WHERE store_id = $1 AND idempotency_key = $2`, storeID, in.IdempotencyKey)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if prior.PaymentID != paymentID || prior.Method != in.RefundMethod || prior.Reason != reason {
		return 0, false, ErrIdempotencyConflict
	}
	var persisted []struct {
		ID       uuid.UUID `db:"order_item_id"`
		Quantity int       `db:"quantity"`
	}
	if err := tx.SelectContext(ctx, &persisted, `SELECT order_item_id, quantity FROM payment_refund_lines
		WHERE store_id = $1 AND refund_id = $2`, storeID, prior.ID); err != nil {
		return 0, false, err
	}
	if len(persisted) != len(in.Lines) {
		return 0, false, ErrIdempotencyConflict
	}
	quantities := make(map[uuid.UUID]int, len(in.Lines))
	for _, line := range in.Lines {
		quantities[line.OrderItemID] = line.Quantity
	}
	for _, line := range persisted {
		if quantities[line.ID] != line.Quantity {
			return 0, false, ErrIdempotencyConflict
		}
	}
	return prior.Amount, true, nil
}
