package service_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
)

// TestSecurityRLSFailClosedAndCrossTenantIDORIntegration proves TB-4 isolation
// using the non-owner NOBYPASSRLS runtime role (cassy_app).
func TestSecurityRLSFailClosedAndCrossTenantIDORIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_APP_DATABASE_URL not set; skipping PG18 RLS/IDOR integration test")
	}

	db, err := database.NewPostgresDB(&config.Config{DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("connect cassy_app: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()

	// 1. Fail-closed check: querying tenant-scoped orders without SET LOCAL app.current_store_id must return 0 rows.
	var countWithoutTenant int
	if err := db.GetContext(ctx, &countWithoutTenant, `SELECT COUNT(*) FROM orders`); err != nil {
		t.Fatalf("query orders without tenant context: %v", err)
	}
	if countWithoutTenant != 0 {
		t.Fatalf("RLS fail-closed violation: expected 0 orders without app.current_store_id, got %d", countWithoutTenant)
	}

	// 2. Cross-tenant IDOR check: setting a foreign store UUID must not expose any seeded store orders or products.
	foreignStoreID := uuid.New().String()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_store_id', $1, true)`, foreignStoreID); err != nil {
		t.Fatalf("set tenant config: %v", err)
	}

	var foreignOrders, foreignProducts int
	if err := tx.GetContext(ctx, &foreignOrders, `SELECT COUNT(*) FROM orders`); err != nil {
		t.Fatalf("query foreign orders: %v", err)
	}
	if err := tx.GetContext(ctx, &foreignProducts, `SELECT COUNT(*) FROM products`); err != nil {
		t.Fatalf("query foreign products: %v", err)
	}
	if foreignOrders != 0 || foreignProducts != 0 {
		t.Fatalf("cross-tenant IDOR leak: foreign store %s saw orders=%d products=%d", foreignStoreID, foreignOrders, foreignProducts)
	}
}
