package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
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
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/storage"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/repository/postgres"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationMedia verifies B3 media upload processing, image
// validation, metadata removal, tenant isolation, RBAC, audit integrity,
// completion idempotency, and catalog mass-assignment protection.
//
// Run against a disposable integration database.
func TestIntegrationMedia(t *testing.T) {
	const maxUploadBytes = 5 << 20

	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(
		os.Getenv("TEST_MIGRATOR_DATABASE_URL"),
	)

	if dsn == "" || migratorDSN == "" {
		t.Skip("integration database URLs not configured")
	}

	ctx, cancel := context.WithTimeout(
		t.Context(),
		90*time.Second,
	)
	defer cancel()

	db, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: dsn,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	migratorDB, err := database.NewPostgresDB(&config.Config{
		DatabaseURL: migratorDSN,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = migratorDB.Close()
	})

	// Isolated tenant fixtures.

	const pin = "482913"

	suffix := uuid.NewString()[:8]
	primarySlug := "media-" + suffix
	foreignSlug := "media-foreign-" + suffix

	ownerEmail := "media.owner." + suffix + "@example.test"
	cashierEmail := "media.cashier." + suffix + "@example.test"
	foreignEmail := "media.foreign." + suffix + "@example.test"

	primaryID, ownerID, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       primarySlug,
			StoreName:  "Media Integration Store",
			OwnerName:  "Test Owner",
			OwnerEmail: ownerEmail,
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap primary store: %v", err)
	}

	foreignID, _, err := service.BootstrapStore(
		ctx,
		migratorDB,
		service.BootstrapStoreInput{
			Slug:       foreignSlug,
			StoreName:  "Foreign Media Store",
			OwnerName:  "Foreign Test Owner",
			OwnerEmail: foreignEmail,
			PIN:        pin,
		},
	)
	if err != nil {
		t.Fatalf("bootstrap foreign store: %v", err)
	}

	inStore := func(
		t *testing.T,
		storeID uuid.UUID,
		fn func(tx *sqlx.Tx) error,
	) {
		t.Helper()

		if err := database.WithTenantTx(ctx, db, storeID, fn); err != nil {
			t.Fatalf("tenant transaction: %v", err)
		}
	}

	inStore(t, primaryID, func(tx *sqlx.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO users (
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
				'Test Cashier',
				'cashier',
				pin_hash,
				true,
				NOW()
			FROM users
			WHERE store_id = $1 AND id = $2`,
			primaryID,
			ownerID,
			cashierEmail,
		)

		return err
	})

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

	bucket := storage.NewMemory()

	mh := handler.NewMediaHandler(
		service.NewMediaService(db, bucket),
	)

	ch := handler.NewCatalogHandler(
		service.NewCatalogService(db),
	)

	r := gin.New()

	r.POST("/login", ah.Login)

	media := r.Group(
		"/media",
		ah.RequirePermission(rbac.CatalogManage),
	)

	media.POST("/uploads", mh.CreateUpload)
	media.POST("/uploads/:id/complete", mh.Complete)

	r.POST(
		"/catalog/products",
		ah.RequirePermission(rbac.CatalogManage),
		ch.CreateProduct,
	)

	r.PATCH(
		"/catalog/products/:id",
		ah.RequirePermission(rbac.CatalogManage),
		ch.UpdateProduct,
	)

	// HTTP helpers.

	call := func(
		t *testing.T,
		method, path, token string,
		body any,
	) *httptest.ResponseRecorder {
		t.Helper()

		var buf bytes.Buffer

		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode request: %v", err)
			}
		}

		req := httptest.NewRequestWithContext(
			ctx,
			method,
			path,
			&buf,
		)

		req.Header.Set("Content-Type", "application/json")

		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		return rec
	}

	requireStatus := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		want int,
	) {
		t.Helper()

		if res.Code != want {
			t.Fatalf("HTTP status=%d, want=%d", res.Code, want)
		}
	}

	decode := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		dst any,
	) {
		t.Helper()

		if err := json.Unmarshal(res.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	}

	requireError := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
		status int,
		code string,
	) {
		t.Helper()

		requireStatus(t, res, status)

		var body struct {
			Code string `json:"code"`
		}

		decode(t, res, &body)

		if body.Code != code {
			t.Fatalf("error code=%q, want=%q", body.Code, code)
		}
	}

	login := func(t *testing.T, slug, email string) string {
		t.Helper()

		res := call(t, http.MethodPost, "/login", "", map[string]string{
			"store_slug": slug,
			"email":      email,
			"pin":        pin,
		})

		requireStatus(t, res, http.StatusOK)

		var body struct {
			AccessToken string `json:"access_token"`
		}

		decode(t, res, &body)

		if body.AccessToken == "" {
			t.Fatal("login returned an empty access token")
		}

		return body.AccessToken
	}

	owner := login(t, primarySlug, ownerEmail)
	cashier := login(t, primarySlug, cashierEmail)
	foreignOwner := login(t, foreignSlug, foreignEmail)

	newProduct := func(t *testing.T, storeID uuid.UUID) uuid.UUID {
		t.Helper()

		id := uuid.New()

		inStore(t, storeID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				WITH p AS (
					INSERT INTO products (
						id,
						store_id,
						name,
						base_price,
						is_available
					)
					VALUES ($1, $2, $3, 0, true)
					RETURNING store_id, id
				)
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				SELECT store_id, id, 'Reguler', 10000, true
				FROM p`,
				id,
				storeID,
				"Media "+id.String()[:8],
			)

			return err
		})

		return id
	}

	productImage := func(
		t *testing.T,
		storeID, productID uuid.UUID,
	) string {
		t.Helper()

		var imageURL string

		inStore(t, storeID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &imageURL, `
				SELECT COALESCE(image_url, '')
				FROM products
				WHERE store_id = $1 AND id = $2`,
				storeID, productID,
			)
		})

		return imageURL
	}

	imageAudits := func(t *testing.T, productID uuid.UUID) int {
		t.Helper()

		var count int

		inStore(t, primaryID, func(tx *sqlx.Tx) error {
			return tx.GetContext(ctx, &count, `
				SELECT COUNT(*)
				FROM audit_logs
				WHERE store_id = $1
				  AND action = 'PRODUCT_IMAGE_CHANGED'
				  AND reference_id = $2`,
				primaryID, productID.String(),
			)
		})

		return count
	}

	// JPEG fixture with a synthetic EXIF APP1 segment.

	photo := func(t *testing.T, w, h int) []byte {
		t.Helper()

		img := image.NewRGBA(image.Rect(0, 0, w, h))

		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetRGBA(x, y, color.RGBA{
					R: uint8(x),
					G: uint8(y),
					B: 120,
					A: 255,
				})
			}
		}

		var buf bytes.Buffer

		if err := jpeg.Encode(
			&buf,
			img,
			&jpeg.Options{Quality: 90},
		); err != nil {
			t.Fatalf("encode JPEG fixture: %v", err)
		}

		exif := []byte(
			"Exif\x00\x00" +
				"II\x2a\x00\x08\x00\x00\x00" +
				"\x02\x00" +
				"\x0e\x01\x02\x00\x0b\x00\x00\x00\x26\x00\x00\x00" +
				"\x12\x01\x03\x00\x01\x00\x00\x00\x01\x00\x00\x00" +
				"\x00\x00\x00\x00" +
				"GPS-SECRET\x00",
		)

		size := len(exif) + 2

		data := buf.Bytes()
		result := make([]byte, 0, len(data)+len(exif)+4)

		result = append(result, data[:2]...)
		result = append(
			result,
			0xFF,
			0xE1,
			byte(size>>8),
			byte(size),
		)
		result = append(result, exif...)
		result = append(result, data[2:]...)

		if _, err := jpeg.DecodeConfig(bytes.NewReader(result)); err != nil {
			t.Fatalf("invalid JPEG fixture: %v", err)
		}

		return result
	}

	type ticket struct {
		ID        uuid.UUID         `json:"id"`
		UploadURL string            `json:"upload_url"`
		Method    string            `json:"method"`
		Headers   map[string]string `json:"headers"`
	}

	start := func(
		t *testing.T,
		token string,
		productID uuid.UUID,
		contentType string,
		size int,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			t,
			http.MethodPost,
			"/media/uploads",
			token,
			map[string]any{
				"kind":         "product_image",
				"product_id":   productID,
				"content_type": contentType,
				"size":         size,
			},
		)
	}

	keyOf := func(tk ticket) string {
		return strings.TrimPrefix(tk.UploadURL, "memory://")
	}

	mustStart := func(
		t *testing.T,
		productID uuid.UUID,
		contentType string,
		size int,
	) ticket {
		t.Helper()

		res := start(t, owner, productID, contentType, size)
		requireStatus(t, res, http.StatusCreated)

		var tk ticket
		decode(t, res, &tk)

		if tk.ID == uuid.Nil ||
			tk.Method != http.MethodPut ||
			tk.Headers["Content-Type"] != contentType ||
			!strings.HasPrefix(
				tk.UploadURL,
				"memory://uploads/"+primaryID.String()+"/",
			) {
			t.Fatal("invalid media upload ticket")
		}

		return tk
	}

	complete := func(
		t *testing.T,
		token string,
		id uuid.UUID,
	) *httptest.ResponseRecorder {
		t.Helper()

		return call(
			t,
			http.MethodPost,
			fmt.Sprintf("/media/uploads/%s/complete", id),
			token,
			nil,
		)
	}

	t.Run("HappyPath", func(t *testing.T) {
		productID := newProduct(t, primaryID)
		data := photo(t, 1600, 900)

		tk := mustStart(t, productID, "image/jpeg", len(data))

		bucket.Upload(keyOf(tk), data)

		done := complete(t, owner, tk.ID)
		requireStatus(t, done, http.StatusOK)

		var out service.CompletedMediaUpload
		decode(t, done, &out)

		if len(out.Variants) != 3 {
			t.Fatalf("variant count=%d, want 3", len(out.Variants))
		}

		expected := []struct {
			width  int
			height int
		}{
			{200, 113},
			{600, 338},
			{1200, 675},
		}

		keys := make(map[string]struct{})

		for i, variant := range out.Variants {
			want := expected[i]

			if variant.Width != want.width {
				t.Fatalf(
					"variant width=%d, want=%d",
					variant.Width, want.width,
				)
			}

			// Allow one pixel for integer aspect-ratio rounding.
			if variant.Height < want.height-1 ||
				variant.Height > want.height {
				t.Fatalf(
					"unexpected variant height: %d",
					variant.Height,
				)
			}

			const mediaBaseURL = "https://media.example.test/"

			if !strings.HasPrefix(variant.URL, mediaBaseURL) {
				t.Fatal("variant URL must use the configured media origin")
			}

			key := strings.TrimPrefix(variant.URL, mediaBaseURL)

			if _, exists := keys[key]; exists {
				t.Fatal("duplicate variant object key")
			}
			keys[key] = struct{}{}

			obj, contentType, ok := bucket.Object(key)

			if !ok || contentType != "image/jpeg" || len(obj) == 0 {
				t.Fatal("variant must be stored as a non-empty JPEG")
			}

			img, err := jpeg.Decode(bytes.NewReader(obj))
			if err != nil {
				t.Fatalf("decode processed JPEG: %v", err)
			}

			if img.Bounds().Dx() != variant.Width ||
				img.Bounds().Dy() != variant.Height {
				t.Fatal("stored image dimensions differ from response")
			}

			if bytes.Contains(obj, []byte("Exif\x00\x00")) ||
				bytes.Contains(obj, []byte("GPS-SECRET")) {
				t.Fatal("processed JPEG retained synthetic EXIF metadata")
			}
		}

		if out.ImageURL != out.Variants[1].URL {
			t.Fatal("product image must reference the 600px variant")
		}

		if _, _, ok := bucket.Object(keyOf(tk)); ok {
			t.Fatal("raw upload must be removed after processing")
		}

		if got := productImage(t, primaryID, productID); got != out.ImageURL {
			t.Fatal("product image URL was not persisted correctly")
		}

		if got := imageAudits(t, productID); got != 1 {
			t.Fatalf("image audit count=%d, want=1", got)
		}

		// Repeated completion must not duplicate side effects.

		requireError(
			t,
			complete(t, owner, tk.ID),
			http.StatusConflict,
			"MEDIA_ALREADY_COMPLETED",
		)

		if imageAudits(t, productID) != 1 {
			t.Fatal("duplicate completion generated another image audit")
		}

		if productImage(t, primaryID, productID) != out.ImageURL {
			t.Fatal("duplicate completion changed product image")
		}

		// Catalog mass assignment must not overwrite valid images.

		res := call(
			t,
			http.MethodPatch,
			fmt.Sprintf("/catalog/products/%s", productID),
			owner,
			map[string]any{
				"image_url": "https://invalid.example.test/image.jpg",
			},
		)

		requireStatus(t, res, http.StatusUnprocessableEntity)

		if !strings.Contains(res.Body.String(), "image_url") {
			t.Fatal("response must identify the protected field")
		}

		if productImage(t, primaryID, productID) != out.ImageURL {
			t.Fatal("catalog update overwrote the verified image")
		}

		if imageAudits(t, productID) != 1 {
			t.Fatal("rejected catalog update generated an image audit")
		}
	})

	t.Run("RejectsInvalidUploadRequests", func(t *testing.T) {
		productID := newProduct(t, primaryID)

		for _, tc := range []struct {
			name        string
			contentType string
			size        int
			want        int
		}{
			{
				"unsupported_gif",
				"image/gif",
				1000,
				http.StatusUnsupportedMediaType,
			},
			{
				"declared_size_above_limit",
				"image/jpeg",
				maxUploadBytes + 1,
				http.StatusRequestEntityTooLarge,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requireStatus(
					t,
					start(
						t,
						owner,
						productID,
						tc.contentType,
						tc.size,
					),
					tc.want,
				)
			})
		}

		res := call(
			t,
			http.MethodPost,
			"/media/uploads",
			owner,
			map[string]any{
				"kind":         "avatar",
				"content_type": "image/jpeg",
				"size":         1,
			},
		)

		requireStatus(t, res, http.StatusUnprocessableEntity)
	})

	t.Run("RejectsSpoofedAndInvalidImages", func(t *testing.T) {
		var pngBuf bytes.Buffer

		if err := png.Encode(
			&pngBuf,
			image.NewRGBA(image.Rect(0, 0, 300, 300)),
		); err != nil {
			t.Fatal(err)
		}

		cases := []struct {
			name         string
			data         []byte
			declaredSize int
			want         int
			errorCode    string
		}{
			{
				name: "spoofed_png",
				data: pngBuf.Bytes(),
				want: http.StatusUnsupportedMediaType,
			},
			{
				name:         "actual_size_above_limit",
				data:         make([]byte, maxUploadBytes+1),
				declaredSize: 1000,
				want:         http.StatusRequestEntityTooLarge,
			},
			{
				name:      "insufficient_dimensions",
				data:      photo(t, 150, 150),
				want:      http.StatusUnprocessableEntity,
				errorCode: "MEDIA_DIMENSIONS",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				productID := newProduct(t, primaryID)
				size := tc.declaredSize

				if size == 0 {
					size = len(tc.data)
				}

				tk := mustStart(t, productID, "image/jpeg", size)

				requireError(
					t,
					complete(t, owner, tk.ID),
					http.StatusConflict,
					"MEDIA_NOT_UPLOADED",
				)

				bucket.Upload(keyOf(tk), tc.data)

				res := complete(t, owner, tk.ID)

				if tc.errorCode != "" {
					requireError(t, res, tc.want, tc.errorCode)
				} else {
					requireStatus(t, res, tc.want)
				}

				if tc.name == "spoofed_png" {
					if _, _, ok := bucket.Object(keyOf(tk)); ok {
						t.Fatal("rejected spoofed upload must be removed")
					}
				}

				if productImage(t, primaryID, productID) != "" {
					t.Fatal("rejected upload modified product image")
				}

				if imageAudits(t, productID) != 0 {
					t.Fatal("rejected upload generated an image audit")
				}
			})
		}
	})

	t.Run("RejectsExpiredAndUnknownUpload", func(t *testing.T) {
		productID := newProduct(t, primaryID)
		data := photo(t, 400, 400)

		tk := mustStart(t, productID, "image/jpeg", len(data))

		bucket.Upload(keyOf(tk), data)

		inStore(t, primaryID, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(ctx, `
				UPDATE media_uploads
				SET created_at = NOW() - INTERVAL '1 hour',
				    expires_at = NOW() - INTERVAL '1 minute'
				WHERE store_id = $1 AND id = $2`,
				primaryID, tk.ID,
			)

			return err
		})

		requireStatus(
			t,
			complete(t, owner, tk.ID),
			http.StatusGone,
		)

		requireStatus(
			t,
			complete(t, owner, uuid.New()),
			http.StatusNotFound,
		)

		if productImage(t, primaryID, productID) != "" ||
			imageAudits(t, productID) != 0 {
			t.Fatal("expired upload changed product state")
		}
	})

	t.Run("TenantIsolationAndRBAC", func(t *testing.T) {
		productID := newProduct(t, primaryID)
		foreignProductID := newProduct(t, foreignID)

		requireStatus(
			t,
			start(t, owner, foreignProductID, "image/jpeg", 1000),
			http.StatusNotFound,
		)

		for _, tc := range []struct {
			name  string
			token string
			want  int
		}{
			{"cashier", cashier, http.StatusForbidden},
			{"unauthenticated", "", http.StatusUnauthorized},
			{"foreign_owner", foreignOwner, http.StatusNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requireStatus(
					t,
					start(t, tc.token, productID, "image/jpeg", 1000),
					tc.want,
				)
			})
		}

		data := photo(t, 800, 600)
		tk := mustStart(t, productID, "image/jpeg", len(data))

		bucket.Upload(keyOf(tk), data)

		requireStatus(
			t,
			complete(t, cashier, tk.ID),
			http.StatusForbidden,
		)

		requireStatus(
			t,
			complete(t, "", tk.ID),
			http.StatusUnauthorized,
		)

		requireStatus(
			t,
			complete(t, foreignOwner, tk.ID),
			http.StatusNotFound,
		)

		if productImage(t, primaryID, productID) != "" ||
			imageAudits(t, productID) != 0 {
			t.Fatal("unauthorized completion modified product state")
		}

		if _, _, ok := bucket.Object(keyOf(tk)); !ok {
			t.Fatal("unauthorized completion removed another tenant's upload")
		}

		requireStatus(
			t,
			complete(t, owner, tk.ID),
			http.StatusOK,
		)

		if productImage(t, primaryID, productID) == "" {
			t.Fatal("authorized completion failed to link product image")
		}

		if imageAudits(t, productID) != 1 {
			t.Fatal("authorized completion must generate one image audit")
		}
	})

	t.Run("ProductCreateRejectsDirectImageURL", func(t *testing.T) {
		res := call(
			t,
			http.MethodPost,
			"/catalog/products",
			owner,
			map[string]any{
				"name":      "Unverified Image " + suffix,
				"image_url": "https://invalid.example.test/image.jpg",
				"variants": []map[string]any{
					{
						"name":  "Reguler",
						"price": 10000,
					},
				},
			},
		)

		requireStatus(t, res, http.StatusUnprocessableEntity)

		if !strings.Contains(res.Body.String(), "image_url") {
			t.Fatal("response must identify the protected image field")
		}
	})
}
