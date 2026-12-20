package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/domain"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/rbac"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const mobileBootstrapTestPath = "/api/v1/mobile/bootstrap"

func TestMobileBootstrapRequiresAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()

	gh := NewGovernanceHandler(
		nil,
		"synthetic-platform-key",
	)

	r.GET(mobileBootstrapTestPath, gh.MobileBootstrap)

	cases := []struct {
		name          string
		authorization string
	}{
		{
			name: "missing_authorization",
		},
		{
			name:          "unverified_bearer_token",
			authorization: "Bearer synthetic-invalid-token",
		},
		{
			name:          "unsupported_auth_scheme",
			authorization: "Basic synthetic-credentials",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(
				t.Context(),
				http.MethodGet,
				mobileBootstrapTestPath,
				nil,
			)

			if tc.authorization != "" {
				req.Header.Set(
					"Authorization",
					tc.authorization,
				)
			}

			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)

			if rec.Code != http.StatusUnauthorized {
				t.Fatalf(
					"HTTP status=%d, want=%d",
					rec.Code,
					http.StatusUnauthorized,
				)
			}

			var body struct {
				Error string `json:"error"`
			}

			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode error response: %v", err)
			}

			if body.Error != "UNAUTHENTICATED" {
				t.Fatalf(
					"error=%q, want UNAUTHENTICATED",
					body.Error,
				)
			}

			if !strings.HasPrefix(
				rec.Header().Get("Content-Type"),
				"application/json",
			) {
				t.Fatal("authentication error must return JSON")
			}
		})
	}
}

func TestMobileBootstrapWithMockStaff(t *testing.T) {
	gin.SetMode(gin.TestMode)

	storeID := uuid.New()
	userID := uuid.New()

	mockStaff := &service.AuthenticatedStaff{
		Staff: service.StaffIdentity{
			UserID:   userID,
			FullName: "Test Owner",
			Role:     domain.RoleOwner,
			Store: service.StaffStore{
				ID:   storeID,
				Slug: "integration-cafe",
				Name: "Integration Cafe",
			},
		},
		SessionID: uuid.New(),
		Permissions: []rbac.Permission{
			rbac.OrderPOSCreate,
			rbac.CatalogManage,
			rbac.ReportFinanceRead,
		},
	}

	r := gin.New()

	r.Use(func(c *gin.Context) {
		c.Set(staffContextKey, mockStaff)
		c.Next()
	})

	const platformKey = "synthetic-platform-key"

	gh := NewGovernanceHandler(nil, platformKey)

	r.GET(mobileBootstrapTestPath, gh.MobileBootstrap)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		mobileBootstrapTestPath,
		nil,
	)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	// Authenticated requests must fail closed when governance
	// dependencies are unavailable.

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf(
			"HTTP status=%d, want=%d",
			rec.Code,
			http.StatusServiceUnavailable,
		)
	}

	if !json.Valid(rec.Body.Bytes()) {
		t.Fatal("service unavailable response must be valid JSON")
	}

	for _, secret := range []string{
		platformKey,
		mockStaff.SessionID.String(),
	} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatal("error response leaked sensitive information")
		}
	}
}

