package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	remoteApprovalTestTimeout = 3 * time.Minute
	remoteApprovalOwnerPIN    = "482913"
	remoteApprovalCashierPIN  = "482913"
	remoteApprovalWrongPIN    = "905172"

	// Synthetic signing secret used exclusively by this integration test.
	remoteApprovalJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// TestIntegrationRemoteApproval exercises the remote approval workflow
// defined by ADR-007.
//
// Coverage includes:
//
//   - Server-authoritative approval amounts and reference labels.
//   - Owner authentication and approval decisions.
//   - Pending, rejected, expired, approved, and consumed states.
//   - Reference and parameter binding.
//   - Approval replay prevention.
//   - Role-based access control.
//   - Pending request limits.
//   - Void, refund, stock override, and shift variance operations.
//   - Approval audit records and transactional outbox events.
//
// This test requires a dedicated integration database with the complete
// migration chain applied. Never supply production database credentials.
//
// The lifecycle is intentionally sequential because subsequent operations
// depend on the same tenant, inventory, and cash shift.
func TestIntegrationRemoteApproval(t *testing.T) {
	dsn := strings.TrimSpace(
		os.Getenv("TEST_APP_DATABASE_URL"),
	)

	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("remote approval integration database is not configured")

	case dsn == "" || migratorDSN == "":
		t.Fatal(
			"both TEST_APP_DATABASE_URL and " +
				"TEST_MIGRATOR_DATABASE_URL must be configured",
		)

	case dsn == migratorDSN:
		t.Fatal("application and migration DSNs must be distinct")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		remoteApprovalTestTimeout,
	)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal("failed to initialize application database")
	}

	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("failed to close application database")
		}
	})

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal("failed to initialize migration database")
	}

	t.Cleanup(func() {
		if err := migratorDB.Close(); err != nil {
			t.Error("failed to close migration database")
		}
	})

	assertRemoteApprovalDatabaseRoles(
		t,
		ctx,
		db,
		migratorDB,
	)

	suffix := uuid.NewString()[:8]
	slug := "approval-" + suffix

	email := func(name string) string {
		return name + ".approval." + suffix + "@cassy.example"
	}

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Approval",
			OwnerName:  "Pemilik Approval",
			OwnerEmail: email("owner"),
			PIN:        remoteApprovalOwnerPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap approval fixture: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("bootstrap returned an invalid fixture identifier")
	}

	result, err := migratorDB.ExecContext(
		ctx,
		`UPDATE stores
		 SET enabled_payment_methods = '["cash"]'::jsonb
		 WHERE id = $1`,
		storeID,
	)
	if err != nil {
		t.Fatal("failed to configure cash-only payment methods")
	}

	affected, err := result.RowsAffected()
	if err != nil || affected != 1 {
		t.Fatal("expected exactly one store configuration update")
	}

	previousGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousGinMode)
	})

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		remoteApprovalJWTSecret,
		service.AuthPolicy{
			AccessTokenTTL:      15 * time.Minute,
			RefreshTokenTTL:     12 * time.Hour,
			SessionIdleTimeout:  2 * time.Hour,
			MaxSessions:         3,
			PINMaxFailures:      5,
			PINLockout:          15 * time.Minute,
			MaxConcurrentHashes: 8,
		},
	)

	ah := handler.NewAuthHandler(authSvc)

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	ops := service.NewOperationalService(
		db,
		orderRepo,
		paymentRepo,
		nil,
		nil,
		nil,
	)

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(
			db,
			paymentRepo,
			orderRepo,
			nil,
		),
		service.NewSettingsService(db),
	)

	pos.SetOperational(ops)

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	aph := handler.NewApprovalHandler(
		service.NewApprovalService(db, ops),
	)

	router := gin.New()

	router.POST("/login", ah.Login)

	router.POST(
		"/pos/drawers",
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	router.POST(
		"/pos/shifts",
		ah.RequireStaff(),
		sh.OpenShift,
	)

	router.POST(
		"/pos/shifts/:id/close",
		ah.RequirePermission(rbac.ShiftClose),
		sh.CloseShift,
	)

	router.POST(
		"/pos/orders",
		ah.RequireStaff(),
		pos.CreateOrder,
	)

	router.POST(
		"/pos/orders/:id/payments",
		ah.RequireStaff(),
		pos.InitiatePayment,
	)

	router.POST(
		"/pos/orders/:id/void",
		ah.RequirePermission(rbac.OrderVoid),
		pos.VoidOrder,
	)

	router.POST(
		"/pos/orders/:id/payments/:payment_id/refund",
		ah.RequirePermission(rbac.PaymentRefund),
		pos.RefundPayment,
	)

	router.POST(
		"/pos/products/:id/stock-override",
		ah.RequirePermission(rbac.StockOverride),
		pos.OverrideStock,
	)

	router.POST(
		"/pos/approvals",
		ah.RequireStaff(),
		aph.Create,
	)

	router.GET(
		"/pos/approvals/:id",
		ah.RequireStaff(),
		aph.Get,
	)

	router.GET(
		"/approvals",
		ah.RequirePermission(rbac.ApprovalDecide),
		aph.ListPending,
	)

	router.POST(
		"/approvals/:id/approve",
		ah.RequirePermission(rbac.ApprovalDecide),
		aph.Approve,
	)

	router.POST(
		"/approvals/:id/reject",
		ah.RequirePermission(rbac.ApprovalDecide),
		aph.Reject,
	)

	call := func(
		tb testing.TB,
		method string,
		path string,
		token string,
		body any,
	) *httptest.ResponseRecorder {
		tb.Helper()

		var buf bytes.Buffer

		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				tb.Fatalf("encode request body: %v", err)
			}
		}

		req := httptest.NewRequest(
			method,
			path,
			&buf,
		).WithContext(ctx)

		req.Header.Set("Accept", "application/json")

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		if token != "" {
			req.Header.Set(
				"Authorization",
				"Bearer "+token,
			)
		}

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		return recorder
	}

	login := func(
		tb testing.TB,
		who string,
		pin string,
	) string {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email(who),
				"pin":        pin,
			},
		)

		assertRemoteApprovalHTTPStatus(
			tb,
			res,
			http.StatusOK,
		)

		var body struct {
			AccessToken string `json:"access_token"`
		}

		decodeRemoteApprovalResponse(tb, res, &body)

		if strings.TrimSpace(body.AccessToken) == "" {
			tb.Fatalf("login returned an empty access token for %s", who)
		}

		return body.AccessToken
	}

	priceyID := uuid.New()
	stockID := uuid.New()

	if err := database.WithTenantTx(
		ctx,
		db,
		storeID,
		func(tx *sqlx.Tx) error {
			for _, role := range []string{"cashier", "barista"} {
				result, err := tx.ExecContext(
					ctx,
					`INSERT INTO users (
						store_id,
						email,
						full_name,
						role,
						pin_hash,
						is_active,
						pin_set_at
					)
					SELECT
						store_id,
						$2,
						$3,
						$3,
						pin_hash,
						true,
						NOW()
					FROM users
					WHERE store_id = $1
					  AND id = $4`,
					storeID,
					email(role),
					role,
					ownerID,
				)
				if err != nil {
					return fmt.Errorf(
						"insert %s fixture: %w",
						role,
						err,
					)
				}

				affected, err := result.RowsAffected()
				if err != nil {
					return err
				}

				if affected != 1 {
					return fmt.Errorf(
						"expected one %s fixture, inserted %d",
						role,
						affected,
					)
				}
			}

			if _, err := tx.ExecContext(
				ctx,
				`WITH p AS (
					INSERT INTO products (
						id,
						store_id,
						name,
						base_price,
						is_available
					)
					VALUES ($1, $2, 'Paket Besar', 0, true)
					RETURNING store_id, id
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT
					store_id,
					id,
					'Reguler',
					60000,
					true
				FROM p`,
				priceyID,
				storeID,
			); err != nil {
				return fmt.Errorf(
					"insert high-value product fixture: %w",
					err,
				)
			}

			_, err := tx.ExecContext(
				ctx,
				`WITH p AS (
					INSERT INTO products (
						id,
						store_id,
						name,
						base_price,
						is_available,
						track_stock,
						stock_quantity
					)
					VALUES (
						$1,
						$2,
						'Croissant',
						0,
						true,
						true,
						10
					)
					RETURNING store_id, id
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT
					store_id,
					id,
					'Reguler',
					15000,
					true
				FROM p`,
				stockID,
				storeID,
			)

			return err
		},
	); err != nil {
		t.Fatalf("initialize tenant fixtures: %v", err)
	}

	owner := login(t, "owner", remoteApprovalOwnerPIN)
	cashier := login(t, "cashier", remoteApprovalCashierPIN)
	barista := login(t, "barista", remoteApprovalCashierPIN)

	drawerRes := call(
		t,
		http.MethodPost,
		"/pos/drawers",
		owner,
		map[string]any{
			"name": "Laci Approval",
		},
	)

	assertRemoteApprovalHTTPStatus(
		t,
		drawerRes,
		http.StatusCreated,
	)

	var drawer domain.CashDrawer

	decodeRemoteApprovalResponse(t, drawerRes, &drawer)

	if drawer.ID == uuid.Nil {
		t.Fatal("drawer creation returned an invalid identifier")
	}

	shiftRes := call(
		t,
		http.MethodPost,
		"/pos/shifts",
		cashier,
		map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": 200000,
		},
	)

	assertRemoteApprovalHTTPStatus(
		t,
		shiftRes,
		http.StatusCreated,
	)

	var opened struct {
		Shift domain.Shift `json:"shift"`
	}

	decodeRemoteApprovalResponse(t, shiftRes, &opened)

	if opened.Shift.ID == uuid.Nil {
		t.Fatal("shift creation returned an invalid identifier")
	}

	createOrder := func(
		tb testing.TB,
		productID uuid.UUID,
		quantity int,
	) domain.Order {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "ap-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items": []map[string]any{
					{
						"product_id": productID,
						"quantity":   quantity,
					},
				},
			},
		)

		assertRemoteApprovalHTTPStatus(
			tb,
			res,
			http.StatusCreated,
		)

		var body struct {
			Order domain.Order `json:"order"`
		}

		decodeRemoteApprovalResponse(tb, res, &body)

		if body.Order.ID == uuid.Nil {
			tb.Fatal("order creation returned an invalid identifier")
		}

		if body.Order.TotalAmount <= 0 {
			tb.Fatal("order creation returned a non-positive total")
		}

		if body.Order.OrderNumber == "" {
			tb.Fatal("order creation returned an empty order number")
		}

		return body.Order
	}

	request := func(
		tb testing.TB,
		token string,
		body map[string]any,
	) *httptest.ResponseRecorder {
		tb.Helper()

		return call(
			tb,
			http.MethodPost,
			"/pos/approvals",
			token,
			body,
		)
	}

	mustRequest := func(
		tb testing.TB,
		body map[string]any,
	) service.Approval {
		tb.Helper()

		res := request(tb, cashier, body)

		assertRemoteApprovalHTTPStatus(
			tb,
			res,
			http.StatusCreated,
		)

		var approval service.Approval

		decodeRemoteApprovalResponse(tb, res, &approval)

		if approval.ID == uuid.Nil {
			tb.Fatal("approval creation returned an invalid identifier")
		}

		if approval.Status != "pending" {
			tb.Fatalf(
				"approval status = %q, want pending",
				approval.Status,
			)
		}

		return approval
	}

	getApproval := func(
		tb testing.TB,
		id uuid.UUID,
	) service.Approval {
		tb.Helper()

		res := call(
			tb,
			http.MethodGet,
			"/pos/approvals/"+id.String(),
			cashier,
			nil,
		)

		assertRemoteApprovalHTTPStatus(
			tb,
			res,
			http.StatusOK,
		)

		var approval service.Approval

		decodeRemoteApprovalResponse(tb, res, &approval)

		if approval.ID != id {
			tb.Fatal("approval response contains an unexpected identifier")
		}

		return approval
	}

	assertApprovalState := func(
		tb testing.TB,
		id uuid.UUID,
		want string,
	) {
		tb.Helper()

		approval := getApproval(tb, id)

		if approval.Status != want {
			tb.Fatalf(
				"approval %s status = %q, want %q",
				id,
				approval.Status,
				want,
			)
		}
	}

	approve := func(
		tb testing.TB,
		id uuid.UUID,
	) {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			fmt.Sprintf("/approvals/%s/approve", id),
			owner,
			map[string]any{
				"pin": remoteApprovalOwnerPIN,
			},
		)

		assertRemoteApprovalHTTPStatus(
			tb,
			res,
			http.StatusOK,
		)

		var approval service.Approval

		decodeRemoteApprovalResponse(tb, res, &approval)

		if approval.Status != "approved" {
			tb.Fatalf(
				"approval status = %q, want approved",
				approval.Status,
			)
		}

		assertApprovalState(tb, id, "approved")
	}

	readStockQuantity := func(tb testing.TB) int64 {
		tb.Helper()

		var quantity int64

		if err := migratorDB.GetContext(
			ctx,
			&quantity,
			`SELECT stock_quantity
			 FROM products
			 WHERE store_id = $1
			   AND id = $2`,
			storeID,
			stockID,
		); err != nil {
			tb.Fatal("failed to inspect product stock")
		}

		return quantity
	}

	if !t.Run("VoidAboveThresholdThroughThePhone", func(t *testing.T) {
		order := createOrder(t, priceyID, 2)

		if order.TotalAmount <= 100000 {
			t.Fatal("void fixture does not exceed the approval threshold")
		}

		voidPath := fmt.Sprintf(
			"/pos/orders/%s/void",
			order.ID,
		)

		res := call(
			t,
			http.MethodPost,
			voidPath,
			cashier,
			map[string]any{
				"reason": "Batal",
				"pin":    remoteApprovalCashierPIN,
			},
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"OWNER_PIN_REQUIRED",
		)

		approval := mustRequest(
			t,
			map[string]any{
				"action":       "void",
				"reference_id": order.ID,
				"reason":       "Pelanggan batal",

				// The client must not control the authoritative amount.
				"amount": 1,
			},
		)

		if approval.Amount != order.TotalAmount ||
			approval.ReferenceLabel != order.OrderNumber ||
			approval.RequestedByName != "cashier" {
			t.Fatal(
				"approval amount, reference label, or requester " +
					"does not match authoritative server data",
			)
		}

		res = call(
			t,
			http.MethodGet,
			"/approvals",
			owner,
			nil,
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		var pending struct {
			Items []service.Approval `json:"items"`
		}

		decodeRemoteApprovalResponse(t, res, &pending)

		if len(pending.Items) != 1 ||
			pending.Items[0].ID != approval.ID {
			t.Fatal("owner did not receive the expected pending approval")
		}

		approvePath := fmt.Sprintf(
			"/approvals/%s/approve",
			approval.ID,
		)

		res = call(
			t,
			http.MethodPost,
			approvePath,
			cashier,
			map[string]any{
				"pin": remoteApprovalCashierPIN,
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusForbidden,
		)

		res = call(
			t,
			http.MethodPost,
			approvePath,
			owner,
			map[string]any{
				"pin": remoteApprovalWrongPIN,
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusUnauthorized,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"INVALID_OWNER_PIN",
		)

		assertApprovalState(t, approval.ID, "pending")

		voidBody := map[string]any{
			"reason":      "Batal",
			"pin":         remoteApprovalCashierPIN,
			"approval_id": approval.ID,
		}

		res = call(
			t,
			http.MethodPost,
			voidPath,
			cashier,
			voidBody,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		assertApprovalState(t, approval.ID, "pending")

		approve(t, approval.ID)

		res = call(
			t,
			http.MethodPost,
			approvePath,
			owner,
			map[string]any{
				"pin": remoteApprovalOwnerPIN,
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusConflict,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_NOT_PENDING",
		)

		other := createOrder(t, priceyID, 2)

		otherPath := fmt.Sprintf(
			"/pos/orders/%s/void",
			other.ID,
		)

		res = call(
			t,
			http.MethodPost,
			otherPath,
			cashier,
			voidBody,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		// A failed reference-binding check must not consume approval.
		assertApprovalState(t, approval.ID, "approved")

		res = call(
			t,
			http.MethodPost,
			voidPath,
			cashier,
			voidBody,
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		consumed := getApproval(t, approval.ID)

		if consumed.Status != "consumed" ||
			consumed.DecidedByName != "Pemilik Approval" {
			t.Fatal("void did not consume the expected owner approval")
		}

		res = call(
			t,
			http.MethodPost,
			otherPath,
			cashier,
			voidBody,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		assertApprovalState(t, approval.ID, "consumed")

		var orderStatus string

		if err := migratorDB.GetContext(
			ctx,
			&orderStatus,
			`SELECT status
			 FROM orders
			 WHERE store_id = $1
			   AND id = $2`,
			storeID,
			order.ID,
		); err != nil {
			t.Fatal("failed to inspect voided order")
		}

		if orderStatus != string(domain.OrderStatusCancelled) {
			t.Fatalf(
				"voided order status = %q, want cancelled",
				orderStatus,
			)
		}

		var auditMetadata []string

		if err := migratorDB.SelectContext(
			ctx,
			&auditMetadata,
			`SELECT metadata::text
			 FROM audit_logs
			 WHERE store_id = $1
			   AND action = 'VOID_ORDER'
			   AND reference_id = $2`,
			storeID,
			order.OrderNumber,
		); err != nil {
			t.Fatal("failed to inspect void audit records")
		}

		if len(auditMetadata) != 1 {
			t.Fatalf(
				"expected one void audit record, got %d",
				len(auditMetadata),
			)
		}

		if !strings.Contains(
			auditMetadata[0],
			approval.ID.String(),
		) || !strings.Contains(
			auditMetadata[0],
			ownerID.String(),
		) {
			t.Fatal("void audit does not identify approval and owner")
		}

		var events []string

		if err := migratorDB.SelectContext(
			ctx,
			&events,
			`SELECT event_type
			 FROM outbox_events
			 WHERE store_id = $1
			   AND aggregate_id = $2
			 ORDER BY store_seq`,
			storeID,
			approval.ID.String(),
		); err != nil {
			t.Fatal("failed to inspect approval outbox events")
		}

		wantEvents := []string{
			"approval.requested",
			"approval.decided",
		}

		if !slices.Equal(events, wantEvents) {
			t.Fatalf(
				"approval outbox events = %v, want %v",
				events,
				wantEvents,
			)
		}
	}) {
		return
	}

	if !t.Run("GuardRails", func(t *testing.T) {
		small := createOrder(t, stockID, 1)

		res := request(
			t,
			cashier,
			map[string]any{
				"action":       "void",
				"reference_id": small.ID,
				"reason":       "Pembatalan",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusConflict,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_NOT_NEEDED",
		)

		res = request(
			t,
			owner,
			map[string]any{
				"action":       "stock_override",
				"reference_id": stockID,
				"params": map[string]any{
					"new_quantity": 3,
				},
				"reason": "Opname",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusForbidden,
		)

		res = request(
			t,
			barista,
			map[string]any{
				"action":       "void",
				"reference_id": small.ID,
				"reason":       "Pembatalan",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusForbidden,
		)

		res = call(
			t,
			http.MethodGet,
			"/approvals",
			cashier,
			nil,
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusForbidden,
		)

		res = request(
			t,
			cashier,
			map[string]any{
				"action": "bogus",
				"reason": "",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusUnprocessableEntity,
		)

		if !strings.Contains(res.Body.String(), `"action"`) ||
			!strings.Contains(res.Body.String(), `"reason"`) {
			t.Fatal("validation response is missing required field errors")
		}

		res = request(
			t,
			cashier,
			map[string]any{
				"action":       "void",
				"reference_id": uuid.New(),
				"reason":       "Pembatalan",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusNotFound,
		)

		stockBefore := readStockQuantity(t)

		rejected := mustRequest(
			t,
			map[string]any{
				"action":       "stock_override",
				"reference_id": stockID,
				"params": map[string]any{
					"new_quantity": 4,
				},
				"reason": "Opname",
			},
		)

		res = call(
			t,
			http.MethodPost,
			fmt.Sprintf("/approvals/%s/reject", rejected.ID),
			owner,
			map[string]any{
				"note": "Hitung ulang",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		var rejection struct {
			Status       string `json:"status"`
			DecisionNote string `json:"decision_note"`
		}

		decodeRemoteApprovalResponse(t, res, &rejection)

		if rejection.Status != "rejected" ||
			rejection.DecisionNote != "Hitung ulang" {
			t.Fatal("approval rejection was not recorded correctly")
		}

		assertApprovalState(t, rejected.ID, "rejected")

		stockPath := fmt.Sprintf(
			"/pos/products/%s/stock-override",
			stockID,
		)

		res = call(
			t,
			http.MethodPost,
			stockPath,
			cashier,
			map[string]any{
				"new_quantity": 4,
				"reason":       "Opname",
				"approval_id":  rejected.ID,
			},
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		if got := readStockQuantity(t); got != stockBefore {
			t.Fatal("rejected approval unexpectedly changed stock")
		}

		stale := mustRequest(
			t,
			map[string]any{
				"action":       "stock_override",
				"reference_id": stockID,
				"params": map[string]any{
					"new_quantity": 5,
				},
				"reason": "Opname",
			},
		)

		result, err := migratorDB.ExecContext(
			ctx,
			`UPDATE approval_requests
			 SET
				created_at = NOW() - INTERVAL '10 minutes',
				expires_at = NOW() - INTERVAL '5 minutes'
			 WHERE store_id = $1
			   AND id = $2
			   AND status = 'pending'`,
			storeID,
			stale.ID,
		)
		if err != nil {
			t.Fatal("failed to expire approval fixture")
		}

		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			t.Fatal("expected exactly one expired approval fixture")
		}

		res = call(
			t,
			http.MethodPost,
			fmt.Sprintf("/approvals/%s/approve", stale.ID),
			owner,
			map[string]any{
				"pin": remoteApprovalOwnerPIN,
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusConflict,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_EXPIRED",
		)

		assertApprovalState(t, stale.ID, "expired")

		pendingIDs := make([]uuid.UUID, 0, 3)

		for i := range 3 {
			approval := mustRequest(
				t,
				map[string]any{
					"action":       "stock_override",
					"reference_id": stockID,
					"params": map[string]any{
						"new_quantity": 20 + i,
					},
					"reason": "Opname",
				},
			)

			pendingIDs = append(
				pendingIDs,
				approval.ID,
			)
		}

		res = request(
			t,
			cashier,
			map[string]any{
				"action":       "stock_override",
				"reference_id": stockID,
				"params": map[string]any{
					"new_quantity": 30,
				},
				"reason": "Opname",
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusTooManyRequests,
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_LIMIT",
		)

		var pendingCount int

		if err := migratorDB.GetContext(
			ctx,
			&pendingCount,
			`SELECT COUNT(*)
			 FROM approval_requests
			 WHERE store_id = $1
			   AND status = 'pending'
			   AND expires_at > NOW()`,
			storeID,
		); err != nil {
			t.Fatal("failed to inspect pending approval limit")
		}

		if pendingCount != 3 {
			t.Fatalf(
				"pending approval count = %d, want 3",
				pendingCount,
			)
		}

		// Resolve pending requests through the application API rather
		// than bypassing the decision workflow with direct SQL updates.
		for _, id := range pendingIDs {
			res := call(
				t,
				http.MethodPost,
				fmt.Sprintf("/approvals/%s/reject", id),
				owner,
				map[string]any{
					"note": "Selesai pengujian batas persetujuan",
				},
			)

			assertRemoteApprovalHTTPStatus(
				t,
				res,
				http.StatusOK,
			)

			assertApprovalState(t, id, "rejected")
		}
	}) {
		return
	}

	if !t.Run("StockOverrideBoundToQuantity", func(t *testing.T) {
		stockBefore := readStockQuantity(t)

		approval := mustRequest(
			t,
			map[string]any{
				"action":       "stock_override",
				"reference_id": stockID,
				"params": map[string]any{
					"new_quantity": 7,
				},
				"reason": "Opname malam",
			},
		)

		approve(t, approval.ID)

		path := fmt.Sprintf(
			"/pos/products/%s/stock-override",
			stockID,
		)

		res := call(
			t,
			http.MethodPost,
			path,
			cashier,
			map[string]any{
				"new_quantity": 8,
				"reason":       "Opname malam",
				"approval_id":  approval.ID,
			},
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		assertApprovalState(t, approval.ID, "approved")

		if got := readStockQuantity(t); got != stockBefore {
			t.Fatal("parameter mismatch unexpectedly changed stock")
		}

		res = call(
			t,
			http.MethodPost,
			path,
			cashier,
			map[string]any{
				"new_quantity": 7,
				"reason":       "Opname malam",
				"approval_id":  approval.ID,
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		assertApprovalState(t, approval.ID, "consumed")

		if got := readStockQuantity(t); got != 7 {
			t.Fatalf("stock quantity = %d, want 7", got)
		}

		res = call(
			t,
			http.MethodPost,
			path,
			cashier,
			map[string]any{
				"new_quantity": 7,
				"reason":       "Opname malam",
				"approval_id":  approval.ID,
			},
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		if got := readStockQuantity(t); got != 7 {
			t.Fatal("approval replay unexpectedly changed stock")
		}
	}) {
		return
	}

	if !t.Run("RefundAboveThreshold", func(t *testing.T) {
		order := createOrder(t, priceyID, 2)

		if order.TotalAmount <= 100000 {
			t.Fatal("refund fixture does not exceed the approval threshold")
		}

		payRes := call(
			t,
			http.MethodPost,
			fmt.Sprintf("/pos/orders/%s/payments", order.ID),
			cashier,
			map[string]any{
				"idempotency_key":      "ap-pay-" + uuid.NewString(),
				"method":               "cash",
				"cash_tendered_amount": order.TotalAmount,
			},
		)

		if payRes.Code != http.StatusOK &&
			payRes.Code != http.StatusCreated {
			t.Fatalf(
				"cash payment returned unexpected HTTP status %d",
				payRes.Code,
			)
		}

		var paid struct {
			Payment struct {
				ID uuid.UUID `json:"id"`
			} `json:"payment"`
		}

		decodeRemoteApprovalResponse(t, payRes, &paid)

		if paid.Payment.ID == uuid.Nil {
			t.Fatal("cash payment returned an invalid identifier")
		}

		refundPath := fmt.Sprintf(
			"/pos/orders/%s/payments/%s/refund",
			order.ID,
			paid.Payment.ID,
		)

		approval := mustRequest(
			t,
			map[string]any{
				"action":       "refund",
				"reference_id": paid.Payment.ID,
				"reason":       "Komplain",
			},
		)

		if approval.Amount != order.TotalAmount {
			t.Fatalf(
				"refund approval amount = %d, want %d",
				approval.Amount,
				order.TotalAmount,
			)
		}

		approve(t, approval.ID)

		refundBody := map[string]any{
			"reason":        "Komplain",
			"pin":           remoteApprovalCashierPIN,
			"restore_stock": true,
			"approval_id":   approval.ID,
		}

		res := call(
			t,
			http.MethodPost,
			refundPath,
			cashier,
			refundBody,
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		assertApprovalState(t, approval.ID, "consumed")

		var refunds []struct {
			ApprovedBy uuid.UUID `db:"approved_by"`
		}

		if err := migratorDB.SelectContext(
			ctx,
			&refunds,
			`SELECT approved_by
			 FROM payment_refunds
			 WHERE store_id = $1
			   AND payment_id = $2`,
			storeID,
			paid.Payment.ID,
		); err != nil {
			t.Fatal("failed to inspect refund ledger")
		}

		if len(refunds) != 1 {
			t.Fatalf(
				"expected exactly one refund ledger entry, got %d",
				len(refunds),
			)
		}

		if refunds[0].ApprovedBy != ownerID {
			t.Fatal("refund ledger does not identify the approving owner")
		}

		// A repeated refund must not create another financial entry.
		res = call(
			t,
			http.MethodPost,
			refundPath,
			cashier,
			refundBody,
		)

		if res.Code >= 200 && res.Code < 300 {
			t.Fatal("consumed refund approval was accepted again")
		}

		var refundCount int

		if err := migratorDB.GetContext(
			ctx,
			&refundCount,
			`SELECT COUNT(*)
			 FROM payment_refunds
			 WHERE store_id = $1
			   AND payment_id = $2`,
			storeID,
			paid.Payment.ID,
		); err != nil {
			t.Fatal("failed to inspect refund replay result")
		}

		if refundCount != 1 {
			t.Fatalf(
				"refund replay produced %d ledger entries, want 1",
				refundCount,
			)
		}
	}) {
		return
	}

	t.Run("ShiftVarianceBoundToCountedCash", func(t *testing.T) {
		const countedCash = int64(50000)

		approval := mustRequest(
			t,
			map[string]any{
				"action":       "shift_variance",
				"reference_id": opened.Shift.ID,
				"params": map[string]any{
					"counted_cash": countedCash,
				},
				"reason": "Uang kurang",
			},
		)

		if approval.Amount >= 0 {
			t.Fatal("cash shortage must produce a negative variance")
		}

		if approval.ReferenceLabel != "Laci Approval" {
			t.Fatal("shift approval must identify the correct cash drawer")
		}

		approve(t, approval.ID)

		path := fmt.Sprintf(
			"/pos/shifts/%s/close",
			opened.Shift.ID,
		)

		res := call(
			t,
			http.MethodPost,
			path,
			cashier,
			map[string]any{
				"counted_cash":    countedCash + 1000,
				"variance_reason": "Uang kurang",
				"approval_id":     approval.ID,
			},
		)

		assertRemoteApprovalErrorCode(
			t,
			res,
			"APPROVAL_INVALID",
		)

		assertApprovalState(t, approval.ID, "approved")

		res = call(
			t,
			http.MethodPost,
			path,
			cashier,
			map[string]any{
				"counted_cash":    countedCash,
				"variance_reason": "Uang kurang",
				"approval_id":     approval.ID,
			},
		)

		assertRemoteApprovalHTTPStatus(
			t,
			res,
			http.StatusOK,
		)

		assertApprovalState(t, approval.ID, "consumed")
	})
}

// assertRemoteApprovalDatabaseRoles verifies the effective PostgreSQL
// identities used by the integration test.
//
// Role checks do not establish that the target database is disposable.
// Integration database isolation remains an environment requirement.
func assertRemoteApprovalDatabaseRoles(
	t testing.TB,
	ctx context.Context,
	appDB *sqlx.DB,
	migratorDB *sqlx.DB,
) {
	t.Helper()

	var appRole struct {
		Name      string `db:"role_name"`
		Superuser bool   `db:"rolsuper"`
		BypassRLS bool   `db:"rolbypassrls"`
	}

	if err := appDB.GetContext(
		ctx,
		&appRole,
		`SELECT
			rolname AS role_name,
			rolsuper,
			rolbypassrls
		 FROM pg_roles
		 WHERE rolname = current_user`,
	); err != nil {
		t.Fatal("failed to inspect application database role")
	}

	if appRole.Name != "cassy_app" {
		t.Fatalf(
			"unexpected application database role: %q",
			appRole.Name,
		)
	}

	if appRole.Superuser || appRole.BypassRLS {
		t.Fatal("application database role must not bypass RLS")
	}

	var migratorRole string

	if err := migratorDB.GetContext(
		ctx,
		&migratorRole,
		`SELECT current_user`,
	); err != nil {
		t.Fatal("failed to inspect migration database role")
	}

	if migratorRole != "cassy_migrator" {
		t.Fatalf(
			"unexpected migration database role: %q",
			migratorRole,
		)
	}

	var appDatabase string
	var migrationDatabase string

	if err := appDB.GetContext(
		ctx,
		&appDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect application database identity")
	}

	if err := migratorDB.GetContext(
		ctx,
		&migrationDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect migration database identity")
	}

	if appDatabase != migrationDatabase {
		t.Fatal("application and migrator database names do not match")
	}
}

// decodeRemoteApprovalResponse validates JSON decoding without printing
// potentially sensitive response bodies into test logs.
func decodeRemoteApprovalResponse(
	t testing.TB,
	res *httptest.ResponseRecorder,
	dst any,
) {
	t.Helper()

	if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
		t.Fatalf(
			"decode response with HTTP status %d: %v",
			res.Code,
			err,
		)
	}
}

func assertRemoteApprovalHTTPStatus(
	t testing.TB,
	res *httptest.ResponseRecorder,
	want int,
) {
	t.Helper()

	if res.Code == want {
		return
	}

	var body struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf(
			"HTTP status = %d, want %d; invalid JSON response",
			res.Code,
			want,
		)
	}

	t.Fatalf(
		"HTTP status = %d, want %d; error code = %q",
		res.Code,
		want,
		body.Code,
	)
}

func assertRemoteApprovalErrorCode(
	t testing.TB,
	res *httptest.ResponseRecorder,
	want string,
) {
	t.Helper()

	if res.Code < 400 || res.Code >= 500 {
		t.Fatalf(
			"expected client error, got HTTP %d",
			res.Code,
		)
	}

	var body struct {
		Code string `json:"code"`
	}

	decodeRemoteApprovalResponse(t, res, &body)

	if body.Code != want {
		t.Fatalf(
			"HTTP %d error code = %q, want %q",
			res.Code,
			body.Code,
			want,
		)
	}
}
