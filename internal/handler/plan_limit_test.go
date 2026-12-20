package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

func TestPlanLimitErrorMapsTo402(t *testing.T) {
	gin.SetMode(gin.TestMode)

	writers := []struct {
		name  string
		write func(*gin.Context, error)
	}{
		{"writeServiceError", writeServiceError},
		{"lifecycleError", lifecycleError},
	}

	resources := []service.PlanResource{
		service.PlanResourceProducts,
		service.PlanResourceStaff,
		service.PlanResourceDevices,
		service.PlanResourceTables,
		service.PlanResourcePrinters,
	}

	const (
		limit    = 100
		planCode = "starter_umkm"
	)

	for _, writer := range writers {
		for _, resource := range resources {
			planErr := &service.PlanLimitError{
				Resource: resource,
				Limit:    limit,
				PlanCode: planCode,
			}

			cases := []struct {
				name string
				err  error
			}{
				{"direct", planErr},
				{"wrapped", fmt.Errorf("transaction: %w", planErr)},
				{"nested", fmt.Errorf("operation: %w",
					fmt.Errorf("transaction: %w", planErr))},
			}

			for _, tc := range cases {
				name := fmt.Sprintf(
					"%s/%s/%s",
					writer.name,
					resource,
					tc.name,
				)

				t.Run(name, func(t *testing.T) {
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)

					c.Request = httptest.NewRequest(
						http.MethodPost,
						"/",
						nil,
					)

					writer.write(c, tc.err)

					resp := w.Result()
					defer resp.Body.Close()

					if resp.StatusCode != http.StatusPaymentRequired {
						t.Fatalf(
							"status = %d, want 402; body=%s",
							resp.StatusCode,
							w.Body.String(),
						)
					}

					if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
						t.Fatalf("unexpected Content-Type: %q", ct)
					}

					var body struct {
						Code     string `json:"code"`
						Error    string `json:"error"`
						Resource string `json:"resource"`
						Limit    int    `json:"limit"`
						PlanCode string `json:"plan_code"`
					}

					if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
						t.Fatalf("decode response: %v", err)
					}

					if body.Code != "PLAN_LIMIT_REACHED" ||
						body.Resource != string(resource) ||
						body.Limit != limit ||
						body.PlanCode != planCode ||
						strings.TrimSpace(body.Error) == "" {
						t.Fatalf("unexpected response: %+v", body)
					}

					if resource == service.PlanResourceProducts &&
						!strings.Contains(body.Error, "100 menu aktif") {
						t.Errorf("unexpected product limit message: %q", body.Error)
					}

					for _, internal := range []string{
						"transaction:",
						"operation:",
					} {
						if strings.Contains(body.Error, internal) {
							t.Errorf(
								"internal error context leaked: %q",
								body.Error,
							)
						}
					}
				})
			}
		}
	}
}

func TestPlanResourceLabelsCoverEveryResource(t *testing.T) {
	resources := []service.PlanResource{
		service.PlanResourceProducts,
		service.PlanResourceStaff,
		service.PlanResourceDevices,
		service.PlanResourceTables,
		service.PlanResourcePrinters,
	}

	seen := make(map[string]service.PlanResource)

	for _, resource := range resources {
		t.Run(string(resource), func(t *testing.T) {
			label, exists := planResourceLabels[resource]
			label = strings.TrimSpace(label)

			if !exists || label == "" {
				t.Fatalf("missing owner-facing label for %s", resource)
			}

			if previous, exists := seen[label]; exists {
				t.Fatalf(
					"duplicate label %q for %s and %s",
					label,
					previous,
					resource,
				)
			}

			seen[label] = resource
		})
	}
}

