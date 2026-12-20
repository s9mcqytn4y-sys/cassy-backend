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
	catalogIntegrationTimeout = 3 * time.Minute

	catalogIntegrationPIN = "482913"

	catalogIntegrationJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	catalogRegularPrice      int64 = 28_000
	catalogLargePrice        int64 = 34_000
	catalogUpdatedLargePrice int64 = 36_000
)

// TestCatalogIntegration covers catalog C1-C3 over HTTP against PostgreSQL.
//
// Coverage includes:
//
//   - Staff and public catalog read models.
//   - ETag conditional requests and cache invalidation.
//   - Structured validation and conflict responses.
//   - Catalog management permissions.
//   - Station-specific availability management.
//   - SKU normalization.
//   - Variant-authoritative pricing under ADR-004.
//   - Price-change audit persistence.
//   - Product and variant archiving.
//
// Each execution creates an independent tenant with synthetic accounts
// and catalog fixtures.
//
// Run only against a dedicated integration database with the complete
// migration chain applied. Never use production database credentials.
func TestCatalogIntegration(t *testing.T) {
	dsn := strings.TrimSpace(
		os.Getenv("TEST_APP_DATABASE_URL"),
	)

	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("catalog integration database is not configured")

	case dsn == "" || migratorDSN == "":
		t.Fatal(
			"both TEST_APP_DATABASE_URL and " +
				"TEST_MIGRATOR_DATABASE_URL must be configured",
		)

	case dsn == migratorDSN:
		t.Fatal("application and migrator DSNs must be distinct")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		catalogIntegrationTimeout,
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

	assertCatalogIntegrationDatabaseRoles(
		t,
		ctx,
		db,
		migratorDB,
	)

	suffix := uuid.NewString()[:8]
	slug := "catalog-" + suffix

	ownerEmail := "owner.catalog." + suffix + "@cassy.example"
	cashierEmail := "cashier.catalog." + suffix + "@cassy.example"
	baristaEmail := "barista.catalog." + suffix + "@cassy.example"
	kitchenEmail := "kitchen.catalog." + suffix + "@cassy.example"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Katalog",
			OwnerName:  "Pemilik Katalog",
			OwnerEmail: ownerEmail,
			PIN:        catalogIntegrationPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap catalog tenant: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("bootstrap returned invalid fixture identifiers")
	}

	inStore := func(
		tb testing.TB,
		fn func(tx *sqlx.Tx) error,
	) {
		tb.Helper()

		if err := database.WithTenantTx(
			ctx,
			db,
			storeID,
			fn,
		); err != nil {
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
			name:  "Kasir Katalog",
			role:  "cashier",
		},
		{
			email: baristaEmail,
			name:  "Barista Katalog",
			role:  "barista",
		},
		{
			email: kitchenEmail,
			name:  "Dapur Katalog",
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
				return fmt.Errorf(
					"insert %s fixture: %w",
					staff.role,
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
		catalogIntegrationJWTSecret,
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

	ch := handler.NewCatalogHandler(
		service.NewCatalogService(db),
	)

	orderRepo := postgres.NewOrderRepository()
	paymentRepo := postgres.NewPaymentRepository()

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

	manage := ah.RequirePermission(rbac.CatalogManage)

	router.POST(
		"/catalog/categories",
		manage,
		ch.CreateCategory,
	)

	router.POST(
		"/catalog/products",
		manage,
		ch.CreateProduct,
	)

	router.DELETE(
		"/catalog/products/:id",
		manage,
		ch.ArchiveProduct,
	)

	router.PATCH(
		"/catalog/products/:id/availability",
		ah.RequireStaff(),
		ch.SetAvailability,
	)

	router.PATCH(
		"/catalog/variants/:id",
		manage,
		ch.UpdateVariant,
	)

	router.DELETE(
		"/catalog/variants/:id",
		manage,
		ch.ArchiveVariant,
	)

	router.POST(
		"/pos/orders",
		ah.RequirePermission(rbac.OrderPOSCreate),
		pos.CreateOrder,
	)

	callRaw := func(
		tb testing.TB,
		method string,
		path string,
		token string,
		body []byte,
		headers http.Header,
	) *httptest.ResponseRecorder {
		tb.Helper()

		req := httptest.NewRequest(
			method,
			path,
			bytes.NewReader(body),
		).WithContext(ctx)

		req.Header.Set("Accept", "application/json")

		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		for key, values := range headers {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}

		recorder := httptest.NewRecorder()

		router.ServeHTTP(recorder, req)

		return recorder
	}

	call := func(
		tb testing.TB,
		method string,
		path string,
		token string,
		body any,
		headers http.Header,
	) *httptest.ResponseRecorder {
		tb.Helper()

		var raw []byte

		if body != nil {
			var err error

			raw, err = json.Marshal(body)
			if err != nil {
				tb.Fatalf("encode request body: %v", err)
			}
		}

		return callRaw(
			tb,
			method,
			path,
			token,
			raw,
			headers,
		)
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
				"pin":        catalogIntegrationPIN,
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			tb,
			res,
			http.StatusOK,
		)

		var session struct {
			AccessToken string `json:"access_token"`
		}

		decodeCatalogIntegrationResponse(
			tb,
			res,
			&session,
		)

		if strings.TrimSpace(session.AccessToken) == "" {
			tb.Fatal("login returned an empty access token")
		}

		return session.AccessToken
	}

	owner := login(t, ownerEmail)
	cashier := login(t, cashierEmail)
	barista := login(t, baristaEmail)
	kitchen := login(t, kitchenEmail)

	publicCatalogPath := "/public/stores/" + slug + "/catalog"

	type catalogError struct {
		Code   string            `json:"code"`
		Field  string            `json:"field"`
		Fields map[string]string `json:"fields"`
	}

	assertValidationField := func(
		tb testing.TB,
		res *httptest.ResponseRecorder,
		field string,
	) {
		tb.Helper()

		assertCatalogIntegrationStatus(
			tb,
			res,
			http.StatusUnprocessableEntity,
		)

		var out catalogError

		decodeCatalogIntegrationResponse(tb, res, &out)

		if strings.TrimSpace(out.Fields[field]) == "" {
			tb.Fatalf(
				"validation response does not contain fields.%s",
				field,
			)
		}
	}

	assertConflictField := func(
		tb testing.TB,
		res *httptest.ResponseRecorder,
		field string,
	) {
		tb.Helper()

		assertCatalogIntegrationStatus(
			tb,
			res,
			http.StatusConflict,
		)

		var out catalogError

		decodeCatalogIntegrationResponse(tb, res, &out)

		if out.Field != field {
			tb.Fatalf(
				"conflict field = %q, want %q",
				out.Field,
				field,
			)
		}
	}

	var (
		categoryID uuid.UUID
		productID  uuid.UUID
		regularID  uuid.UUID
		largeID    uuid.UUID
	)

	productName := "Matcha Latte " + suffix
	regularSKU := "MTC-R-" + strings.ToUpper(suffix)
	largeSKU := "MTC-L-" + strings.ToUpper(suffix)

	if !t.Run("CRUD_ErrorContract", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			"/catalog/categories",
			owner,
			map[string]any{
				"display_order": 1,
			},
			nil,
		)

		assertValidationField(t, res, "name")

		// Send malformed JSON directly. Passing it through
		// json.Marshal would encode it as a valid JSON string.
		res = callRaw(
			t,
			http.MethodPost,
			"/catalog/categories",
			owner,
			[]byte(`{"name":`),
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusBadRequest,
		)

		res = call(
			t,
			http.MethodPost,
			"/catalog/categories",
			owner,
			map[string]any{
				"name": "Non-Kopi " + suffix,
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusCreated,
		)

		var category struct {
			ID uuid.UUID `json:"id"`
		}

		decodeCatalogIntegrationResponse(
			t,
			res,
			&category,
		)

		categoryID = category.ID

		if categoryID == uuid.Nil {
			t.Fatal("category returned an invalid identifier")
		}

		product := map[string]any{
			"category_id":  categoryID,
			"name":         productName,
			"product_type": "prepared",
			"prep_station": "bar",
			"variants": []map[string]any{
				{
					"name":       "Reguler",
					"sku":        strings.ToLower(regularSKU),
					"price":      catalogRegularPrice,
					"is_default": true,
				},
				{
					"name":  "Large",
					"sku":   largeSKU,
					"price": catalogLargePrice,
				},
			},
		}

		res = call(
			t,
			http.MethodPost,
			"/catalog/products",
			cashier,
			product,
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusForbidden,
		)

		res = call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			map[string]any{
				"name": "Produk Tidak Valid " + suffix,
				"variants": []map[string]any{
					{
						"name":  "Reguler",
						"price": int64(-1),
					},
				},
			},
			nil,
		)

		assertValidationField(
			t,
			res,
			"variants[0].price",
		)

		res = call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			product,
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusCreated,
		)

		var created service.ProductWithVariants

		decodeCatalogIntegrationResponse(
			t,
			res,
			&created,
		)

		productID = created.ID

		if productID == uuid.Nil {
			t.Fatal("product returned an invalid identifier")
		}

		if len(created.Variants) != 2 {
			t.Fatalf(
				"variant count = %d, want 2",
				len(created.Variants),
			)
		}

		for _, variant := range created.Variants {
			if variant.ID == uuid.Nil {
				t.Fatal("variant returned an invalid identifier")
			}

			switch variant.Name {
			case "Reguler":
				if regularID != uuid.Nil {
					t.Fatal("duplicate regular variant")
				}

				regularID = variant.ID

				if !variant.IsDefault {
					t.Error("regular variant must be the default")
				}

				if variant.SKU != regularSKU {
					t.Errorf(
						"regular SKU = %q, want %q",
						variant.SKU,
						regularSKU,
					)
				}

				if variant.Price != catalogRegularPrice {
					t.Errorf(
						"regular price = %d, want %d",
						variant.Price,
						catalogRegularPrice,
					)
				}

			case "Large":
				if largeID != uuid.Nil {
					t.Fatal("duplicate large variant")
				}

				largeID = variant.ID

				if variant.IsDefault {
					t.Error("large variant must not be the default")
				}

				if variant.SKU != largeSKU {
					t.Errorf(
						"large SKU = %q, want %q",
						variant.SKU,
						largeSKU,
					)
				}

				if variant.Price != catalogLargePrice {
					t.Errorf(
						"large price = %d, want %d",
						variant.Price,
						catalogLargePrice,
					)
				}

			default:
				t.Fatalf(
					"unexpected variant name: %q",
					variant.Name,
				)
			}
		}

		if regularID == uuid.Nil ||
			largeID == uuid.Nil ||
			regularID == largeID {
			t.Fatal("variant identifiers are missing or duplicated")
		}

		// base_price remains a compatibility mirror, not the
		// authoritative source used by order pricing.
		if created.BasePrice != catalogRegularPrice {
			t.Errorf(
				"base_price = %d, want %d",
				created.BasePrice,
				catalogRegularPrice,
			)
		}

		res = call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			map[string]any{
				"name": strings.ToLower(productName),
				"variants": []map[string]any{
					{
						"name":  "Reguler",
						"price": int64(1_000),
					},
				},
			},
			nil,
		)

		assertConflictField(t, res, "name")

		res = call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			map[string]any{
				"name": "Produk Lain " + suffix,
				"variants": []map[string]any{
					{
						"name":  "Reguler",
						"sku":   largeSKU,
						"price": int64(1_000),
					},
				},
			},
			nil,
		)

		assertConflictField(t, res, "sku")

		res = call(
			t,
			http.MethodDelete,
			"/catalog/variants/"+uuid.NewString(),
			owner,
			nil,
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusNotFound,
		)
	}) {
		return
	}

	readStaffCatalog := func(
		tb testing.TB,
		headers http.Header,
	) *httptest.ResponseRecorder {
		tb.Helper()

		return call(
			tb,
			http.MethodGet,
			"/pos/catalog",
			cashier,
			nil,
			headers,
		)
	}

	readPublicCatalog := func(
		tb testing.TB,
		headers http.Header,
	) *httptest.ResponseRecorder {
		tb.Helper()

		return call(
			tb,
			http.MethodGet,
			publicCatalogPath,
			"",
			nil,
			headers,
		)
	}

	findProduct := func(
		view *service.CatalogView,
		id uuid.UUID,
	) *service.CatalogProduct {
		for i := range view.Products {
			if view.Products[i].ID == id {
				return &view.Products[i]
			}
		}

		return nil
	}

	if !t.Run("ReadModels_ETag_PublicSlug", func(t *testing.T) {
		res := readStaffCatalog(t, nil)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusOK,
		)

		etag := res.Header().Get("ETag")

		if strings.TrimSpace(etag) == "" {
			t.Fatal("staff catalog must provide an ETag")
		}

		var view service.CatalogView

		decodeCatalogIntegrationResponse(
			t,
			res,
			&view,
		)

		product := findProduct(&view, productID)

		if product == nil {
			t.Fatal("created product is missing from the staff catalog")
		}

		if len(product.Variants) != 2 {
			t.Fatalf(
				"staff catalog variant count = %d, want 2",
				len(product.Variants),
			)
		}

		var regularFound, largeFound bool

		for _, variant := range product.Variants {
			switch variant.ID {
			case regularID:
				regularFound = true

			case largeID:
				largeFound = true
			}
		}

		if !regularFound || !largeFound {
			t.Fatal("staff catalog does not expose both created variants")
		}

		res = readStaffCatalog(
			t,
			http.Header{
				"If-None-Match": []string{etag},
			},
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusNotModified,
		)

		if res.Body.Len() != 0 {
			t.Fatal("HTTP 304 must not contain a response body")
		}

		res = readPublicCatalog(t, nil)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusOK,
		)

		cacheControl := res.Header().Get("Cache-Control")

		if !catalogHasCacheDirective(cacheControl, "public") {
			t.Fatalf(
				"public catalog Cache-Control = %q",
				cacheControl,
			)
		}

		var publicView service.CatalogView

		decodeCatalogIntegrationResponse(
			t,
			res,
			&publicView,
		)

		if findProduct(&publicView, productID) == nil {
			t.Fatal("created product is missing from the public catalog")
		}

		res = call(
			t,
			http.MethodGet,
			"/public/stores/unknown-"+uuid.NewString()+"/catalog",
			"",
			nil,
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusNotFound,
		)
	}) {
		return
	}

	if !t.Run("StationAvailability_PriceAudit_Archive", func(t *testing.T) {
		availabilityPath := "/catalog/products/" +
			productID.String() +
			"/availability"

		readAvailability := func(tb testing.TB) bool {
			tb.Helper()

			var available bool

			inStore(tb, func(tx *sqlx.Tx) error {
				return tx.GetContext(
					ctx,
					&available,
					`SELECT is_available
					 FROM products
					 WHERE store_id = $1
					   AND id = $2`,
					storeID,
					productID,
				)
			})

			return available
		}

		if !readAvailability(t) {
			t.Fatal("new product must be available before station tests")
		}

		res := call(
			t,
			http.MethodPatch,
			availabilityPath,
			kitchen,
			map[string]bool{
				"is_available": false,
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusForbidden,
		)

		if !readAvailability(t) {
			t.Fatal("unauthorized station request changed availability")
		}

		res = call(
			t,
			http.MethodPatch,
			availabilityPath,
			barista,
			map[string]bool{
				"is_available": false,
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusNoContent,
		)

		if res.Body.Len() != 0 {
			t.Fatal("HTTP 204 must not contain a response body")
		}

		if readAvailability(t) {
			t.Fatal("barista availability change was not persisted")
		}

		res = call(
			t,
			http.MethodPatch,
			availabilityPath,
			barista,
			map[string]bool{
				"is_available": true,
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusNoContent,
		)

		if !readAvailability(t) {
			t.Fatal("product availability was not restored")
		}

		before := readStaffCatalog(t, nil)

		assertCatalogIntegrationStatus(
			t,
			before,
			http.StatusOK,
		)

		previousETag := before.Header().Get("ETag")

		if previousETag == "" {
			t.Fatal("staff catalog must provide an ETag before mutation")
		}

		readPriceAudits := func(tb testing.TB) int64 {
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
					largeID,
				)
			})

			return count
		}

		auditsBefore := readPriceAudits(t)

		res = call(
			t,
			http.MethodPatch,
			"/catalog/variants/"+largeID.String(),
			owner,
			map[string]any{
				"price": catalogUpdatedLargePrice,
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusOK,
		)

		if got := readPriceAudits(t); got != auditsBefore+1 {
			t.Fatalf(
				"price-change audit delta = %d, want 1",
				got-auditsBefore,
			)
		}

		var prices struct {
			BasePrice    int64 `db:"base_price"`
			RegularPrice int64 `db:"regular_price"`
			LargePrice   int64 `db:"large_price"`
		}

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&prices,
				`SELECT
					p.base_price,
					r.price AS regular_price,
					l.price AS large_price
				 FROM products p
				 JOIN product_variants r
				   ON r.store_id = p.store_id
				  AND r.product_id = p.id
				 JOIN product_variants l
				   ON l.store_id = p.store_id
				  AND l.product_id = p.id
				 WHERE p.store_id = $1
				   AND p.id = $2
				   AND r.id = $3
				   AND l.id = $4`,
				storeID,
				productID,
				regularID,
				largeID,
			)
		})

		if prices.LargePrice != catalogUpdatedLargePrice {
			t.Errorf(
				"persisted large price = %d, want %d",
				prices.LargePrice,
				catalogUpdatedLargePrice,
			)
		}

		if prices.RegularPrice != catalogRegularPrice {
			t.Error("updating a non-default variant changed the default price")
		}

		if prices.BasePrice != catalogRegularPrice {
			t.Error("updating a non-default variant changed base_price")
		}

		// A stale validator must not return 304 after a price change.
		res = readStaffCatalog(
			t,
			http.Header{
				"If-None-Match": []string{previousETag},
			},
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusOK,
		)

		currentETag := res.Header().Get("ETag")

		if currentETag == "" || currentETag == previousETag {
			t.Fatal("price mutation must invalidate the catalog ETag")
		}

		res = call(
			t,
			http.MethodDelete,
			"/catalog/variants/"+regularID.String(),
			owner,
			nil,
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusConflict,
		)
	}) {
		return
	}

	if !t.Run("POSOrderPricesTheChosenVariant", func(t *testing.T) {
		const quantity int64 = 2

		const expectedSubtotal = quantity *
			catalogUpdatedLargePrice

		res := call(
			t,
			http.MethodPost,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "cat-var-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items": []map[string]any{
					{
						"product_id": productID,
						"variant_id": largeID,
						"quantity":   quantity,
					},
				},
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusCreated,
		)

		var created struct {
			Order struct {
				ID       uuid.UUID `json:"id"`
				Subtotal int64     `json:"subtotal_amount"`
			} `json:"order"`
		}

		decodeCatalogIntegrationResponse(
			t,
			res,
			&created,
		)

		if created.Order.ID == uuid.Nil {
			t.Fatal("order returned an invalid identifier")
		}

		if created.Order.Subtotal != expectedSubtotal {
			t.Fatalf(
				"order subtotal = %d, want %d",
				created.Order.Subtotal,
				expectedSubtotal,
			)
		}

		var lines []struct {
			ProductID uuid.UUID `db:"product_id"`
			VariantID uuid.UUID `db:"variant_id"`
			Quantity  int64     `db:"quantity"`
			Subtotal  int64     `db:"subtotal_amount"`
		}

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.SelectContext(
				ctx,
				&lines,
				`SELECT
					product_id,
					variant_id,
					quantity,
					subtotal_amount
				 FROM order_items
				 WHERE store_id = $1
				   AND order_id = $2`,
				storeID,
				created.Order.ID,
			)
		})

		if len(lines) != 1 {
			t.Fatalf(
				"order item count = %d, want 1",
				len(lines),
			)
		}

		line := lines[0]

		if line.ProductID != productID {
			t.Error("persisted order item references an unexpected product")
		}

		if line.VariantID != largeID {
			t.Error("persisted order item references an unexpected variant")
		}

		if line.Quantity != quantity {
			t.Errorf(
				"persisted quantity = %d, want %d",
				line.Quantity,
				quantity,
			)
		}

		if line.Subtotal != expectedSubtotal {
			t.Errorf(
				"persisted item subtotal = %d, want %d",
				line.Subtotal,
				expectedSubtotal,
			)
		}

		// Create another real product in the same tenant so the
		// mismatch test cannot pass merely because the product
		// identifier does not exist.
		res = call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			map[string]any{
				"category_id":  categoryID,
				"name":         "Teh Pembanding " + suffix,
				"product_type": "prepared",
				"prep_station": "bar",
				"variants": []map[string]any{
					{
						"name":       "Reguler",
						"price":      int64(15_000),
						"is_default": true,
					},
				},
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusCreated,
		)

		var otherProduct service.ProductWithVariants

		decodeCatalogIntegrationResponse(
			t,
			res,
			&otherProduct,
		)

		if otherProduct.ID == uuid.Nil ||
			otherProduct.ID == productID {
			t.Fatal("invalid comparison product identifier")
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

		ordersBefore := readOrderCount(t)

		res = call(
			t,
			http.MethodPost,
			"/pos/orders",
			cashier,
			map[string]any{
				"idempotency_key": "cat-var-invalid-" + uuid.NewString(),
				"order_type":      "takeaway",
				"items": []map[string]any{
					{
						"product_id": otherProduct.ID,
						"variant_id": largeID,
						"quantity":   1,
					},
				},
			},
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusBadRequest,
		)

		if got := readOrderCount(t); got != ordersBefore {
			t.Fatal("invalid product-variant association created an order")
		}
	}) {
		return
	}

	t.Run("ArchivedProductLeavesTheMenu", func(t *testing.T) {
		before := readPublicCatalog(t, nil)

		assertCatalogIntegrationStatus(
			t,
			before,
			http.StatusOK,
		)

		var beforeView service.CatalogView

		decodeCatalogIntegrationResponse(
			t,
			before,
			&beforeView,
		)

		if findProduct(&beforeView, productID) == nil {
			t.Fatal("product must exist in the public catalog before archiving")
		}

		res := call(
			t,
			http.MethodDelete,
			"/catalog/products/"+productID.String(),
			owner,
			nil,
			nil,
		)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusNoContent,
		)

		if res.Body.Len() != 0 {
			t.Fatal("HTTP 204 must not contain a response body")
		}

		res = readPublicCatalog(t, nil)

		assertCatalogIntegrationStatus(
			t,
			res,
			http.StatusOK,
		)

		var afterView service.CatalogView

		decodeCatalogIntegrationResponse(
			t,
			res,
			&afterView,
		)

		if findProduct(&afterView, productID) != nil {
			t.Fatal("archived product remains visible in the public catalog")
		}

		// Archiving must not remove historical order items.
		var historicalItems int64

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&historicalItems,
				`SELECT COUNT(*)
				 FROM order_items
				 WHERE store_id = $1
				   AND product_id = $2
				   AND variant_id = $3
				   AND subtotal_amount = $4`,
				storeID,
				productID,
				largeID,
				2*catalogUpdatedLargePrice,
			)
		})

		if historicalItems != 1 {
			t.Fatalf(
				"historical order item count = %d, want 1",
				historicalItems,
			)
		}
	})
}

// assertCatalogIntegrationDatabaseRoles checks effective PostgreSQL
// identities before creating integration fixtures.
//
// These checks do not replace dedicated database isolation and do not
// prove that both connections target the same PostgreSQL instance.
func assertCatalogIntegrationDatabaseRoles(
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

// catalogHasCacheDirective checks complete directive names instead of
// accepting arbitrary substrings in Cache-Control.
func catalogHasCacheDirective(value, want string) bool {
	for _, directive := range strings.Split(value, ",") {
		name, _, _ := strings.Cut(
			strings.TrimSpace(directive),
			"=",
		)

		if strings.EqualFold(strings.TrimSpace(name), want) {
			return true
		}
	}

	return false
}

func decodeCatalogIntegrationResponse(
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

func assertCatalogIntegrationStatus(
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
