package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	iteration4aTimeout = 3 * time.Minute

	iteration4aPIN       = "482913"
	iteration4aJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	iteration4aVariantPrice       int64 = 18_000
	iteration4aOatmilkDelta       int64 = 5_000
	iteration4aInitialNoMilkDelta int64 = -2_000
	iteration4aUpdatedNoMilkDelta int64 = -3_000
)

// TestIteration4aIntegration verifies modifier management, pricing,
// modifier graph integrity, quote calculation, and stale quote protection.
//
// Coverage includes:
//
//   - Role-based access control for catalog management and POS quotes.
//   - Modifier group and option creation.
//   - Case-insensitive modifier group uniqueness.
//   - Positive and negative modifier price adjustments.
//   - Modifier price-change audit persistence.
//   - Single-level child modifier groups and cycle prevention.
//   - Product-to-modifier-group associations.
//   - POS and public quote consistency.
//   - Expected-total conflict detection.
//   - Quote fingerprint validation.
//   - Compensating price changes that preserve the final total.
//   - Rejection of archived modifier groups.
//
// Each execution creates an independent tenant with synthetic staff
// accounts and catalog fixtures.
//
// Run only against a dedicated integration database with all required
// migrations applied. Never use production database credentials.
func TestIteration4aIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("Iteration 4a integration database is not configured")

	case dsn == "" || migratorDSN == "":
		t.Fatal(
			"both TEST_APP_DATABASE_URL and " +
				"TEST_MIGRATOR_DATABASE_URL must be configured",
		)

	case dsn == migratorDSN:
		t.Fatal("application and migrator DSNs must be distinct")
	}

	ctx, cancel := context.WithTimeout(t.Context(), iteration4aTimeout)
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

	assertIteration4aDatabaseRoles(t, ctx, db, migratorDB)

	suffix := uuid.NewString()[:8]
	slug := "iteration4a-" + suffix

	ownerEmail := "owner.4a." + suffix + "@cassy.example"
	cashierEmail := "cashier.4a." + suffix + "@cassy.example"
	baristaEmail := "barista.4a." + suffix + "@cassy.example"
	kitchenEmail := "kitchen.4a." + suffix + "@cassy.example"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Iteration 4A",
			OwnerName:  "Pemilik Iteration 4A",
			OwnerEmail: ownerEmail,
			PIN:        iteration4aPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap integration tenant: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("bootstrap returned invalid fixture identifiers")
	}

	inStore := func(tb testing.TB, fn func(tx *sqlx.Tx) error) {
		tb.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			tb.Fatalf("tenant transaction failed: %v", err)
		}
	}

	staffFixtures := []struct {
		email string
		name  string
		role  string
	}{
		{
			email: cashierEmail,
			name:  "Kasir Iteration 4A",
			role:  "cashier",
		},
		{
			email: baristaEmail,
			name:  "Barista Iteration 4A",
			role:  "barista",
		},
		{
			email: kitchenEmail,
			name:  "Dapur Iteration 4A",
			role:  "kitchen",
		},
	}

	inStore(t, func(tx *sqlx.Tx) error {
		for _, staff := range staffFixtures {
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
					$3,
					$4,
					$5,
					pin_hash,
					true,
					NOW()
				FROM users
				WHERE store_id = $1
				  AND id = $2`,
				storeID,
				ownerID,
				staff.email,
				staff.name,
				staff.role,
			)
			if err != nil {
				return fmt.Errorf("insert %s fixture: %w", staff.role, err)
			}

			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}

			if affected != 1 {
				return fmt.Errorf(
					"expected one %s fixture, inserted %d",
					staff.role,
					affected,
				)
			}
		}

		return nil
	})

	previousGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)

	t.Cleanup(func() {
		gin.SetMode(previousGinMode)
	})

	authSvc := service.NewAuthService(
		db,
		postgres.NewAuthRepository(),
		iteration4aJWTSecret,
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
	ch := handler.NewCatalogHandler(service.NewCatalogService(db))

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

	pos := handler.NewPOSHandler(
		service.NewOrderService(db, orderRepo),
		service.NewPaymentService(db, paymentRepo, orderRepo, nil),
		service.NewSettingsService(db),
	)

	router := gin.New()

	router.POST("/login", ah.Login)

	router.GET(
		"/pos/catalog",
		ah.RequireStaff(),
		ch.StaffCatalog,
	)

	router.GET(
		"/public/stores/:slug/catalog",
		ch.PublicCatalog,
	)

	router.POST(
		"/public/stores/:slug/orders/quote",
		pos.PublicQuoteOrder,
	)

	manage := ah.RequirePermission(rbac.CatalogManage)

	router.POST("/catalog/products", manage, ch.CreateProduct)

	router.PATCH(
		"/catalog/variants/:id",
		manage,
		ch.UpdateVariant,
	)

	router.POST(
		"/catalog/modifier-groups",
		manage,
		ch.CreateModifierGroup,
	)

	router.GET(
		"/catalog/modifier-groups",
		manage,
		ch.ListModifierGroups,
	)

	router.GET(
		"/catalog/modifier-groups/:id",
		manage,
		ch.GetModifierGroup,
	)

	router.PATCH(
		"/catalog/modifier-groups/:id",
		manage,
		ch.UpdateModifierGroup,
	)

	router.DELETE(
		"/catalog/modifier-groups/:id",
		manage,
		ch.ArchiveModifierGroup,
	)

	router.POST(
		"/catalog/products/:id/modifier-groups",
		manage,
		ch.AttachModifierGroupToProduct,
	)

	router.DELETE(
		"/catalog/products/:id/modifier-groups/:group_id",
		manage,
		ch.DetachModifierGroupFromProduct,
	)

	router.POST(
		"/catalog/modifier-groups/:id/options",
		manage,
		ch.CreateModifierOption,
	)

	router.PATCH(
		"/catalog/modifier-groups/:id/options/:option_id",
		manage,
		ch.UpdateModifierOption,
	)

	router.DELETE(
		"/catalog/modifier-groups/:id/options/:option_id",
		manage,
		ch.ArchiveModifierOption,
	)

	router.POST(
		"/catalog/modifier-options/:id/child-groups",
		manage,
		ch.AttachChildGroupToOption,
	)

	router.DELETE(
		"/catalog/modifier-options/:id/child-groups/:group_id",
		manage,
		ch.DetachChildGroupFromOption,
	)

	router.POST(
		"/pos/orders/quote",
		ah.RequirePermission(rbac.OrderPOSCreate),
		pos.QuoteOrder,
	)

	router.POST(
		"/pos/orders",
		ah.RequirePermission(rbac.OrderPOSCreate),
		pos.CreateOrder,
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

		req := httptest.NewRequest(method, path, &buf).WithContext(ctx)
		req.Header.Set("Accept", "application/json")

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)

		return recorder
	}

	login := func(tb testing.TB, email string) string {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			"/login",
			"",
			map[string]string{
				"store_slug": slug,
				"email":      email,
				"pin":        iteration4aPIN,
			},
		)

		assertIteration4aStatus(tb, res, http.StatusOK)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decodeIteration4aResponse(tb, res, &session)

		if strings.TrimSpace(session.AccessToken) == "" {
			tb.Fatal("login returned an empty access token")
		}

		return session.AccessToken
	}

	owner := login(t, ownerEmail)
	cashier := login(t, cashierEmail)
	barista := login(t, baristaEmail)
	kitchen := login(t, kitchenEmail)

	const (
		modifierGroupsPath = "/catalog/modifier-groups"
		productsPath       = "/catalog/products"
		posQuotePath       = "/pos/orders/quote"
		posOrdersPath      = "/pos/orders"
	)

	publicQuotePath := "/public/stores/" + slug + "/orders/quote"

	createGroup := func(
		tb testing.TB,
		name string,
		required bool,
	) uuid.UUID {
		tb.Helper()

		minSelect := 0
		if required {
			minSelect = 1
		}

		res := call(
			tb,
			http.MethodPost,
			modifierGroupsPath,
			owner,
			map[string]any{
				"name":           name,
				"selection_type": "single",
				"is_required":    required,
				"min_select":     minSelect,
				"max_select":     1,
				"display_order":  1,
			},
		)

		assertIteration4aStatus(tb, res, http.StatusCreated)

		var group struct {
			ID   uuid.UUID `json:"id"`
			Name string    `json:"name"`
		}

		decodeIteration4aResponse(tb, res, &group)

		if group.ID == uuid.Nil || group.Name != name {
			tb.Fatal("unexpected modifier group response")
		}

		return group.ID
	}

	createOption := func(
		tb testing.TB,
		groupID uuid.UUID,
		name string,
		priceDelta int64,
	) uuid.UUID {
		tb.Helper()

		res := call(
			tb,
			http.MethodPost,
			modifierGroupsPath+"/"+groupID.String()+"/options",
			owner,
			map[string]any{
				"name":         name,
				"price_delta":  priceDelta,
				"is_available": true,
				"max_quantity": 1,
			},
		)

		assertIteration4aStatus(tb, res, http.StatusCreated)

		var option struct {
			ID         uuid.UUID `json:"id"`
			PriceDelta int64     `json:"price_delta"`
		}

		decodeIteration4aResponse(tb, res, &option)

		if option.ID == uuid.Nil {
			tb.Fatal("modifier option returned an invalid identifier")
		}

		if option.PriceDelta != priceDelta {
			tb.Fatalf(
				"modifier price delta = %d, want %d",
				option.PriceDelta,
				priceDelta,
			)
		}

		return option.ID
	}

	updateOptionPrice := func(
		tb testing.TB,
		groupID uuid.UUID,
		optionID uuid.UUID,
		priceDelta int64,
	) {
		tb.Helper()

		res := call(
			tb,
			http.MethodPatch,
			modifierGroupsPath+"/"+groupID.String()+
				"/options/"+optionID.String(),
			owner,
			map[string]any{
				"price_delta": priceDelta,
			},
		)

		assertIteration4aStatus(tb, res, http.StatusOK)
	}

	updateVariantPrice := func(
		tb testing.TB,
		variantID uuid.UUID,
		price int64,
	) {
		tb.Helper()

		res := call(
			tb,
			http.MethodPatch,
			"/catalog/variants/"+variantID.String(),
			owner,
			map[string]any{
				"price": price,
			},
		)

		assertIteration4aStatus(tb, res, http.StatusOK)
	}

	attachChildGroup := func(
		tb testing.TB,
		optionID uuid.UUID,
		groupID uuid.UUID,
	) *httptest.ResponseRecorder {
		tb.Helper()

		return call(
			tb,
			http.MethodPost,
			"/catalog/modifier-options/"+optionID.String()+"/child-groups",
			owner,
			map[string]any{
				"child_group_id": groupID,
				"display_order":  1,
			},
		)
	}

	readOrderCount := func(tb testing.TB) int64 {
		tb.Helper()

		var count int64

		inStore(tb, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&count,
				`SELECT COUNT(*)
				 FROM orders
				 WHERE store_id = $1`,
				storeID,
			)
		})

		return count
	}

	readPriceAuditCount := func(
		tb testing.TB,
		referenceID uuid.UUID,
	) int64 {
		tb.Helper()

		var count int64

		inStore(tb, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&count,
				`SELECT COUNT(*)
				 FROM audit_logs
				 WHERE store_id = $1
				   AND action = 'PRICE_CHANGE'
				   AND reference_id = $2`,
				storeID,
				referenceID,
			)
		})

		return count
	}

	var (
		groupID   uuid.UUID
		optOatID  uuid.UUID
		optNoneID uuid.UUID
		productID uuid.UUID
		variantID uuid.UUID
	)

	// Use the same order type and item structure for quote and order
	// creation so fingerprint comparisons remain meaningful.
	newItems := func(
		quantity int,
		optionID uuid.UUID,
	) []map[string]any {
		item := map[string]any{
			"product_id": productID,
			"variant_id": variantID,
			"quantity":   quantity,
		}

		if optionID != uuid.Nil {
			item["modifiers"] = []map[string]any{
				{
					"option_id": optionID,
					"quantity":  1,
				},
			}
		}

		return []map[string]any{item}
	}

	newQuotePayload := func(
		quantity int,
		optionID uuid.UUID,
	) map[string]any {
		return map[string]any{
			"order_type": "takeaway",
			"items":      newItems(quantity, optionID),
		}
	}

	newOrderPayload := func(
		quantity int,
		optionID uuid.UUID,
	) map[string]any {
		payload := newQuotePayload(quantity, optionID)
		payload["idempotency_key"] = "iteration4a-" + uuid.NewString()

		return payload
	}

	readQuote := func(
		tb testing.TB,
		path string,
		token string,
		payload map[string]any,
	) service.OrderQuoteResult {
		tb.Helper()

		res := call(tb, http.MethodPost, path, token, payload)

		assertIteration4aStatus(tb, res, http.StatusOK)

		var quote service.OrderQuoteResult

		decodeIteration4aResponse(tb, res, &quote)

		if quote.TotalAmount < 0 || quote.SubtotalAmount < 0 {
			tb.Fatal("quote returned a negative monetary total")
		}

		return quote
	}

	t.Run("RBAC_CashierDeniedModifierManage", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			modifierGroupsPath,
			cashier,
			map[string]any{
				"name":           "Level Pedas " + suffix,
				"selection_type": "single",
				"min_select":     0,
				"max_select":     1,
			},
		)

		assertIteration4aStatus(t, res, http.StatusForbidden)
	})

	if !t.Run("CreateModifierGroup", func(t *testing.T) {
		groupName := "Pilihan Susu " + suffix

		groupID = createGroup(t, groupName, true)

		res := call(
			t,
			http.MethodPost,
			modifierGroupsPath,
			owner,
			map[string]any{
				"name":           strings.ToLower(groupName),
				"selection_type": "single",
				"is_required":    true,
				"min_select":     1,
				"max_select":     1,
			},
		)

		assertIteration4aStatus(t, res, http.StatusConflict)

		res = call(
			t,
			http.MethodGet,
			modifierGroupsPath+"/"+groupID.String(),
			owner,
			nil,
		)

		assertIteration4aStatus(t, res, http.StatusOK)

		res = call(
			t,
			http.MethodGet,
			modifierGroupsPath,
			owner,
			nil,
		)

		assertIteration4aStatus(t, res, http.StatusOK)
	}) {
		return
	}

	if !t.Run("CreateModifierOptionsWithNegativeDelta", func(t *testing.T) {
		optOatID = createOption(
			t,
			groupID,
			"Oatmilk",
			iteration4aOatmilkDelta,
		)

		optNoneID = createOption(
			t,
			groupID,
			"Tanpa Susu",
			iteration4aInitialNoMilkDelta,
		)

		if optOatID == optNoneID {
			t.Fatal("modifier options returned duplicate identifiers")
		}

		auditsBefore := readPriceAuditCount(t, optNoneID)

		updateOptionPrice(
			t,
			groupID,
			optNoneID,
			iteration4aUpdatedNoMilkDelta,
		)

		if got := readPriceAuditCount(t, optNoneID); got != auditsBefore+1 {
			t.Fatalf(
				"modifier price-change audit delta = %d, want 1",
				got-auditsBefore,
			)
		}

		var persistedDelta int64

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&persistedDelta,
				`SELECT price_delta
				 FROM modifier_options
				 WHERE store_id = $1
				   AND id = $2`,
				storeID,
				optNoneID,
			)
		})

		if persistedDelta != iteration4aUpdatedNoMilkDelta {
			t.Fatalf(
				"persisted price delta = %d, want %d",
				persistedDelta,
				iteration4aUpdatedNoMilkDelta,
			)
		}
	}) {
		return
	}

	if !t.Run("SubAddonDepth1AndCyclePrevention", func(t *testing.T) {
		childGroupID := createGroup(
			t,
			"Brand Oatmilk "+suffix,
			false,
		)

		childOptionID := createOption(
			t,
			childGroupID,
			"Oatmilk Original",
			0,
		)

		grandchildGroupID := createGroup(
			t,
			"Sub-addon Tambahan "+suffix,
			false,
		)

		res := attachChildGroup(t, optOatID, childGroupID)

		assertIteration4aStatus(t, res, http.StatusNoContent)

		if res.Body.Len() != 0 {
			t.Fatal("HTTP 204 must not contain a response body")
		}

		t.Run("RejectDirectCycle", func(t *testing.T) {
			res := attachChildGroup(t, optOatID, groupID)

			assertIteration4aStatus(
				t,
				res,
				http.StatusUnprocessableEntity,
			)
		})

		t.Run("RejectIndirectCycle", func(t *testing.T) {
			res := attachChildGroup(t, childOptionID, groupID)

			assertIteration4aStatus(
				t,
				res,
				http.StatusUnprocessableEntity,
			)
		})

		t.Run("RejectDepthGreaterThanOne", func(t *testing.T) {
			res := attachChildGroup(
				t,
				childOptionID,
				grandchildGroupID,
			)

			assertIteration4aStatus(
				t,
				res,
				http.StatusUnprocessableEntity,
			)
		})
	}) {
		return
	}

	if !t.Run("CreateProductAndAttachGroup", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			productsPath,
			owner,
			map[string]any{
				"name":         "Americano " + suffix,
				"description":  "Kopi espresso segar",
				"product_type": "prepared",
				"prep_station": "bar",
				"variants": []map[string]any{
					{
						"name":       "Reguler",
						"sku":        "AME-4A-" + strings.ToUpper(suffix),
						"price":      iteration4aVariantPrice,
						"is_default": true,
					},
				},
			},
		)

		assertIteration4aStatus(t, res, http.StatusCreated)

		var product struct {
			ID       uuid.UUID `json:"id"`
			Variants []struct {
				ID        uuid.UUID `json:"id"`
				Price     int64     `json:"price"`
				IsDefault bool      `json:"is_default"`
			} `json:"variants"`
		}

		decodeIteration4aResponse(t, res, &product)

		if product.ID == uuid.Nil {
			t.Fatal("product returned an invalid identifier")
		}

		if len(product.Variants) != 1 {
			t.Fatalf(
				"variant count = %d, want 1",
				len(product.Variants),
			)
		}

		variant := product.Variants[0]

		if variant.ID == uuid.Nil {
			t.Fatal("variant returned an invalid identifier")
		}

		if !variant.IsDefault || variant.Price != iteration4aVariantPrice {
			t.Fatal("unexpected default variant")
		}

		productID = product.ID
		variantID = variant.ID

		res = call(
			t,
			http.MethodPost,
			productsPath+"/"+productID.String()+"/modifier-groups",
			owner,
			map[string]any{
				"group_id":      groupID,
				"display_order": 1,
			},
		)

		assertIteration4aStatus(t, res, http.StatusNoContent)
	}) {
		return
	}

	t.Run("RBAC_BaristaAndKitchenDeniedPOSQuote", func(t *testing.T) {
		tests := []struct {
			name  string
			token string
		}{
			{
				name:  "barista",
				token: barista,
			},
			{
				name:  "kitchen",
				token: kitchen,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				res := call(
					t,
					http.MethodPost,
					posQuotePath,
					tt.token,
					newQuotePayload(1, optNoneID),
				)

				assertIteration4aStatus(t, res, http.StatusForbidden)
			})
		}
	})

	t.Run("QuoteAPI_POSAndPublic", func(t *testing.T) {
		tests := []struct {
			name          string
			optionID      uuid.UUID
			quantity      int
			wantUnitPrice int64
		}{
			{
				name:          "negative_modifier_delta",
				optionID:      optNoneID,
				quantity:      2,
				wantUnitPrice: iteration4aVariantPrice + iteration4aUpdatedNoMilkDelta,
			},
			{
				name:          "positive_modifier_delta",
				optionID:      optOatID,
				quantity:      2,
				wantUnitPrice: iteration4aVariantPrice + iteration4aOatmilkDelta,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ordersBefore := readOrderCount(t)

				payload := newQuotePayload(tt.quantity, tt.optionID)

				posQuote := readQuote(
					t,
					posQuotePath,
					cashier,
					payload,
				)

				wantSubtotal := int64(tt.quantity) * tt.wantUnitPrice

				if posQuote.SubtotalAmount != wantSubtotal {
					t.Fatalf(
						"POS subtotal = %d, want %d",
						posQuote.SubtotalAmount,
						wantSubtotal,
					)
				}

				if len(posQuote.Lines) != 1 {
					t.Fatalf(
						"quote line count = %d, want 1",
						len(posQuote.Lines),
					)
				}

				if posQuote.Lines[0].UnitSnapshotPrice != tt.wantUnitPrice {
					t.Errorf(
						"unit snapshot price = %d, want %d",
						posQuote.Lines[0].UnitSnapshotPrice,
						tt.wantUnitPrice,
					)
				}

				publicQuote := readQuote(
					t,
					publicQuotePath,
					"",
					payload,
				)

				if publicQuote.SubtotalAmount != posQuote.SubtotalAmount {
					t.Error("public and POS quote subtotals differ")
				}

				if publicQuote.TotalAmount != posQuote.TotalAmount {
					t.Errorf(
						"public total = %d, POS total = %d",
						publicQuote.TotalAmount,
						posQuote.TotalAmount,
					)
				}

				if got := readOrderCount(t); got != ordersBefore {
					t.Fatal("quote endpoint unexpectedly created an order")
				}
			})
		}
	})

	t.Run("ExpectedTotal_409QuoteChanged", func(t *testing.T) {
		quote := readQuote(
			t,
			posQuotePath,
			cashier,
			newQuotePayload(1, optNoneID),
		)

		ordersBefore := readOrderCount(t)

		payload := newOrderPayload(1, optNoneID)
		payload["expected_total"] = quote.TotalAmount + 1

		res := call(
			t,
			http.MethodPost,
			posOrdersPath,
			cashier,
			payload,
		)

		assertIteration4aStatus(t, res, http.StatusConflict)

		var conflict struct {
			Code        string                   `json:"code"`
			ActualTotal int64                    `json:"actual_total"`
			Quote       service.OrderQuoteResult `json:"quote"`
		}

		decodeIteration4aResponse(t, res, &conflict)

		if conflict.Code != "QUOTE_CHANGED" {
			t.Fatalf(
				"error code = %q, want QUOTE_CHANGED",
				conflict.Code,
			)
		}

		if conflict.ActualTotal != quote.TotalAmount {
			t.Errorf(
				"actual total = %d, want %d",
				conflict.ActualTotal,
				quote.TotalAmount,
			)
		}

		if conflict.Quote.TotalAmount != conflict.ActualTotal {
			t.Fatal("conflict quote does not match the actual total")
		}

		if got := readOrderCount(t); got != ordersBefore {
			t.Fatal("rejected quote created an order")
		}

		// The accepted quote represents a corrected request.
		// Use a new idempotency key because the request payload changed.
		acceptedPayload := newOrderPayload(1, optNoneID)
		acceptedPayload["expected_total"] = conflict.ActualTotal

		res = call(
			t,
			http.MethodPost,
			posOrdersPath,
			cashier,
			acceptedPayload,
		)

		assertIteration4aStatus(t, res, http.StatusCreated)

		var created struct {
			Order struct {
				ID          uuid.UUID `json:"id"`
				TotalAmount int64     `json:"total_amount"`
			} `json:"order"`
		}

		decodeIteration4aResponse(t, res, &created)

		if created.Order.ID == uuid.Nil {
			t.Fatal("order returned an invalid identifier")
		}

		if created.Order.TotalAmount != conflict.ActualTotal {
			t.Errorf(
				"created total = %d, want %d",
				created.Order.TotalAmount,
				conflict.ActualTotal,
			)
		}

		if got := readOrderCount(t); got != ordersBefore+1 {
			t.Fatal("accepted quote must create exactly one order")
		}
	})

	t.Run("QuoteFingerprint_MatchingFingerprintAccepted", func(t *testing.T) {
		quote := readQuote(
			t,
			posQuotePath,
			cashier,
			newQuotePayload(1, optNoneID),
		)

		assertIteration4aFingerprint(t, quote.QuoteFingerprint)

		repeatedQuote := readQuote(
			t,
			posQuotePath,
			cashier,
			newQuotePayload(1, optNoneID),
		)

		if repeatedQuote.QuoteFingerprint != quote.QuoteFingerprint {
			t.Fatal("unchanged quote inputs produced different fingerprints")
		}

		payload := newOrderPayload(1, optNoneID)
		payload["expected_total"] = quote.TotalAmount
		payload["expected_quote_fingerprint"] = quote.QuoteFingerprint

		ordersBefore := readOrderCount(t)

		res := call(
			t,
			http.MethodPost,
			posOrdersPath,
			cashier,
			payload,
		)

		assertIteration4aStatus(t, res, http.StatusCreated)

		if got := readOrderCount(t); got != ordersBefore+1 {
			t.Fatal("matching fingerprint must create exactly one order")
		}
	})

	t.Run("QuoteFingerprint_CompensatingPriceChangeConflict", func(t *testing.T) {
		const priceAdjustment int64 = 1_000

		initialQuote := readQuote(
			t,
			posQuotePath,
			cashier,
			newQuotePayload(1, optNoneID),
		)

		assertIteration4aFingerprint(t, initialQuote.QuoteFingerprint)

		if initialQuote.SubtotalAmount !=
			iteration4aVariantPrice+iteration4aUpdatedNoMilkDelta {
			t.Fatal("unexpected initial subtotal")
		}

		// Increase the variant price by Rp1.000 and reduce the
		// modifier price by Rp1.000.
		//
		// Before:
		//   Rp18.000 - Rp3.000 = Rp15.000
		//
		// After:
		//   Rp19.000 - Rp4.000 = Rp15.000
		//
		// The total remains unchanged, but the underlying price
		// components have changed. The fingerprint must detect this.
		updateVariantPrice(
			t,
			variantID,
			iteration4aVariantPrice+priceAdjustment,
		)

		updateOptionPrice(
			t,
			groupID,
			optNoneID,
			iteration4aUpdatedNoMilkDelta-priceAdjustment,
		)

		currentQuote := readQuote(
			t,
			posQuotePath,
			cashier,
			newQuotePayload(1, optNoneID),
		)

		assertIteration4aFingerprint(t, currentQuote.QuoteFingerprint)

		if currentQuote.SubtotalAmount != initialQuote.SubtotalAmount {
			t.Fatalf(
				"compensating price change altered subtotal: %d -> %d",
				initialQuote.SubtotalAmount,
				currentQuote.SubtotalAmount,
			)
		}

		if currentQuote.TotalAmount != initialQuote.TotalAmount {
			t.Fatalf(
				"compensating price change altered total: %d -> %d",
				initialQuote.TotalAmount,
				currentQuote.TotalAmount,
			)
		}

		if currentQuote.QuoteFingerprint == initialQuote.QuoteFingerprint {
			t.Fatal("price component changes must invalidate the fingerprint")
		}

		ordersBefore := readOrderCount(t)

		payload := newOrderPayload(1, optNoneID)
		payload["expected_total"] = initialQuote.TotalAmount
		payload["expected_quote_fingerprint"] = initialQuote.QuoteFingerprint

		res := call(
			t,
			http.MethodPost,
			posOrdersPath,
			cashier,
			payload,
		)

		assertIteration4aStatus(t, res, http.StatusConflict)

		var conflict struct {
			Code                string `json:"code"`
			ExpectedFingerprint string `json:"expected_fingerprint"`
			ActualFingerprint   string `json:"actual_fingerprint"`
		}

		decodeIteration4aResponse(t, res, &conflict)

		if conflict.Code != "QUOTE_CHANGED" {
			t.Fatalf(
				"error code = %q, want QUOTE_CHANGED",
				conflict.Code,
			)
		}

		if conflict.ExpectedFingerprint != initialQuote.QuoteFingerprint {
			t.Error("conflict returned an unexpected expected fingerprint")
		}

		if conflict.ActualFingerprint != currentQuote.QuoteFingerprint {
			t.Error("conflict returned an unexpected actual fingerprint")
		}

		if got := readOrderCount(t); got != ordersBefore {
			t.Fatal("stale fingerprint created an order")
		}

		acceptedPayload := newOrderPayload(1, optNoneID)
		acceptedPayload["expected_total"] = currentQuote.TotalAmount
		acceptedPayload["expected_quote_fingerprint"] = currentQuote.QuoteFingerprint

		res = call(
			t,
			http.MethodPost,
			posOrdersPath,
			cashier,
			acceptedPayload,
		)

		assertIteration4aStatus(t, res, http.StatusCreated)

		if got := readOrderCount(t); got != ordersBefore+1 {
			t.Fatal("accepted refreshed quote must create exactly one order")
		}
	})

	t.Run("ModifierGraph_ArchivedProtection", func(t *testing.T) {
		archivedGroupID := createGroup(
			t,
			"Archived Group "+suffix,
			false,
		)

		res := call(
			t,
			http.MethodDelete,
			modifierGroupsPath+"/"+archivedGroupID.String(),
			owner,
			nil,
		)

		assertIteration4aStatus(t, res, http.StatusNoContent)

		if res.Body.Len() != 0 {
			t.Fatal("HTTP 204 must not contain a response body")
		}

		tests := []struct {
			name string
			path string
			body map[string]any
		}{
			{
				name: "attach_archived_group_to_product",
				path: productsPath + "/" + productID.String() +
					"/modifier-groups",
				body: map[string]any{
					"group_id": archivedGroupID,
				},
			},
			{
				name: "create_option_in_archived_group",
				path: modifierGroupsPath + "/" + archivedGroupID.String() +
					"/options",
				body: map[string]any{
					"name":         "Invalid Option",
					"price_delta":  int64(0),
					"is_available": true,
					"max_quantity": 1,
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				res := call(
					t,
					http.MethodPost,
					tt.path,
					owner,
					tt.body,
				)

				switch res.Code {
				case http.StatusNotFound, http.StatusBadRequest:
					// Preserve the existing accepted error contract
					// until the canonical API status is established.
				default:
					t.Fatalf(
						"HTTP status = %d, want 404 or 400",
						res.Code,
					)
				}
			})
		}
	})
}

// assertIteration4aDatabaseRoles verifies the effective PostgreSQL roles.
//
// This is a prerequisite check, not a complete RLS security test.
// Matching database names do not prove that the connections target
// the same PostgreSQL instance or a dedicated test environment.
func assertIteration4aDatabaseRoles(
	t testing.TB,
	ctx context.Context,
	appDB *sqlx.DB,
	migratorDB *sqlx.DB,
) {
	t.Helper()

	type databaseRole struct {
		Name      string `db:"role_name"`
		Superuser bool   `db:"rolsuper"`
		BypassRLS bool   `db:"rolbypassrls"`
	}

	const roleQuery = `
		SELECT
			rolname AS role_name,
			rolsuper,
			rolbypassrls
		FROM pg_roles
		WHERE rolname = current_user`

	var appRole databaseRole

	if err := appDB.GetContext(ctx, &appRole, roleQuery); err != nil {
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

	var migratorRole databaseRole

	if err := migratorDB.GetContext(ctx, &migratorRole, roleQuery); err != nil {
		t.Fatal("failed to inspect migration database role")
	}

	if migratorRole.Name != "cassy_migrator" {
		t.Fatalf(
			"unexpected migration database role: %q",
			migratorRole.Name,
		)
	}

	if migratorRole.Superuser {
		t.Fatal("migration database role must not be a superuser")
	}

	var appDatabase string
	var migratorDatabase string

	if err := appDB.GetContext(
		ctx,
		&appDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect application database name")
	}

	if err := migratorDB.GetContext(
		ctx,
		&migratorDatabase,
		`SELECT current_database()`,
	); err != nil {
		t.Fatal("failed to inspect migration database name")
	}

	if appDatabase != migratorDatabase {
		t.Fatal("application and migrator database names do not match")
	}
}

func assertIteration4aFingerprint(t testing.TB, fingerprint string) {
	t.Helper()

	const prefix = "qf_"

	if !strings.HasPrefix(fingerprint, prefix) ||
		len(fingerprint) <= len(prefix) ||
		strings.TrimSpace(fingerprint) != fingerprint {
		t.Fatal("invalid quote fingerprint")
	}
}

func decodeIteration4aResponse(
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

func assertIteration4aStatus(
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
			"HTTP status = %d, want %d; response is not valid JSON",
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