// TestWriteCatalogLeavesSharedViewIntact ensures concurrent responses
// do not mutate the shared catalog representation.
func TestWriteCatalogLeavesSharedViewIntact(t *testing.T) {
	gin.SetMode(gin.TestMode)

	generated := time.Date(
		2026, 11, 16, 9, 0, 0, 0,
		time.UTC,
	)

	shared := &service.CatalogView{
		GeneratedAt: generated,
	}

	before, err := json.Marshal(shared)
	if err != nil {
		t.Fatalf("marshal initial catalog: %v", err)
	}

	const (
		requests     = 32
		cacheControl = "public, max-age=30"
	)

	type result struct {
		status       int
		etag         string
		cacheControl string
		body         []byte
	}

	results := make([]result, requests)

	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range results {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			<-start

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)

			c.Request = httptest.NewRequest(
				http.MethodGet,
				"/",
				nil,
			)

			writeCatalog(c, shared, cacheControl)

			resp := w.Result()
			defer resp.Body.Close()

			results[i] = result{
				status:       resp.StatusCode,
				etag:         resp.Header.Get("ETag"),
				cacheControl: resp.Header.Get("Cache-Control"),
				body:         bytes.Clone(w.Body.Bytes()),
			}
		}(i)
	}

	close(start)
	wg.Wait()

	after, err := json.Marshal(shared)
	if err != nil {
		t.Fatalf("marshal final catalog: %v", err)
	}

	if !bytes.Equal(before, after) ||
		!shared.GeneratedAt.Equal(generated) {
		t.Fatal("writeCatalog mutated the shared catalog")
	}

	expected := results[0]

	if expected.etag == "" {
		t.Fatal("catalog response must include ETag")
	}

	for i, got := range results {
		if got.status != http.StatusOK {
			t.Errorf("request %d: status = %d, want 200", i, got.status)
		}

		if got.etag != expected.etag {
			t.Errorf("request %d: inconsistent ETag", i)
		}

		if got.cacheControl != cacheControl {
			t.Errorf(
				"request %d: Cache-Control = %q",
				i,
				got.cacheControl,
			)
		}

		if !bytes.Equal(got.body, expected.body) {
			t.Errorf("request %d: inconsistent catalog body", i)
		}

		var body struct {
			GeneratedAt time.Time `json:"generated_at"`
		}

		if err := json.Unmarshal(got.body, &body); err != nil {
			t.Errorf("request %d: invalid JSON: %v", i, err)
			continue
		}

		if !body.GeneratedAt.Equal(generated) {
			t.Errorf(
				"request %d: generated_at = %v, want %v",
				i,
				body.GeneratedAt,
				generated,
			)
		}
	}
}

// TestWriteCatalogConditionalRequest verifies HTTP cache validation
// using If-None-Match and the current catalog ETag.
func TestWriteCatalogConditionalRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const cacheControl = "public, max-age=30"

	view := &service.CatalogView{
		GeneratedAt: time.Date(
			2026, 11, 16, 9, 0, 0, 0,
			time.UTC,
		),
	}

	r := gin.New()

	r.GET("/catalog", func(c *gin.Context) {
		writeCatalog(c, view, cacheControl)
	})

	request := func(ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodGet,
			"/catalog",
			nil,
		)

		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		return w
	}

	initial := request("")
	resp := initial.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial request: status = %d", resp.StatusCode)
	}

	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("initial response has no ETag")
	}

	opaqueTag := strings.TrimPrefix(etag, "W/")

	if len(opaqueTag) < 2 ||
		!strings.HasPrefix(opaqueTag, `"`) ||
		!strings.HasSuffix(opaqueTag, `"`) {
		t.Fatalf("invalid ETag format: %q", etag)
	}

	cases := []struct {
		name  string
		match string
		want  int
	}{
		{
			name: "no_validator",
			want: http.StatusOK,
		},
		{
			name:  "matching_etag",
			match: etag,
			want:  http.StatusNotModified,
		},
		{
			name:  "non_matching_etag",
			match: `"outdated-catalog"`,
			want:  http.StatusOK,
		},
		{
			name:  "weak_comparison",
			match: "W/" + opaqueTag,
			want:  http.StatusNotModified,
		},
		{
			name:  "multiple_etags",
			match: `"old-catalog", ` + etag,
			want:  http.StatusNotModified,
		},
		{
			name:  "wildcard",
			match: "*",
			want:  http.StatusNotModified,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := request(tc.match)
			resp := w.Result()
			defer resp.Body.Close()

			if resp.StatusCode != tc.want {
				t.Fatalf(
					"status = %d, want %d; body=%s",
					resp.StatusCode,
					tc.want,
					w.Body.String(),
				)
			}

			if got := resp.Header.Get("ETag"); got != etag {
				t.Errorf("ETag = %q, want %q", got, etag)
			}

			if got := resp.Header.Get("Cache-Control"); got != cacheControl {
				t.Errorf("Cache-Control = %q, want %q", got, cacheControl)
			}

			if tc.want == http.StatusNotModified {
				if w.Body.Len() != 0 {
					t.Fatal("304 response must not contain a body")
				}
				return
			}

			if !bytes.Equal(w.Body.Bytes(), initial.Body.Bytes()) {
				t.Fatal("unchanged catalog returned different content")
			}
		})
	}
}

