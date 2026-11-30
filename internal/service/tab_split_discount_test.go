package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
)

func TestAllocateSplits_DiscountedOrderEqualAndByItem(t *testing.T) {
	now := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	storeID := uuid.New()
	orderID := uuid.New()
	itemA := domain.OrderItem{ID: uuid.New(), StoreID: storeID, OrderID: orderID, SnapshotName: "Kopi", Quantity: 2, SnapshotPrice: 25_000, SubtotalAmount: 50_000}
	itemB := domain.OrderItem{ID: uuid.New(), StoreID: storeID, OrderID: orderID, SnapshotName: "Roti", Quantity: 1, SnapshotPrice: 30_000, SubtotalAmount: 30_000}
	items := []domain.OrderItem{itemA, itemB}

	// Gross subtotal = 80_000, Discount = 20_000 -> Net subtotal = 60_000, Service 5% = 3_000, Tax 10% = 6_300 -> Total = 69_300
	order := &domain.Order{
		ID:                  orderID,
		StoreID:             storeID,
		SubtotalAmount:      80_000,
		DiscountAmount:      20_000,
		ServiceChargeAmount: 3_000,
		TaxAmount:           6_300,
		TotalAmount:         69_300,
	}

	t.Run("equal split uses net subtotal and matches order total", func(t *testing.T) {
		splits, _, err := allocateSplits(order, items, CloseTabInput{SplitCount: 3}, "equal", now)
		if err != nil {
			t.Fatalf("allocateSplits(equal) unexpected error: %v", err)
		}
		if len(splits) != 3 {
			t.Fatalf("expected 3 splits, got %d", len(splits))
		}
		var sum int64
		for _, sp := range splits {
			sum += sp.TotalAmount
		}
		if sum != order.TotalAmount {
			t.Fatalf("expected sum %d == order.TotalAmount %d", sum, order.TotalAmount)
		}
	})

	t.Run("by_item split distributes order discount proportionally and matches order total", func(t *testing.T) {
		in := CloseTabInput{
			Splits: []SplitInput{
				{Label: "Tamu 1", Items: []SplitItemAllocationInput{{OrderItemID: itemA.ID, Quantity: 1}}},
				{Label: "Tamu 2", Items: []SplitItemAllocationInput{{OrderItemID: itemA.ID, Quantity: 1}, {OrderItemID: itemB.ID, Quantity: 1}}},
			},
		}
		splits, splitItems, err := allocateSplits(order, items, in, "by_item", now)
		if err != nil {
			t.Fatalf("allocateSplits(by_item) unexpected error: %v", err)
		}
		if err := domain.ValidateSplitAllocations(order.TotalAmount, items, splits); err != nil {
			t.Fatalf("ValidateSplitAllocations failed: %v", err)
		}
		if len(splitItems) != 3 {
			t.Fatalf("expected 3 splitItems, got %d", len(splitItems))
		}
		// Tamu 1 bought 25k out of 80k gross -> 25% of 25k = 6,250 discount -> net 18,750 subtotal
		if splits[0].SubtotalAmount != 18_750 {
			t.Fatalf("expected split[0] net subtotal 18750, got %d", splits[0].SubtotalAmount)
		}
		if splits[1].SubtotalAmount != 41_250 {
			t.Fatalf("expected split[1] net subtotal 41250, got %d", splits[1].SubtotalAmount)
		}
		if splits[0].TotalAmount+splits[1].TotalAmount != order.TotalAmount {
			t.Fatalf("expected total %d, got %d", order.TotalAmount, splits[0].TotalAmount+splits[1].TotalAmount)
		}
	})
}

func TestTouchesOwnerOnlySettings(t *testing.T) {
	paused := true
	limit := 90
	if touchesOwnerOnlySettings(StoreSettingsPatch{QROrderingPaused: &paused, TableTimeLimitMinutes: &limit}) {
		t.Fatal("operational pause and table timer must be editable by manager (StoreOpsManage)")
	}
	disc := int64(1500)
	if !touchesOwnerOnlySettings(StoreSettingsPatch{CashierMaxDiscountBPS: &disc}) {
		t.Fatal("cashier max discount must remain owner-only (StoreSettingsManage)")
	}
}
