package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestRBACRoutesIntegration verifies HTTP authorization, tenant isolation,
// trusted staff identity, cash ledger attribution, and dynamic C3 permissions.
func TestRBACRoutesIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" || migratorDSN == "" {
		t.Skip("TEST_APP_DATABASE_URL and TEST_MIGRATOR_DATABASE_URL required")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = migratorDB.Close() })

	const (
		ownerPIN   = "739164"
		cashierPIN = "628395"
		baristaPIN = "518397"
		kitchenPIN = "846291"
	)

	inStore := func(storeID uuid.UUID, fn func(*sqlx.Tx) error) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	type staffFixture struct {
		id    uuid.UUID
		email string
		pin   string
	}

	type tenantFixture struct {
		id        uuid.UUID
		slug      string
		productID uuid.UUID
		owner     staffFixture
		cashier   staffFixture
		barista   staffFixture
		kitchen   staffFixture
	}

	newTenant := func(name string) tenantFixture {
		t.Helper()

		suffix := uuid.NewString()[:8]

		f := tenantFixture{
			slug:      "rbac-" + name + "-" + suffix,
			productID: uuid.New(),
			owner: staffFixture{
				email: "owner." + suffix + "@example.test",
				pin:   ownerPIN,
			},
			cashier: staffFixture{
				id:    uuid.New(),
				email: "cashier." + suffix + "@example.test",
				pin:   cashierPIN,
			},
			barista: staffFixture{
				id:    uuid.New(),
				email: "barista." + suffix + "@example.test",
				pin:   baristaPIN,
			},
			kitchen: staffFixture{
				id:    uuid.New(),
				email: "kitchen." + suffix + "@example.test",
				pin:   kitchenPIN,
			},
		}

		storeID, ownerID, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       f.slug,
				StoreName:  "Kafe RBAC " + name,
				OwnerName:  "Owner Test",
				OwnerEmail: f.owner.email,
				PIN:        f.owner.pin,
			},
		)
		if err != nil {
			t.Fatalf("bootstrap tenant: %v", err)
		}

		f.id = storeID
		f.owner.id = ownerID

		inStore(f.id, func(tx *sqlx.Tx) error {
			staff := []struct {
				role string
				user staffFixture
			}{
				{"cashier", f.cashier},
				{"barista", f.barista},
				{"kitchen", f.kitchen},
			}

			for _, item := range staff {
				hash, err := auth.HashPIN(item.user.pin)
				if err != nil {
					return err
				}

				if _, err := tx.ExecContext(ctx, `
					INSERT INTO users (
						id, store_id, email, full_name,
						role, pin_hash, is_active, pin_set_at
					)
					VALUES ($1, $2, $3, $4, $5, $6, true, NOW())
				`,
					item.user.id,
					f.id,
					item.user.email,
					"Test "+item.role,
					item.role,
					hash,
				); err != nil {
					return err
				}
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO products (
					id, store_id, name, base_price,
					product_type, prep_station,
					is_available, track_stock
				)
				VALUES (
					$1, $2, 'Americano Test', 20000,
					'ready_to_serve', 'bar', true, false
				)
			`, f.productID, f.id); err != nil {
				return err
			}

			_, err := tx.ExecContext(ctx, `
				INSERT INTO product_variants (
					store_id, product_id, name, price, is_default
				)
				VALUES ($1, $2, 'Reguler', 20000, true)
			`, f.id, f.productID)

			return err
		})

		return f
	}

	a := newTenant("alpha")
	b := newTenant("beta")

	gin.SetMode(gin.TestMode)

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		uuid.NewString()+uuid.NewString(),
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

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(
			db,
			postgres.NewPaymentRepository(),
			orderRepo,
			nil,
			service.WithShiftRepository(postgres.NewShiftRepository()),
		),
		service.NewSettingsService(db),
	)

	sh := handler.NewShiftHandler(
		service.NewShiftService(db),
	)

	const (
		loginPath    = "/api/v1/auth/staff/login"
		mePath       = "/api/v1/auth/staff/me"
		staffPath    = "/api/v1/staff"
		settingsPath = "/api/v1/store/settings"
		orderPath    = "/api/v1/pos/orders"
		drawerPath   = "/api/v1/pos/drawers"
		shiftPath    = "/api/v1/pos/shifts"
		baristaGate  = "/__test/rbac/barista"
	)

	r := gin.New()

	r.POST(loginPath, ah.Login)
	r.GET(mePath, ah.Me)

	r.GET(
		staffPath,
		ah.RequirePermission(rbac.StaffManage),
		ah.ListStaff,
	)

	r.GET(
		settingsPath,
		ah.RequireStaff(),
		pos.GetSettings,
	)

	r.PATCH(
		settingsPath,
		ah.RequirePermission(rbac.StoreSettingsManage),
		pos.UpdateSettings,
	)

	r.POST(
		orderPath,
		ah.RequirePermission(rbac.OrderPOSCreate),
		pos.CreateOrder,
	)

	r.POST(
		orderPath+"/:id/payments",
		ah.RequireStaff(),
		pos.InitiatePayment,
	)

	r.POST(
		drawerPath,
		ah.RequirePermission(rbac.CashDrawerManage),
		sh.CreateDrawer,
	)

	r.POST(
		shiftPath,
		ah.RequirePermission(rbac.ShiftOpen),
		sh.OpenShift,
	)

	r.POST(
		shiftPath+"/:id/force-close",
		ah.RequirePermission(rbac.ShiftForceClose),
		sh.ForceCloseShift,
	)

	// Test the authorization middleware independently of KDS data.
	r.POST(
		baristaGate,
		ah.RequirePermission(rbac.KDSBaristaUpdate),
		func(c *gin.Context) {
			c.Status(http.StatusNoContent)
		},
	)

	newRequest := func(
		method, path, token string,
		body any,
	) *http.Request {
		t.Helper()

		var buf bytes.Buffer

		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode request: %v", err)
			}
		}

		req := httptest.NewRequest(method, path, &buf).
			WithContext(ctx)

		req.Header.Set("Content-Type", "application/json")

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		return req
	}

	serve := func(req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	call := func(
		method, path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		return serve(newRequest(method, path, token, body))
	}

	expect := func(res *httptest.ResponseRecorder, want int) {
		t.Helper()

		if res.Code != want {
			t.Fatalf("status=%d, want=%d", res.Code, want)
		}
	}

	decode := func(res *httptest.ResponseRecorder, dst any) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	login := func(tenant tenantFixture, staff staffFixture) string {
		t.Helper()

		res := call(http.MethodPost, loginPath, "", map[string]string{
			"store_slug": tenant.slug,
			"email":      staff.email,
			"pin":        staff.pin,
		})

		expect(res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decode(res, &session)

		if session.AccessToken == "" {
			t.Fatal("empty access token")
		}

		return session.AccessToken
	}

	permissions := func(token string) []string {
		t.Helper()

		res := call(http.MethodGet, mePath, token, nil)
		expect(res, http.StatusOK)

		var body struct {
			Permissions []string `json:"permissions"`
		}

		decode(res, &body)

		if body.Permissions == nil {
			t.Fatal("missing permission list")
		}

		return body.Permissions
	}

	owner := login(a, a.owner)
	cashier := login(a, a.cashier)
	barista := login(a, a.barista)
	kitchen := login(a, a.kitchen)

	foreignOwner := login(b, b.owner)
	foreignCashier := login(b, b.cashier)

	// 1. Staff management permission boundaries.
	staffCases := []struct {
		name  string
		token string
		want  int
	}{
		{"anonymous", "", http.StatusUnauthorized},
		{"invalid_token", "invalid-token", http.StatusUnauthorized},
		{"owner", owner, http.StatusOK},
		{"cashier", cashier, http.StatusForbidden},
		{"barista", barista, http.StatusForbidden},
		{"kitchen", kitchen, http.StatusForbidden},
	}

	for _, tc := range staffCases {
		t.Run("staff/"+tc.name, func(t *testing.T) {
			res := call(http.MethodGet, staffPath, tc.token, nil)

			if res.Code != tc.want {
				t.Fatalf("status=%d, want=%d", res.Code, tc.want)
			}
		})
	}

	// Each owner must see only their own tenant staff.
	res := call(http.MethodGet, staffPath, owner, nil)
	expect(res, http.StatusOK)

	if !strings.Contains(res.Body.String(), a.cashier.email) ||
		strings.Contains(res.Body.String(), b.cashier.email) {
		t.Fatal("tenant A staff listing violated isolation")
	}

	res = call(http.MethodGet, staffPath, foreignOwner, nil)
	expect(res, http.StatusOK)

	if !strings.Contains(res.Body.String(), b.cashier.email) ||
		strings.Contains(res.Body.String(), a.cashier.email) {
		t.Fatal("tenant B staff listing violated isolation")
	}

	// 2. Open independent shifts via the actual HTTP handlers.
	type openedShift struct {
		drawerID uuid.UUID
		shiftID  uuid.UUID
	}

	openShift := func(ownerToken, cashierToken string) openedShift {
		t.Helper()

		res := call(http.MethodPost, drawerPath, ownerToken, map[string]any{
			"name": "Laci RBAC",
		})

		expect(res, http.StatusCreated)

		var drawer domain.CashDrawer
		decode(res, &drawer)

		if drawer.ID == uuid.Nil {
			t.Fatal("empty drawer ID")
		}

		res = call(http.MethodPost, shiftPath, cashierToken, map[string]any{
			"drawer_id":     drawer.ID,
			"opening_float": 100000,
		})

		expect(res, http.StatusCreated)

		var opened service.OpenShiftResult
		decode(res, &opened)

		if opened.Shift == nil || opened.Shift.ID == uuid.Nil {
			t.Fatal("empty shift")
		}

		shiftID := opened.Shift.ID

		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(
				context.Background(),
				10*time.Second,
			)
			defer cleanupCancel()

			req := newRequest(
				http.MethodPost,
				shiftPath+"/"+shiftID.String()+"/force-close",
				ownerToken,
				map[string]string{"reason": "Integration test cleanup"},
			).WithContext(cleanupCtx)

			if res := serve(req); res.Code < 200 || res.Code >= 300 {
				t.Errorf("shift cleanup: status=%d", res.Code)
			}
		})

		return openedShift{
			drawerID: drawer.ID,
			shiftID:  shiftID,
		}
	}

	shiftA := openShift(owner, cashier)
	shiftB := openShift(foreignOwner, foreignCashier)

	// 3. Reject unauthorized order creation and untrusted identity fields.
	orderBody := map[string]any{
		"store_id":        b.id,
		"actor_user_id":   b.cashier.id,
		"idempotency_key": uuid.NewString(),
		"order_type":      "takeaway",
		"items": []map[string]any{
			{
				"product_id": a.productID,
				"quantity":   1,
			},
		},
	}

	expect(
		call(http.MethodPost, orderPath, "", orderBody),
		http.StatusUnauthorized,
	)

	for _, token := range []string{barista, kitchen} {
		expect(
			call(http.MethodPost, orderPath, token, orderBody),
			http.StatusForbidden,
		)
	}

	res = call(http.MethodPost, orderPath, cashier, orderBody)
	expect(res, http.StatusCreated)

	var created struct {
		Order struct {
			ID          uuid.UUID `json:"id"`
			StoreID     uuid.UUID `json:"store_id"`
			TotalAmount int64     `json:"total_amount"`
		} `json:"order"`
	}

	decode(res, &created)

	if created.Order.ID == uuid.Nil ||
		created.Order.StoreID != a.id ||
		created.Order.TotalAmount <= 0 {
		t.Fatal("order did not preserve trusted tenant identity")
	}

	orderID := created.Order.ID

	// 4. Verify RLS directly using the runtime application role.
	expectVisibility := func(
		storeID uuid.UUID,
		query string,
		want int,
	) {
		t.Helper()

		var count int

		inStore(storeID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, query, orderID)
		})

		if count != want {
			t.Fatalf("visible rows=%d, want=%d", count, want)
		}
	}

	// Deliberately omit a store_id predicate to test RLS itself.
	const orderVisibility = `
		SELECT COUNT(*)
		FROM orders
		WHERE id = $1
	`

	expectVisibility(a.id, orderVisibility, 1)
	expectVisibility(b.id, orderVisibility, 0)

	// 5. A foreign catalog product cannot be used in a local order.
	res = call(http.MethodPost, orderPath, cashier, map[string]any{
		"idempotency_key": uuid.NewString(),
		"order_type":      "takeaway",
		"items": []map[string]any{
			{
				"product_id": b.productID,
				"quantity":   1,
			},
		},
	})

	if res.Code != http.StatusNotFound &&
		res.Code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign product was not rejected: %d", res.Code)
	}

	// 6. Cash payment authorization.
	paymentPath := orderPath + "/" + orderID.String() + "/payments"

	paymentBody := map[string]any{
		"idempotency_key":      uuid.NewString(),
		"method":               "cash",
		"cash_tendered_amount": created.Order.TotalAmount,
		"actor_user_id":        b.cashier.id,
		"store_id":             b.id,
		"drawer_id":            shiftA.drawerID,
	}

	expect(
		call(http.MethodPost, paymentPath, "", paymentBody),
		http.StatusUnauthorized,
	)

	for _, token := range []string{barista, kitchen} {
		expect(
			call(http.MethodPost, paymentPath, token, paymentBody),
			http.StatusForbidden,
		)
	}

	// Foreign cashier has a valid session and an active shift,
	// but must not access a different tenant's order.
	foreignPayment := maps.Clone(paymentBody)
	foreignPayment["drawer_id"] = shiftB.drawerID
	expect(
		call(http.MethodPost, paymentPath, foreignCashier, foreignPayment),
		http.StatusNotFound,
	)

	const paymentVisibility = `
		SELECT COUNT(*)
		FROM payments
		WHERE order_id = $1
	`

	const movementVisibility = `
		SELECT COUNT(*)
		FROM cash_movements
		WHERE order_id = $1
	`

	expectVisibility(a.id, paymentVisibility, 0)
	expectVisibility(a.id, movementVisibility, 0)

	// 7. Authenticated cashier identity must override request fields.
	res = call(http.MethodPost, paymentPath, cashier, paymentBody)
	expect(res, http.StatusOK)

	var paid struct {
		OpenDrawer bool `json:"open_drawer"`
		Payment    struct {
			ID         uuid.UUID `json:"id"`
			VerifiedBy uuid.UUID `json:"verified_by_user_id"`
		} `json:"payment"`
	}

	decode(res, &paid)

	if !paid.OpenDrawer ||
		paid.Payment.ID == uuid.Nil ||
		paid.Payment.VerifiedBy != a.cashier.id {
		t.Fatal("payment used an untrusted actor or invalid payment identity")
	}

	expectVisibility(a.id, paymentVisibility, 1)
	expectVisibility(b.id, paymentVisibility, 0)

	expectVisibility(a.id, movementVisibility, 1)
	expectVisibility(b.id, movementVisibility, 0)

	// Verify persisted accounting attribution.
	var movementCount int

	inStore(a.id, func(tx *sqlx.Tx) error {
		return tx.GetContext(ctx, &movementCount, `
			SELECT COUNT(*)
			FROM cash_movements
			WHERE store_id = $1
			  AND order_id = $2
			  AND payment_id = $3
			  AND shift_id = $4
			  AND actor_id = $5
			  AND movement_type = 'sale'
			  AND amount = $6
		`,
			a.id,
			orderID,
			paid.Payment.ID,
			shiftA.shiftID,
			a.cashier.id,
			created.Order.TotalAmount,
		)
	})

	if movementCount != 1 {
		t.Fatal("cash ledger does not match authenticated actor and tenant")
	}

	// 8. Store settings RBAC.
	for _, token := range []string{cashier, barista, kitchen} {
		expect(
			call(http.MethodPatch, settingsPath, token, map[string]bool{
				"cashier_handles_bar": true,
			}),
			http.StatusForbidden,
		)
	}

	expect(
		call(http.MethodGet, settingsPath, cashier, nil),
		http.StatusOK,
	)

	expect(
		call(http.MethodGet, settingsPath, "", nil),
		http.StatusUnauthorized,
	)

	expect(
		call(http.MethodPatch, settingsPath, owner, map[string]any{
			"cashier_max_discount_bps": 20000,
		}),
		http.StatusBadRequest,
	)

	setCashierHandlesBar := func(token string, enabled bool) {
		t.Helper()

		expect(
			call(
				http.MethodPatch,
				settingsPath,
				token,
				map[string]bool{"cashier_handles_bar": enabled},
			),
			http.StatusOK,
		)
	}

	// 9. Verify C3 default and dynamic permission changes.
	setCashierHandlesBar(owner, false)
	setCashierHandlesBar(foreignOwner, false)

	beforeCashier := permissions(cashier)
	beforeBarista := permissions(barista)

	if slices.Contains(beforeCashier, string(rbac.KDSBaristaUpdate)) {
		t.Fatal("cashier already has barista update permission")
	}

	expect(
		call(http.MethodPost, baristaGate, cashier, nil),
		http.StatusForbidden,
	)

	expect(
		call(http.MethodPost, baristaGate, barista, nil),
		http.StatusNoContent,
	)

	setCashierHandlesBar(owner, true)

	afterCashier := permissions(cashier)

	if !slices.Contains(afterCashier, string(rbac.KDSBaristaUpdate)) {
		t.Fatal("C3 toggle did not grant barista update permission")
	}

	if !slices.Contains(afterCashier, string(rbac.AvailabilityToggleBeverage)) ||
		len(afterCashier) != len(beforeCashier)+2 {
		t.Fatal("C3 must add only barista update and beverage availability permissions")
	}

	for _, permission := range beforeCashier {
		if !slices.Contains(afterCashier, permission) {
			t.Fatal("C3 toggle removed an existing cashier permission")
		}
	}

	// No login refresh is required for newly granted permissions.
	expect(
		call(http.MethodPost, baristaGate, cashier, nil),
		http.StatusNoContent,
	)

	// The toggle must not widen other roles or tenants.
	afterBarista := permissions(barista)

	slices.Sort(beforeBarista)
	slices.Sort(afterBarista)

	if !slices.Equal(beforeBarista, afterBarista) ||
		slices.Contains(afterBarista, string(rbac.OrderPOSCreate)) {
		t.Fatal("C3 unexpectedly changed barista permissions")
	}

	if slices.Contains(
		permissions(foreignCashier),
		string(rbac.KDSBaristaUpdate),
	) {
		t.Fatal("C3 grant leaked into another tenant")
	}

	expect(
		call(http.MethodPost, baristaGate, foreignCashier, nil),
		http.StatusForbidden,
	)

	expect(
		call(http.MethodPost, baristaGate, kitchen, nil),
		http.StatusForbidden,
	)

	// 10. Revocation takes effect immediately with the existing token.
	setCashierHandlesBar(owner, false)

	revoked := permissions(cashier)

	if slices.Contains(revoked, string(rbac.KDSBaristaUpdate)) {
		t.Fatal("revoked barista permission remains active")
	}

	slices.Sort(beforeCashier)
	slices.Sort(revoked)

	if !slices.Equal(beforeCashier, revoked) {
		t.Fatal("revoking C3 did not restore the original permissions")
	}

	expect(
		call(http.MethodPost, baristaGate, cashier, nil),
		http.StatusForbidden,
	)
}