func TestQuoteResponsesAreNeverCached(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := NewPOSHandler(nil, nil, nil)
	r := gin.New()

	r.POST("/pos/orders/quote", h.QuoteOrder)
	r.POST("/public/stores/:slug/orders/quote", h.PublicQuoteOrder)

	paths := []string{
		"/pos/orders/quote",
		"/public/stores/kopi/orders/quote",
	}

	cases := []struct {
		name string
		body string
	}{
		{"malformed_json", "{"},
		{"empty_body", ""},
		{"truncated_json", `{"items":[`},
	}

	for _, path := range paths {
		for _, tc := range cases {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(
					http.MethodPost,
					path,
					strings.NewReader(tc.body),
				)

				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("If-None-Match", `"old-quote"`)

				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)

				resp := w.Result()
				defer resp.Body.Close()

				if resp.StatusCode != http.StatusBadRequest {
					t.Fatalf(
						"status = %d, want 400; body=%s",
						resp.StatusCode,
						w.Body.String(),
					)
				}

				if got := resp.Header.Get("Cache-Control"); got != "no-store" {
					t.Errorf("Cache-Control = %q, want no-store", got)
				}

				if got := resp.Header.Get("ETag"); got != "" {
					t.Errorf("quote error unexpectedly contains ETag: %q", got)
				}

				if !json.Valid(w.Body.Bytes()) {
					t.Errorf("invalid JSON response: %s", w.Body.String())
				}
			})
		}
	}
}

func TestPairingTokenInvalidMapsTo401(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "direct",
			err:  service.ErrPairingTokenInvalid,
		},
		{
			name: "wrapped",
			err: fmt.Errorf(
				"pairing failed: %w",
				service.ErrPairingTokenInvalid,
			),
		},
		{
			name: "nested",
			err: fmt.Errorf(
				"transaction: %w",
				fmt.Errorf("pairing: %w", service.ErrPairingTokenInvalid),
			),
		},
	}

	var expected map[string]any

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)

			c.Request = httptest.NewRequest(
				http.MethodPost,
				"/pos/devices/pair",
				nil,
			)

			writeDeviceError(c, tc.err)

			resp := w.Result()
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf(
					"status = %d, want 401; body=%s",
					resp.StatusCode,
					w.Body.String(),
				)
			}

			var body map[string]any

			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("decode response: %v", err)
			}

			code, _ := body["code"].(string)
			if code == "" {
				code, _ = body["error"].(string)
			}

			if code != "PAIRING_TOKEN_INVALID" {
				t.Fatalf("unexpected error code: %q", code)
			}

			if expected == nil {
				expected = body
			} else if !reflect.DeepEqual(body, expected) {
				t.Fatalf(
					"wrapped error changed public response: %+v",
					body,
				)
			}

			for _, internal := range []string{
				"pairing failed:",
				"transaction:",
				"pairing:",
			} {
				if strings.Contains(w.Body.String(), internal) {
					t.Errorf("internal error context leaked: %q", internal)
				}
			}
		})
	}
}

func TestPairingAndDeviceErrorsRemainDistinct(t *testing.T) {
	if errors.Is(service.ErrPairingTokenInvalid, service.ErrDeviceInvalid) ||
		errors.Is(service.ErrDeviceInvalid, service.ErrPairingTokenInvalid) {
		t.Fatal("pairing token and device credential errors must remain distinct")
	}
}
