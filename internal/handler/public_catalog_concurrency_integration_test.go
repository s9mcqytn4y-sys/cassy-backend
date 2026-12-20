package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/database"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

// TestIntegrationPublicCatalogConcurrent verifies PM-E6:
// concurrent catalog responses, representation consistency,
// conditional HTTP caching, and tenant isolation.
func TestIntegrationPublicCatalogConcurrent(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_APP_DATABASE_URL"))
	migratorDSN := strings.TrimSpace(os.Getenv("TEST_MIGRATOR_DATABASE_URL"))

	if dsn == "" || migratorDSN == "" {
		t.Skip("TEST_APP_DATABASE_URL and TEST_MIGRATOR_DATABASE_URL required")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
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

	type fixture struct {
		slug        string
		productName string
	}

	newFixture := func(name string, price int64) fixture {
		t.Helper()

		suffix := uuid.NewString()[:8]
		f := fixture{
			slug:        "catalog-" + name + "-" + suffix,
			productName: "Product-" + name + "-" + suffix,
		}

		storeID, _, err := service.BootstrapStore(
			ctx,
			migratorDB,
			service.BootstrapStoreInput{
				Slug:       f.slug,
				StoreName:  "Catalog Test " + name,
				OwnerName:  "Owner Test",
				OwnerEmail: f.slug + "@example.test",
				PIN:        "739164",
			},
		)
		if err != nil {
			t.Fatalf("bootstrap tenant: %v", err)
		}

		productID := uuid.New()

		err = database.WithTenantTx(ctx, db, storeID, func(tx *sqlx.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO products (
					id,
					store_id,
					name,
					base_price,
					product_type,
					prep_station,
					is_available,
					track_stock
				)
				VALUES (
					$1, $2, $3, $4,
					'ready_to_serve', 'none', true, false
				)
			`, productID, storeID, f.productName, price); err != nil {
				return err
			}

			_, err := tx.ExecContext(ctx, `
				INSERT INTO product_variants (
					store_id,
					product_id,
					name,
					price,
					is_default
				)
				VALUES ($1, $2, 'Reguler', $3, true)
			`, storeID, productID, price)

			return err
		})
		if err != nil {
			t.Fatalf("create catalog fixture: %v", err)
		}

		return f
	}

	tenants := []fixture{
		newFixture("alpha", 15000),
		newFixture("beta", 32000),
	}

	gin.SetMode(gin.TestMode)

	ch := handler.NewCatalogHandler(
		service.NewCatalogService(db),
	)

	r := gin.New()

	const (
		catalogBase = "/api/v1/public/stores/"
		cachePolicy = "public, max-age=30, stale-while-revalidate=30"
		requests    = 64
	)

	r.GET(
		catalogBase+":slug/catalog",
		ch.PublicCatalog,
	)

	type response struct {
		status       int
		etag         string
		cacheControl string
		contentType  string
		body         []byte
	}

	request := func(slug, ifNoneMatch string) response {
		req := httptest.NewRequest(
			http.MethodGet,
			catalogBase+slug+"/catalog",
			nil,
		).WithContext(ctx)

		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		resp := w.Result()
		defer resp.Body.Close()

		return response{
			status:       resp.StatusCode,
			etag:         resp.Header.Get("ETag"),
			cacheControl: resp.Header.Get("Cache-Control"),
			contentType:  resp.Header.Get("Content-Type"),
			body:         bytes.Clone(w.Body.Bytes()),
		}
	}

	expectCatalog := func(
		got response,
		tenantIndex int,
	) {
		t.Helper()

		f := tenants[tenantIndex]
		other := tenants[1-tenantIndex]

		if got.status != http.StatusOK {
			t.Fatalf("catalog status=%d, want 200", got.status)
		}

		if got.cacheControl != cachePolicy {
			t.Fatalf("unexpected Cache-Control: %q", got.cacheControl)
		}

		if !strings.HasPrefix(got.contentType, "application/json") {
			t.Fatalf("unexpected Content-Type: %q", got.contentType)
		}

		tag := strings.TrimPrefix(got.etag, "W/")

		if len(tag) < 2 ||
			!strings.HasPrefix(tag, `"`) ||
			!strings.HasSuffix(tag, `"`) {
			t.Fatalf("invalid ETag: %q", got.etag)
		}

		if !json.Valid(got.body) {
			t.Fatal("catalog response is not valid JSON")
		}

		if !bytes.Contains(got.body, []byte(f.productName)) {
			t.Fatal("catalog is missing its tenant product")
		}

		if bytes.Contains(got.body, []byte(other.productName)) {
			t.Fatal("cross-tenant catalog content leakage")
		}
	}

	// 1. Concurrent requests against two independent tenants.
	results := make([]response, requests)

	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range results {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			<-start

			tenantIndex := i % len(tenants)

			results[i] = request(
				tenants[tenantIndex].slug,
				"",
			)
		}(i)
	}

	close(start)
	wg.Wait()

	baseline := []response{
		results[0],
		results[1],
	}

	for i, got := range results {
		tenantIndex := i % len(tenants)

		expectCatalog(got, tenantIndex)

		expected := baseline[tenantIndex]

		if got.etag != expected.etag {
			t.Fatalf(
				"request %d: inconsistent ETag for tenant %d",
				i,
				tenantIndex,
			)
		}

		if !bytes.Equal(got.body, expected.body) {
			t.Fatalf(
				"request %d: inconsistent representation for tenant %d",
				i,
				tenantIndex,
			)
		}
	}

	if baseline[0].etag == baseline[1].etag {
		t.Fatal("different tenant catalogs share an identical ETag")
	}

	// 2. Matching ETag returns 304 without a response body.
	for i, tenant := range tenants {
		t.Run("conditional_"+tenant.slug, func(t *testing.T) {
			expected := baseline[i]

			res := request(
				tenant.slug,
				expected.etag,
			)

			if res.status != http.StatusNotModified {
				t.Fatalf("status=%d, want 304", res.status)
			}

			if len(res.body) != 0 {
				t.Fatal("304 response must not contain a body")
			}

			if res.etag != expected.etag {
				t.Fatal("304 response changed the ETag")
			}

			if res.cacheControl != cachePolicy {
				t.Fatal("304 response lost its cache policy")
			}
		})
	}

	// 3. An outdated ETag must return the current representation.
	for i, tenant := range tenants {
		res := request(
			tenant.slug,
			`"outdated-catalog"`,
		)

		expectCatalog(res, i)

		if res.etag != baseline[i].etag {
			t.Fatal("conditional request returned an unexpected ETag")
		}
	}

	// 4. Another tenant's ETag must never validate this catalog.
	for i, tenant := range tenants {
		res := request(
			tenant.slug,
			baseline[1-i].etag,
		)

		expectCatalog(res, i)

		if res.etag != baseline[i].etag {
			t.Fatal("cross-tenant cache validator contamination")
		}
	}

	// 5. Concurrent conditional requests remain consistent.
	wg = sync.WaitGroup{}
	start = make(chan struct{})

	for i := range results {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			<-start

			tenantIndex := i % len(tenants)

			results[i] = request(
				tenants[tenantIndex].slug,
				baseline[tenantIndex].etag,
			)
		}(i)
	}

	close(start)
	wg.Wait()

	for i, got := range results {
		tenantIndex := i % len(tenants)

		if got.status != http.StatusNotModified ||
			got.etag != baseline[tenantIndex].etag ||
			got.cacheControl != cachePolicy ||
			len(got.body) != 0 {
			t.Fatalf(
				"conditional request %d returned an inconsistent response",
				i,
			)
		}
	}

	// 6. Unknown stores must not receive another tenant's catalog.
	unknown := request(
		"unknown-"+uuid.NewString(),
		"",
	)

	if unknown.status != http.StatusNotFound {
		t.Fatalf("unknown store status=%d, want 404", unknown.status)
	}

	for _, tenant := range tenants {
		if bytes.Contains(unknown.body, []byte(tenant.productName)) {
			t.Fatal("unknown store response contains tenant data")
		}
	}

	// 7. Verify neither tenant's cached representation was mutated.
	for i, tenant := range tenants {
		res := request(tenant.slug, "")

		expectCatalog(res, i)

		if res.etag != baseline[i].etag ||
			!bytes.Equal(stableCatalogJSON(t, res.body), stableCatalogJSON(t, baseline[i].body)) {
			t.Fatal("catalog representation changed after concurrent access")
		}
	}
}

func stableCatalogJSON(t *testing.T, body []byte) []byte {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	if _, hasTimestamp := fields["generated_at"]; !hasTimestamp {
		t.Fatal("missing catalog generated_at")
	}
	delete(fields, "generated_at")
	stable, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return stable
}
