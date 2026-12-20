package handler_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/auth"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	deviceIntegrationTimeout = 3 * time.Minute

	deviceIntegrationPIN       = "482913"
	deviceIntegrationJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	deviceVerifierTTL       = 72 * time.Hour
	deviceVerifierTolerance = time.Minute
	deviceVerifierPrefix    = "$argon2id$v=19$m=65536,t=3,p=1$"
)

// TestDeviceIntegration verifies ADR-005 OF2/OF3 and W19/W20.
//
// Coverage:
//
//   - Owner-only device registration, management, and revocation.
//   - Device registration validation and prefix normalization.
//   - Immutable device prefixes.
//   - Device credential issuance and non-disclosure.
//   - Device role management.
//   - Device catalog authentication.
//   - Catalog snapshot persistence and version validation.
//   - Offline PIN verifier issuance, verification, and expiration.
//   - Cross-tenant credential rejection.
//   - Idempotent device revocation.
//   - Offline verifier invalidation on revocation.
//   - Audit persistence.
//
// Run exclusively against a dedicated integration database with all
// required migrations applied. Never use production credentials.
//
// Device fixtures are revoked rather than physically deleted.
func TestDeviceIntegration(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	switch {
	case dsn == "" && migratorDSN == "":
		t.Skip("device integration database is not configured")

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
		deviceIntegrationTimeout,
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

	assertDeviceIntegrationDatabaseRoles(t, ctx, db, migratorDB)

	suffix := uuid.NewString()[:8]

	slug := "device-test-" + suffix
	otherSlug := "device-other-" + suffix

	ownerEmail := "owner.device." + suffix + "@cassy.example"
	cashierEmail := "cashier.device." + suffix + "@cassy.example"
	otherOwnerEmail := "owner.other." + suffix + "@cassy.example"

	storeID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       slug,
			StoreName:  "Kafe Device Test",
			OwnerName:  "Pemilik Device Test",
			OwnerEmail: ownerEmail,
			PIN:        deviceIntegrationPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap primary tenant: %v", err)
	}

	if storeID == uuid.Nil || ownerID == uuid.Nil {
		t.Fatal("primary tenant returned invalid identifiers")
	}

	otherStoreID, otherOwnerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       otherSlug,
			StoreName:  "Kafe Other Device Test",
			OwnerName:  "Pemilik Other Device Test",
			OwnerEmail: otherOwnerEmail,
			PIN:        deviceIntegrationPIN,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap secondary tenant: %v", err)
	}

	if otherStoreID == uuid.Nil ||
		otherOwnerID == uuid.Nil ||
		otherStoreID == storeID {
		t.Fatal("secondary tenant returned invalid identifiers")
	}

	inStore := func(tb testing.TB, fn func(tx *sqlx.Tx) error) {
		tb.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			tb.Fatalf("tenant transaction failed: %v", err)
		}
	}

	inStore(t, func(tx *sqlx.Tx) error {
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
				'Kasir Device Test',
				'cashier',
				pin_hash,
				true,
				NOW()
			FROM users
			WHERE store_id = $1
			  AND id = $2`,
			storeID,
			ownerID,
			cashierEmail,
		)
		if err != nil {
			return err
		}

		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}

		if affected != 1 {
			t.Fatalf("cashier fixture count = %d, want 1", affected)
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
		deviceIntegrationJWTSecret,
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

	catalogSvc := service.NewCatalogService(db)

	ah := handler.NewAuthHandler(authSvc)
	ch := handler.NewCatalogHandler(catalogSvc)

	dh := handler.NewDeviceHandler(
		service.NewDeviceService(db, catalogSvc),
	)

	router := gin.New()

	router.POST("/login", ah.Login)

	devices := router.Group(
		"/store/devices",
		ah.RequirePermission(rbac.DeviceManage),
	)

	devices.GET("", dh.ListDevices)
	devices.POST("", dh.RegisterDevice)
	devices.PATCH("/:id", dh.UpdateDevice)
	devices.POST("/:id/revoke", dh.RevokeDevice)

	router.GET("/device/catalog", dh.Catalog)

	router.POST(
		"/catalog/products",
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreateProduct,
	)

	call := func(
		tb testing.TB,
		method string,
		path string,
		authz string,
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

		if authz != "" {
			req.Header.Set("Authorization", authz)
		}

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)

		return recorder
	}

	type session struct {
		AccessToken string                      `json:"access_token"`
		Verifier    *service.OfflinePINVerifier `json:"offline_pin_verifier"`
		Code        string                      `json:"code"`
	}

	login := func(
		tb testing.TB,
		storeSlug string,
		email string,
		credential string,
	) (int, session) {
		tb.Helper()

		body := map[string]string{
			"store_slug": storeSlug,
			"email":      email,
			"pin":        deviceIntegrationPIN,
		}

		if credential != "" {
			body["device_credential"] = credential
		}

		res := call(
			tb,
			http.MethodPost,
			"/login",
			"",
			body,
		)

		var result session

		decodeDeviceIntegrationResponse(tb, res, &result)

		return res.Code, result
	}

	bearer := func(
		tb testing.TB,
		storeSlug string,
		email string,
	) string {
		tb.Helper()

		status, result := login(tb, storeSlug, email, "")

		if status != http.StatusOK {
			tb.Fatalf(
				"fixture login returned HTTP %d, want 200",
				status,
			)
		}

		if strings.TrimSpace(result.AccessToken) == "" {
			tb.Fatal("login returned an empty access token")
		}

		if result.Verifier != nil {
			tb.Fatal("login without a device returned an offline verifier")
		}

		return "Bearer " + result.AccessToken
	}

	owner := bearer(t, slug, ownerEmail)
	cashier := bearer(t, slug, cashierEmail)
	otherOwner := bearer(t, otherSlug, otherOwnerEmail)

	const (
		devicesPath = "/store/devices"
		catalogPath = "/device/catalog"
		prefix      = "T01"
	)

	// Create a catalog fixture so the catalog assertion does not depend
	// on pre-existing seed products or another integration test.
	productRes := call(
		t,
		http.MethodPost,
		"/catalog/products",
		owner,
		map[string]any{
			"name":         "Kopi Device Test " + suffix,
			"product_type": "ready_to_serve",
			"prep_station": "bar",
			"variants": []map[string]any{
				{
					"name":       "Reguler",
					"price":      int64(18_000),
					"is_default": true,
				},
			},
		},
	)

	assertDeviceIntegrationStatus(
		t,
		productRes,
		http.StatusCreated,
	)

	var product struct {
		ID uuid.UUID `json:"id"`
	}

	decodeDeviceIntegrationResponse(t, productRes, &product)

	if product.ID == uuid.Nil {
		t.Fatal("catalog fixture returned an invalid product identifier")
	}

	var device service.Device

	// The device is shared by the registration, catalog, login and revocation subtests.
	// Use an independent context because t.Context() is canceled
	// before cleanup functions execute.
	t.Cleanup(func() {
		if device.ID == uuid.Nil {
			return
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.Background(),
			10*time.Second,
		)
		defer cleanupCancel()

		req := httptest.NewRequest(
			http.MethodPost,
			devicesPath+"/"+device.ID.String()+"/revoke",
			nil,
		).WithContext(cleanupCtx)

		req.Header.Set("Authorization", owner)
		req.Header.Set("Accept", "application/json")

		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)

		if recorder.Code != http.StatusOK {
			t.Errorf(
				"device cleanup returned HTTP %d, want 200",
				recorder.Code,
			)
		}
	})

	if !t.Run("OwnerRegistersDevice", func(t *testing.T) {
		t.Run("CashierCannotRegister", func(t *testing.T) {
			res := call(
				t,
				http.MethodPost,
				devicesPath,
				cashier,
				map[string]any{
					"name":   "Kasir 1",
					"prefix": prefix,
				},
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusForbidden,
			)
		})

		t.Run("UnauthenticatedRegistrationRejected", func(t *testing.T) {
			res := call(
				t,
				http.MethodPost,
				devicesPath,
				"",
				map[string]any{
					"name":   "Kasir 1",
					"prefix": prefix,
				},
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusUnauthorized,
			)
		})

		t.Run("InvalidRegistrationRejected", func(t *testing.T) {
			tests := []struct {
				name string
				body map[string]any
			}{
				{
					name: "prefix_starts_with_number",
					body: map[string]any{
						"name":   "Kasir",
						"prefix": "1A",
					},
				},
				{
					name: "prefix_too_long",
					body: map[string]any{
						"name":   "Kasir",
						"prefix": "ABCDE",
					},
				},
				{
					name: "empty_name",
					body: map[string]any{
						"name":   "",
						"prefix": "Z9",
					},
				},
				{
					name: "missing_prefix",
					body: map[string]any{
						"name": "Kasir",
					},
				},
				{
					name: "unsupported_role",
					body: map[string]any{
						"name":   "Kasir",
						"prefix": "Z8",
						"role":   "printer",
					},
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					res := call(
						t,
						http.MethodPost,
						devicesPath,
						owner,
						tt.body,
					)

					assertDeviceIntegrationStatus(
						t,
						res,
						http.StatusUnprocessableEntity,
					)
				})
			}
		})

		res := call(
			t,
			http.MethodPost,
			devicesPath,
			owner,
			map[string]any{
				"name":   "Kasir depan",
				"prefix": strings.ToLower(prefix),
			},
		)

		assertDeviceIntegrationStatus(
			t,
			res,
			http.StatusCreated,
		)

		decodeDeviceIntegrationResponse(t, res, &device)

		if device.ID == uuid.Nil {
			t.Fatal("registration returned an invalid device identifier")
		}

		if device.Prefix != prefix {
			t.Fatalf(
				"normalized prefix = %q, want %q",
				device.Prefix,
				prefix,
			)
		}

		assertDeviceIntegrationCredential(
			t,
			device.Credential,
			storeID,
			device.ID,
		)

		t.Run("DuplicatePrefixRejected", func(t *testing.T) {
			for _, candidate := range []string{
				prefix,
				strings.ToLower(prefix),
			} {
				res := call(
					t,
					http.MethodPost,
					devicesPath,
					owner,
					map[string]any{
						"name":   "Perangkat duplikat",
						"prefix": candidate,
					},
				)

				assertDeviceIntegrationStatus(
					t,
					res,
					http.StatusConflict,
				)
			}
		})

		t.Run("CredentialStoredAsHash", func(t *testing.T) {
			var credentialHash string

			inStore(t, func(tx *sqlx.Tx) error {
				return tx.GetContext(
					ctx,
					&credentialHash,
					`SELECT credential_hash
					 FROM devices
					 WHERE store_id = $1
					   AND id = $2`,
					storeID,
					device.ID,
				)
			})

			if !isDeviceIntegrationSHA256Hex(credentialHash) {
				t.Fatal("stored credential hash is not a SHA-256 hex value")
			}

			if credentialHash == device.Credential {
				t.Fatal("device credential was stored in plaintext")
			}
		})
	}) {
		return
	}

	if device.ID == uuid.Nil || device.Credential == "" {
		t.Fatal("device registration fixture is incomplete")
	}

	devicePath := devicesPath + "/" + device.ID.String()
	revokePath := devicePath + "/revoke"
	deviceAuth := "Device " + device.Credential

	credentialParts := strings.Split(device.Credential, ".")

	forgedStoreCredential := strings.Join(
		[]string{
			otherStoreID.String(),
			credentialParts[1],
			credentialParts[2],
		},
		".",
	)

	forgedDeviceCredential := strings.Join(
		[]string{
			credentialParts[0],
			uuid.NewString(),
			credentialParts[2],
		},
		".",
	)

	forgedSecret := credentialParts[2]

	if forgedSecret[0] == 'a' {
		forgedSecret = "b" + forgedSecret[1:]
	} else {
		forgedSecret = "a" + forgedSecret[1:]
	}

	forgedSecretCredential := strings.Join(
		[]string{
			credentialParts[0],
			credentialParts[1],
			forgedSecret,
		},
		".",
	)

	t.Run("DeviceListingAndManagement", func(t *testing.T) {
		t.Run("OwnerCanListWithoutCredentialDisclosure", func(t *testing.T) {
			res := call(
				t,
				http.MethodGet,
				devicesPath,
				owner,
				nil,
			)

			assertDeviceIntegrationStatus(t, res, http.StatusOK)

			assertDeviceIntegrationNoCredential(
				t,
				res,
				device.Credential,
			)

			if !strings.Contains(
				res.Body.String(),
				device.ID.String(),
			) {
				t.Fatal("registered device is missing from owner listing")
			}

			var persistedRole string

			inStore(t, func(tx *sqlx.Tx) error {
				return tx.GetContext(
					ctx,
					&persistedRole,
					`SELECT role
					 FROM devices
					 WHERE store_id = $1
					   AND id = $2`,
					storeID,
					device.ID,
				)
			})

			if persistedRole != "pos" {
				t.Fatalf(
					"default device role = %q, want pos",
					persistedRole,
				)
			}
		})

		t.Run("CashierCannotListDevices", func(t *testing.T) {
			res := call(
				t,
				http.MethodGet,
				devicesPath,
				cashier,
				nil,
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusForbidden,
			)
		})

		t.Run("CashierCannotUpdateDevice", func(t *testing.T) {
			res := call(
				t,
				http.MethodPatch,
				devicePath,
				cashier,
				map[string]any{
					"name": "Unauthorized rename",
				},
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusForbidden,
			)
		})

		t.Run("OtherTenantCannotListDevice", func(t *testing.T) {
			res := call(
				t,
				http.MethodGet,
				devicesPath,
				otherOwner,
				nil,
			)

			assertDeviceIntegrationStatus(t, res, http.StatusOK)

			if strings.Contains(
				res.Body.String(),
				device.ID.String(),
			) {
				t.Fatal("device leaked into another tenant's listing")
			}

			assertDeviceIntegrationNoCredential(
				t,
				res,
				device.Credential,
			)
		})

		t.Run("OtherTenantCannotUpdateDevice", func(t *testing.T) {
			res := call(
				t,
				http.MethodPatch,
				devicePath,
				otherOwner,
				map[string]any{
					"name": "Cross-tenant rename",
				},
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusNotFound,
			)
		})

		t.Run("PrefixIsImmutable", func(t *testing.T) {
			res := call(
				t,
				http.MethodPatch,
				devicePath,
				owner,
				map[string]any{
					"name":   "Kasir",
					"prefix": "ZZ",
				},
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusUnprocessableEntity,
			)
		})

		t.Run("InvalidUpdatesRejected", func(t *testing.T) {
			tests := []struct {
				name string
				body map[string]any
			}{
				{
					name: "unsupported_role",
					body: map[string]any{
						"role": "printer",
					},
				},
				{
					name: "empty_update",
					body: map[string]any{},
				},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					res := call(
						t,
						http.MethodPatch,
						devicePath,
						owner,
						tt.body,
					)

					assertDeviceIntegrationStatus(
						t,
						res,
						http.StatusUnprocessableEntity,
					)
				})
			}
		})

		t.Run("OwnerCanRenameDevice", func(t *testing.T) {
			res := call(
				t,
				http.MethodPatch,
				devicePath,
				owner,
				map[string]any{
					"name": "Kasir belakang",
				},
			)

			assertDeviceIntegrationStatus(t, res, http.StatusOK)

			assertDeviceIntegrationNoCredential(
				t,
				res,
				device.Credential,
			)

			var updated struct {
				ID     uuid.UUID `json:"id"`
				Name   string    `json:"name"`
				Prefix string    `json:"prefix"`
			}

			decodeDeviceIntegrationResponse(t, res, &updated)

			if updated.ID != device.ID ||
				updated.Name != "Kasir belakang" ||
				updated.Prefix != prefix {
				t.Fatal("device rename changed unexpected fields")
			}
		})

		t.Run("RoleOnlyUpdatePreservesDeviceIdentity", func(t *testing.T) {
			res := call(
				t,
				http.MethodPatch,
				devicePath,
				owner,
				map[string]any{
					"role": "kds",
				},
			)

			assertDeviceIntegrationStatus(t, res, http.StatusOK)

			assertDeviceIntegrationNoCredential(
				t,
				res,
				device.Credential,
			)

			var updated struct {
				ID     uuid.UUID `json:"id"`
				Name   string    `json:"name"`
				Prefix string    `json:"prefix"`
				Role   string    `json:"role"`
			}

			decodeDeviceIntegrationResponse(t, res, &updated)

			if updated.ID != device.ID ||
				updated.Name != "Kasir belakang" ||
				updated.Prefix != prefix ||
				updated.Role != "kds" {
				t.Fatal("role-only update changed unrelated device fields")
			}

			catalogRes := call(
				t,
				http.MethodGet,
				catalogPath,
				deviceAuth,
				nil,
			)

			assertDeviceIntegrationStatus(
				t,
				catalogRes,
				http.StatusOK,
			)

			var profile struct {
				Role string `json:"device_role"`
			}

			decodeDeviceIntegrationResponse(
				t,
				catalogRes,
				&profile,
			)

			if profile.Role != "kds" {
				t.Fatalf(
					"catalog device role = %q, want kds",
					profile.Role,
				)
			}
		})
	})

	// Restore the POS role before testing POS catalog and offline PIN
	// verifier behavior, even if a management subtest failed.
	resetRes := call(
		t,
		http.MethodPatch,
		devicePath,
		owner,
		map[string]any{
			"role": "pos",
		},
	)

	assertDeviceIntegrationStatus(
		t,
		resetRes,
		http.StatusOK,
	)

	t.Run("CatalogRejectsInvalidCredentials", func(t *testing.T) {
		tests := []struct {
			name  string
			authz string
		}{
			{
				name: "missing_authorization",
			},
			{
				name:  "missing_credential",
				authz: "Device",
			},
			{
				name:  "malformed_credential",
				authz: "Device invalid",
			},
			{
				name:  "wrong_authorization_scheme",
				authz: "Bearer " + device.Credential,
			},
			{
				name:  "staff_bearer_token",
				authz: cashier,
			},
			{
				name:  "forged_store",
				authz: "Device " + forgedStoreCredential,
			},
			{
				name:  "forged_device",
				authz: "Device " + forgedDeviceCredential,
			},
			{
				name:  "forged_secret",
				authz: "Device " + forgedSecretCredential,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				res := call(
					t,
					http.MethodGet,
					catalogPath,
					tt.authz,
					nil,
				)

				assertDeviceIntegrationStatus(
					t,
					res,
					http.StatusUnauthorized,
				)

				assertDeviceIntegrationNoCredential(
					t,
					res,
					device.Credential,
				)
			})
		}
	})

	t.Run("CatalogSnapshotOnServe", func(t *testing.T) {
		type servedCatalog struct {
			Role          string    `json:"device_role"`
			Version       string    `json:"catalog_version"`
			FirstServedAt time.Time `json:"first_served_at"`
			RoundingStep  int       `json:"cash_rounding_step"`
			Catalog       struct {
				Products []json.RawMessage `json:"products"`
			} `json:"catalog"`
		}

		getCatalog := func(tb testing.TB) servedCatalog {
			tb.Helper()

			res := call(
				tb,
				http.MethodGet,
				catalogPath,
				deviceAuth,
				nil,
			)

			assertDeviceIntegrationStatus(
				tb,
				res,
				http.StatusOK,
			)

			assertDeviceIntegrationNoCredential(
				tb,
				res,
				device.Credential,
			)

			var result servedCatalog

			decodeDeviceIntegrationResponse(tb, res, &result)

			if !isDeviceIntegrationSHA256Hex(result.Version) {
				tb.Fatal("catalog version is not a SHA-256 hex value")
			}

			if result.FirstServedAt.IsZero() {
				tb.Fatal("catalog first_served_at is missing")
			}

			if result.FirstServedAt.After(
				time.Now().Add(time.Minute),
			) {
				tb.Fatal("catalog first_served_at is unexpectedly in the future")
			}

			return result
		}

		first := getCatalog(t)
		second := getCatalog(t)

		if first.Role != "pos" || second.Role != "pos" {
			t.Fatal("catalog returned an unexpected device role")
		}

		if len(first.Catalog.Products) == 0 {
			t.Fatal("device catalog does not contain products")
		}

		var fixtureFound bool

		for _, raw := range first.Catalog.Products {
			var item struct {
				ID uuid.UUID `json:"id"`
			}

			if err := json.Unmarshal(raw, &item); err != nil {
				t.Fatalf("decode catalog product: %v", err)
			}

			if item.ID == product.ID {
				fixtureFound = true
				break
			}
		}

		if !fixtureFound {
			t.Fatal("device catalog does not contain the tenant fixture")
		}

		// This test owns its tenant and does not modify catalog pricing
		// between requests. The version must remain deterministic.
		if second.Version != first.Version {
			t.Fatal("unchanged catalog produced a different version")
		}

		if !second.FirstServedAt.Equal(first.FirstServedAt) {
			t.Fatal("unchanged catalog did not preserve first_served_at")
		}

		var roundingStep int

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&roundingStep,
				`SELECT COALESCE((SELECT cash_rounding_step
				 FROM store_settings WHERE store_id = $1), 0)`,
				storeID,
			)
		})

		if first.RoundingStep != roundingStep {
			t.Fatalf(
				"catalog rounding step = %d, want %d",
				first.RoundingStep,
				roundingStep,
			)
		}

		if second.RoundingStep != roundingStep {
			t.Fatal("repeated catalog returned inconsistent rounding settings")
		}

		var snapshotCount int64

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&snapshotCount,
				`SELECT COUNT(*)
				 FROM catalog_versions
				 WHERE store_id = $1
				   AND version = $2`,
				storeID,
				first.Version,
			)
		})

		if snapshotCount != 1 {
			t.Fatalf(
				"catalog snapshot count = %d, want 1",
				snapshotCount,
			)
		}
	})

	t.Run("LoginIssuesOfflineVerifier", func(t *testing.T) {
		status, withoutDevice := login(
			t,
			slug,
			cashierEmail,
			"",
		)

		if status != http.StatusOK {
			t.Fatalf(
				"login without device returned HTTP %d, want 200",
				status,
			)
		}

		if withoutDevice.AccessToken == "" {
			t.Fatal("login without device returned no access token")
		}

		if withoutDevice.Verifier != nil {
			t.Fatal("login without device returned an offline verifier")
		}

		startedAt := time.Now()

		status, withDevice := login(
			t,
			slug,
			cashierEmail,
			device.Credential,
		)

		completedAt := time.Now()

		if status != http.StatusOK {
			t.Fatalf(
				"device login returned HTTP %d, want 200",
				status,
			)
		}

		if withDevice.AccessToken == "" {
			t.Fatal("device login returned no access token")
		}

		if withDevice.Verifier == nil {
			t.Fatal("device login returned no offline PIN verifier")
		}

		verifier := withDevice.Verifier

		if !strings.HasPrefix(
			verifier.Verifier,
			deviceVerifierPrefix,
		) {
			t.Fatal("offline verifier does not use the required Argon2id parameters")
		}

		ok, err := auth.VerifyPIN(
			deviceIntegrationPIN,
			verifier.Verifier,
		)
		if err != nil || !ok {
			t.Fatal("offline verifier rejected the correct staff PIN")
		}

		wrongPIN := "000000"
		if wrongPIN == deviceIntegrationPIN {
			wrongPIN = "111111"
		}

		ok, err = auth.VerifyPIN(
			wrongPIN,
			verifier.Verifier,
		)
		if err != nil {
			t.Fatal("offline verifier failed to evaluate an incorrect PIN")
		}

		if ok {
			t.Fatal("offline verifier accepted an incorrect staff PIN")
		}

		earliestExpiry := startedAt.
			Add(deviceVerifierTTL).
			Add(-deviceVerifierTolerance)

		latestExpiry := completedAt.
			Add(deviceVerifierTTL).
			Add(deviceVerifierTolerance)

		if verifier.ExpiresAt.Before(earliestExpiry) ||
			verifier.ExpiresAt.After(latestExpiry) {
			t.Fatal("offline verifier expiration does not match the 72-hour policy")
		}

		var issued int64
		var audits int64

		inStore(t, func(tx *sqlx.Tx) error {
			if err := tx.GetContext(
				ctx,
				&issued,
				`SELECT COUNT(*)
				 FROM device_pin_verifiers v
				 JOIN users u
				   ON u.store_id = v.store_id
				  AND u.id = v.user_id
				 WHERE v.store_id = $1
				   AND v.device_id = $2
				   AND u.email = $3
				   AND v.expires_at > NOW()`,
				storeID,
				device.ID,
				cashierEmail,
			); err != nil {
				return err
			}

			return tx.GetContext(
				ctx,
				&audits,
				`SELECT COUNT(*)
				 FROM audit_logs
				 WHERE store_id = $1
				   AND action = 'DEVICE_PIN_VERIFIER_ISSUED'
				   AND reference_id = $2`,
				storeID,
				device.ID.String(),
			)
		})

		if issued != 1 {
			t.Fatalf(
				"active offline verifier count = %d, want 1",
				issued,
			)
		}

		if audits != 1 {
			t.Fatalf(
				"verifier issuance audit count = %d, want 1",
				audits,
			)
		}
	})

	t.Run("LoginRejectsInvalidDeviceCredentials", func(t *testing.T) {
		tests := []struct {
			name       string
			storeSlug  string
			email      string
			credential string
		}{
			{
				name:       "forged_store",
				storeSlug:  slug,
				email:      cashierEmail,
				credential: forgedStoreCredential,
			},
			{
				name:       "forged_device",
				storeSlug:  slug,
				email:      cashierEmail,
				credential: forgedDeviceCredential,
			},
			{
				name:       "forged_secret",
				storeSlug:  slug,
				email:      cashierEmail,
				credential: forgedSecretCredential,
			},
			{
				name:       "valid_device_used_by_other_tenant",
				storeSlug:  otherSlug,
				email:      otherOwnerEmail,
				credential: device.Credential,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				status, result := login(
					t,
					tt.storeSlug,
					tt.email,
					tt.credential,
				)

				if status != http.StatusUnauthorized {
					t.Fatalf(
						"invalid device login returned HTTP %d, want 401",
						status,
					)
				}

				if result.Code != "DEVICE_INVALID" {
					t.Fatalf(
						"error code = %q, want DEVICE_INVALID",
						result.Code,
					)
				}

				if result.AccessToken != "" {
					t.Fatal("invalid device login issued an access token")
				}

				if result.Verifier != nil {
					t.Fatal("invalid device login issued an offline verifier")
				}
			})
		}
	})

	t.Run("RevokeStopsTheDevice", func(t *testing.T) {
		t.Run("CashierCannotRevoke", func(t *testing.T) {
			res := call(
				t,
				http.MethodPost,
				revokePath,
				cashier,
				nil,
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusForbidden,
			)
		})

		t.Run("OtherTenantCannotRevoke", func(t *testing.T) {
			res := call(
				t,
				http.MethodPost,
				revokePath,
				otherOwner,
				nil,
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusNotFound,
			)
		})

		var before struct {
			RevokedAt *time.Time `db:"revoked_at"`
			Verifiers int64      `db:"verifiers"`
		}

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&before,
				`SELECT
					d.revoked_at,
					(
						SELECT COUNT(*)
						FROM device_pin_verifiers v
						WHERE v.store_id = d.store_id
						  AND v.device_id = d.id
					) AS verifiers
				 FROM devices d
				 WHERE d.store_id = $1
				   AND d.id = $2`,
				storeID,
				device.ID,
			)
		})

		if before.RevokedAt != nil {
			t.Fatal("unauthorized request revoked the device")
		}

		if before.Verifiers != 1 {
			t.Fatalf(
				"verifier count before revocation = %d, want 1",
				before.Verifiers,
			)
		}

		var firstRevokedAt time.Time

		for attempt := range 2 {
			res := call(
				t,
				http.MethodPost,
				revokePath,
				owner,
				nil,
			)

			assertDeviceIntegrationStatus(
				t,
				res,
				http.StatusOK,
			)

			assertDeviceIntegrationNoCredential(
				t,
				res,
				device.Credential,
			)

			var revoked struct {
				ID        uuid.UUID  `json:"id"`
				RevokedAt *time.Time `json:"revoked_at"`
			}

			decodeDeviceIntegrationResponse(t, res, &revoked)

			if revoked.ID != device.ID {
				t.Fatal("revocation returned an unexpected device identifier")
			}

			if revoked.RevokedAt == nil ||
				revoked.RevokedAt.IsZero() {
				t.Fatal("revocation returned no revoked_at timestamp")
			}

			if attempt == 0 {
				firstRevokedAt = *revoked.RevokedAt
				continue
			}

			if !revoked.RevokedAt.Equal(firstRevokedAt) {
				t.Fatal("repeated revocation changed revoked_at")
			}
		}

		res := call(
			t,
			http.MethodGet,
			catalogPath,
			deviceAuth,
			nil,
		)

		assertDeviceIntegrationStatus(
			t,
			res,
			http.StatusUnauthorized,
		)

		status, result := login(
			t,
			slug,
			cashierEmail,
			device.Credential,
		)

		if status != http.StatusUnauthorized ||
			result.Code != "DEVICE_INVALID" {
			t.Fatalf(
				"revoked device login returned HTTP %d, code %q",
				status,
				result.Code,
			)
		}

		if result.AccessToken != "" || result.Verifier != nil {
			t.Fatal("revoked device login issued authentication material")
		}

		var persisted struct {
			RevokedAt *time.Time `db:"revoked_at"`
			Verifiers int64      `db:"verifiers"`
			Audits    int64      `db:"audits"`
		}

		inStore(t, func(tx *sqlx.Tx) error {
			return tx.GetContext(
				ctx,
				&persisted,
				`SELECT
					d.revoked_at,
					(
						SELECT COUNT(*)
						FROM device_pin_verifiers v
						WHERE v.store_id = d.store_id
						  AND v.device_id = d.id
					) AS verifiers,
					(
						SELECT COUNT(*)
						FROM audit_logs a
						WHERE a.store_id = d.store_id
						  AND a.action = 'DEVICE_REVOKED'
						  AND a.reference_id = $3
					) AS audits
				 FROM devices d
				 WHERE d.store_id = $1
				   AND d.id = $2`,
				storeID,
				device.ID,
				device.ID.String(),
			)
		})

		if persisted.RevokedAt == nil {
			t.Fatal("device revocation was not persisted")
		}

		if !persisted.RevokedAt.Equal(firstRevokedAt) {
			t.Fatal("persisted revocation timestamp differs from the response")
		}

		if persisted.Verifiers != 0 {
			t.Fatalf(
				"offline verifier count after revocation = %d, want 0",
				persisted.Verifiers,
			)
		}

		if persisted.Audits != 1 {
			t.Fatalf(
				"device revocation audit count = %d, want 1",
				persisted.Audits,
			)
		}
	})
}

// assertDeviceIntegrationDatabaseRoles checks the effective PostgreSQL
// roles before creating integration fixtures.
//
// These checks do not independently prove that the database is safe
// for integration testing or that every table enforces tenant RLS.
func assertDeviceIntegrationDatabaseRoles(
	t testing.TB,
	ctx context.Context,
	appDB *sqlx.DB,
	migratorDB *sqlx.DB,
) {
	t.Helper()

	type roleInfo struct {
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

	var appRole roleInfo

	if err := appDB.GetContext(
		ctx,
		&appRole,
		roleQuery,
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

	var migratorRole roleInfo

	if err := migratorDB.GetContext(
		ctx,
		&migratorRole,
		roleQuery,
	); err != nil {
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

// assertDeviceIntegrationCredential validates the credential envelope
// without exposing the credential or its secret in test diagnostics.
func assertDeviceIntegrationCredential(
	t testing.TB,
	credential string,
	storeID uuid.UUID,
	deviceID uuid.UUID,
) {
	t.Helper()

	parts := strings.Split(credential, ".")

	if len(parts) != 3 {
		t.Fatal("device credential has an invalid envelope")
	}

	credentialStoreID, err := uuid.Parse(parts[0])
	if err != nil || credentialStoreID != storeID {
		t.Fatal("device credential contains an invalid store identifier")
	}

	credentialDeviceID, err := uuid.Parse(parts[1])
	if err != nil || credentialDeviceID != deviceID {
		t.Fatal("device credential contains an invalid device identifier")
	}

	if parts[2] == "" ||
		strings.TrimSpace(parts[2]) != parts[2] {
		t.Fatal("device credential contains an invalid secret")
	}
}

// isDeviceIntegrationSHA256Hex validates the encoding and length of
// a SHA-256 digest. It does not prove how the digest was generated.
func isDeviceIntegrationSHA256Hex(value string) bool {
	const digestLength = 32

	if len(value) != hex.EncodedLen(digestLength) {
		return false
	}

	decoded, err := hex.DecodeString(value)

	return err == nil && len(decoded) == digestLength
}

// assertDeviceIntegrationNoCredential checks that a response does not
// disclose the issued credential or credential-related JSON fields.
//
// This check intentionally avoids printing response bodies because
// they may contain authentication material.
func assertDeviceIntegrationNoCredential(
	t testing.TB,
	res *httptest.ResponseRecorder,
	credential string,
) {
	t.Helper()

	if credential != "" &&
		bytes.Contains(res.Body.Bytes(), []byte(credential)) {
		t.Fatal("response disclosed the device credential")
	}

	if res.Body.Len() == 0 {
		return
	}

	var payload any

	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatal("credential disclosure check requires valid JSON")
	}

	var inspect func(any)

	inspect = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			for key, child := range node {
				switch strings.ToLower(key) {
				case "credential",
					"credential_hash",
					"device_credential",
					"device_credential_hash":
					t.Fatal("response disclosed a credential-related field")
				}

				inspect(child)
			}

		case []any:
			for _, child := range node {
				inspect(child)
			}
		}
	}

	inspect(payload)
}

func decodeDeviceIntegrationResponse(
	t testing.TB,
	res *httptest.ResponseRecorder,
	dst any,
) {
	t.Helper()

	if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
		t.Fatalf(
			"failed to decode JSON response with HTTP status %d",
			res.Code,
		)
	}
}

func assertDeviceIntegrationStatus(
	t testing.TB,
	res *httptest.ResponseRecorder,
	want int,
) {
	t.Helper()

	if res.Code == want {
		return
	}

	var response struct {
		Code string `json:"code"`
	}

	if err := json.Unmarshal(res.Body.Bytes(), &response); err != nil {
		t.Fatalf(
			"HTTP status = %d, want %d; invalid JSON error response",
			res.Code,
			want,
		)
	}

	t.Fatalf(
		"HTTP status = %d, want %d; error code = %q",
		res.Code,
		want,
		response.Code,
	)
}