func TestMobileBootstrapDomainContract(t *testing.T) {
	storeID := uuid.New()
	userID := uuid.New()

	const cdn = "https://cdn.abbdullaziz.online/brand/cassy/"

	res := domain.MobileBootstrapResponse{
		StoreID:   storeID,
		StoreSlug: "integration-cafe",
		StoreName: "Integration Cafe",

		AppBrand: domain.MobileAppBrandInfo{
			DisplayName:       "Cassy",
			MonogramText:      "CS",
			BundleID:          "com.azuredevid.cassy",
			VectorMonogramURL: cdn + "CassyMonogramVector.svg",
			VectorLogoURL:     cdn + "CassyLogoLightVector.svg",
			VectorIconURL:     cdn + "CassyAppIconDarkSquircle.svg",
		},

		POSLayout: domain.MobilePOSLayoutInfo{
			TabletOrientation:      "landscape_primary",
			LayoutMode:             "master_detail_toast",
			AutoLockSeconds:        300,
			TabularNumbersEnforced: true,
			MinTouchTargetPx:       48,
		},

		Hardware: domain.MobileHardwareInfo{
			DefaultPrinterInterface: "lan_tcp",
			DefaultPrinterPort:      9100,
			CashDrawerKickOnCash:    true,
			CashDrawerPulseHex:      "1B700019FA",
			KDSAutoRefreshSeconds:   5,
			KDSSoundAlertEnabled:    true,
		},

		PaymentGateway: domain.MobilePaymentGatewayInfo{
			Provider:                  "midtrans",
			Environment:               "sandbox",
			ClientKey:                 "synthetic-public-client-key",
			MerchantID:                "synthetic-merchant",
			IsEnabled:                 true,
			ValidationStatus:          "valid",
			FallbackStaticQRISEnabled: true,
		},

		StaffSession: domain.MobileStaffSessionInfo{
			UserID:   userID,
			FullName: "Test Owner",
			Role:     "owner",
			Email:    "owner@example.test",
			Permissions: []string{
				"pos.access",
				"catalog.manage",
			},
		},
	}

	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal bootstrap response: %v", err)
	}

	var parsed map[string]any

	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal bootstrap JSON: %v", err)
	}

	assertFields := func(
		t *testing.T,
		actual map[string]any,
		expected map[string]any,
	) {
		t.Helper()

		for key, want := range expected {
			got, exists := actual[key]

			if !exists {
				t.Errorf("required JSON field %q is missing", key)
				continue
			}

			if !reflect.DeepEqual(got, want) {
				t.Errorf(
					"field %s=%v, want=%v",
					key,
					got,
					want,
				)
			}
		}
	}

	object := func(t *testing.T, key string) map[string]any {
		t.Helper()

		value, ok := parsed[key].(map[string]any)

		if !ok || value == nil {
			t.Fatalf("field %q must be a JSON object", key)
		}

		return value
	}

	t.Run("StoreIdentity", func(t *testing.T) {
		assertFields(t, parsed, map[string]any{
			"store_id":   storeID.String(),
			"store_slug": "integration-cafe",
			"store_name": "Integration Cafe",
		})
	})

	t.Run("AppBrand", func(t *testing.T) {
		assertFields(t, object(t, "app_brand"), map[string]any{
			"display_name":        "Cassy",
			"monogram_text":       "CS",
			"bundle_id":           "com.azuredevid.cassy",
			"vector_monogram_url": cdn + "CassyMonogramVector.svg",
			"vector_logo_url":     cdn + "CassyLogoLightVector.svg",
			"vector_icon_url":     cdn + "CassyAppIconDarkSquircle.svg",
		})
	})

	t.Run("POSLayout", func(t *testing.T) {
		assertFields(t, object(t, "pos_layout"), map[string]any{
			"tablet_orientation":       "landscape_primary",
			"layout_mode":              "master_detail_toast",
			"auto_lock_seconds":        float64(300),
			"tabular_numbers_enforced": true,
			"min_touch_target_px":      float64(48),
		})
	})

	t.Run("Hardware", func(t *testing.T) {
		assertFields(t, object(t, "hardware"), map[string]any{
			"default_printer_interface": "lan_tcp",
			"default_printer_port":      float64(9100),
			"cash_drawer_kick_on_cash":  true,
			"cash_drawer_pulse_hex":     "1B700019FA",
			"kds_auto_refresh_seconds":  float64(5),
			"kds_sound_alert_enabled":   true,
		})
	})

	t.Run("PaymentGateway", func(t *testing.T) {
		assertFields(t, object(t, "payment_gateway"), map[string]any{
			"provider":                     "midtrans",
			"environment":                  "sandbox",
			"client_key":                   "synthetic-public-client-key",
			"merchant_id":                  "synthetic-merchant",
			"is_enabled":                   true,
			"validation_status":            "valid",
			"fallback_static_qris_enabled": true,
		})
	})

	t.Run("StaffSession", func(t *testing.T) {
		assertFields(t, object(t, "staff_session"), map[string]any{
			"user_id":   userID.String(),
			"full_name": "Test Owner",
			"role":      "owner",
			"email":     "owner@example.test",
			"permissions": []any{
				"pos.access",
				"catalog.manage",
			},
		})
	})

	t.Run("NoSensitiveCredentialFields", func(t *testing.T) {
		forbidden := map[string]struct{}{
			"server_key":                {},
			"midtrans_server_key":       {},
			"signature_secret_key":      {},
			"signature_key":             {},
			"credential_hash":           {},
			"credential_encryption_key": {},
			"api_secret":                {},
			"jwt_secret_key":            {},
			"access_token":              {},
			"refresh_token":             {},
			"session_token":             {},
			"session_id":                {},
			"pin":                       {},
			"pin_hash":                  {},
			"owner_pin":                 {},
			"password":                  {},
			"password_hash":             {},
			"smtp_password":             {},
			"database_url":              {},
		}

		var inspect func(path string, value any)

		inspect = func(path string, value any) {
			switch v := value.(type) {
			case map[string]any:
				for key, child := range v {
					childPath := path + "." + key

					if _, exists := forbidden[strings.ToLower(key)]; exists {
						t.Errorf(
							"forbidden bootstrap field: %s",
							childPath,
						)
					}

					inspect(childPath, child)
				}

			case []any:
				for _, child := range v {
					inspect(path+"[]", child)
				}
			}
		}

		inspect("$", parsed)
	})

	t.Run("JSONRoundTrip", func(t *testing.T) {
		var decoded domain.MobileBootstrapResponse

		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("decode typed bootstrap response: %v", err)
		}

		if !reflect.DeepEqual(res, decoded) {
			t.Fatal("bootstrap response changed during JSON round-trip")
		}
	})
}
