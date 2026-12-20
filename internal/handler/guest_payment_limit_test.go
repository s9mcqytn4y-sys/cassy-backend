package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/service"
)

const (
	testGuestPaymentLimit = 20
	testGuestTableLimit   = 10
	testGuestIPLimit      = 120
)

// TestInitiatePaymentLimitedPerGuestSession verifies F1:
// payment attempts are limited per guest session, independently
// of other sessions and order identifiers.
func TestInitiatePaymentLimitedPerGuestSession(t *testing.T) {
	gin.SetMode(gin.TestMode)

	storeID := uuid.New()
	sessionID := uuid.New()
	otherSessionID := uuid.New()

	newRouter := func() *gin.Engine {
		h := NewGuestHandler(nil)
		router := gin.New()

		router.POST(
			"/orders/:id/payments",
			func(c *gin.Context) {
				id := sessionID

				if c.GetHeader("X-Test-Session") == "other" {
					id = otherSessionID
				}

				c.Set(
					guestContextKey,
					&service.GuestIdentity{
						StoreID:   storeID,
						SessionID: id,
					},
				)
			},
			h.InitiatePayment,
		)

		return router
	}

	post := func(
		router *gin.Engine,
		session string,
	) *httptest.ResponseRecorder {
		req := httptest.NewRequest(
			http.MethodPost,
			"/orders/"+uuid.NewString()+"/payments",
			strings.NewReader(""),
		)

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(CSRFHeader, "1")
		req.Header.Set("X-Test-Session", session)

		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)

		return res
	}

	assertValidationFailure := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
	) {
		t.Helper()

		if res.Code != http.StatusBadRequest &&
			res.Code != http.StatusUnprocessableEntity {
			t.Fatalf(
				"HTTP status = %d, want validation failure",
				res.Code,
			)
		}
	}

	assertRateLimited := func(
		t *testing.T,
		res *httptest.ResponseRecorder,
	) {
		t.Helper()

		if res.Code != http.StatusTooManyRequests {
			t.Fatalf(
				"HTTP status = %d, want %d",
				res.Code,
				http.StatusTooManyRequests,
			)
		}

		var body struct {
			Code string `json:"code"`
		}

		if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode rate limit response: %v", err)
		}

		if body.Code != "TOO_MANY_REQUESTS" {
			t.Fatalf(
				"error code = %q, want TOO_MANY_REQUESTS",
				body.Code,
			)
		}
	}

	t.Run("ExactLimit", func(t *testing.T) {
		router := newRouter()

		// Empty bodies fail validation before the nil service is reached.
		// Each request must still consume the pre-validation rate budget.
		for i := 0; i < testGuestPaymentLimit; i++ {
			res := post(router, "primary")

			assertValidationFailure(t, res)
		}

		assertRateLimited(t, post(router, "primary"))

		// Additional attempts remain blocked within the same window.
		for range 3 {
			assertRateLimited(t, post(router, "primary"))
		}
	})

	t.Run("IndependentGuestSessions", func(t *testing.T) {
		router := newRouter()

		for range testGuestPaymentLimit {
			assertValidationFailure(t, post(router, "primary"))
		}

		assertRateLimited(t, post(router, "primary"))

		// Another guest in the same store receives its own budget.
		for range testGuestPaymentLimit {
			assertValidationFailure(t, post(router, "other"))
		}

		assertRateLimited(t, post(router, "other"))

		// Exhausting another session must not reset the first.
		assertRateLimited(t, post(router, "primary"))
	})

	t.Run("ConcurrentAttempts", func(t *testing.T) {
		router := newRouter()

		const attempts = 40

		start := make(chan struct{})
		results := make(chan int, attempts)

		var wg sync.WaitGroup

		for range attempts {
			wg.Add(1)

			go func() {
				defer wg.Done()

				<-start

				results <- post(router, "primary").Code
			}()
		}

		close(start)
		wg.Wait()
		close(results)

		allowed := 0
		blocked := 0

		for status := range results {
			switch status {
			case http.StatusBadRequest,
				http.StatusUnprocessableEntity:
				allowed++

			case http.StatusTooManyRequests:
				blocked++

			default:
				t.Errorf("unexpected HTTP status: %d", status)
			}
		}

		if allowed != testGuestPaymentLimit {
			t.Errorf(
				"allowed attempts = %d, want %d",
				allowed,
				testGuestPaymentLimit,
			)
		}

		if blocked != attempts-testGuestPaymentLimit {
			t.Errorf(
				"blocked attempts = %d, want %d",
				blocked,
				attempts-testGuestPaymentLimit,
			)
		}
	})
}

// TestGuestSessionLimitPerTableAndIP verifies S5-Q4:
// per-table limits must not prevent other tables behind the same NAT
// from starting sessions, while the aggregate IP limit remains enforced.
func TestGuestSessionLimitPerTableAndIP(t *testing.T) {
	const (
		primaryIP = "203.0.113.7"
		otherIP   = "203.0.113.8"
	)

	t.Run("ExactTableLimit", func(t *testing.T) {
		h := NewGuestHandler(nil)

		for i := 0; i < testGuestTableLimit; i++ {
			if !h.allowSession(primaryIP, "table-a") {
				t.Fatalf(
					"table session %d blocked too early",
					i+1,
				)
			}
		}

		if h.allowSession(primaryIP, "table-a") {
			t.Fatal("the 11th table session must be blocked")
		}

		if h.allowSession(primaryIP, "table-a") {
			t.Fatal("exhausted table limit must remain blocked")
		}
	})

	t.Run("IndependentTablesBehindSameNAT", func(t *testing.T) {
		h := NewGuestHandler(nil)

		for range testGuestTableLimit {
			if !h.allowSession(primaryIP, "table-a") {
				t.Fatal("table A blocked too early")
			}
		}

		if h.allowSession(primaryIP, "table-a") {
			t.Fatal("table A must be rate limited")
		}

		for range testGuestTableLimit {
			if !h.allowSession(primaryIP, "table-b") {
				t.Fatal("table A limit affected table B")
			}
		}

		if h.allowSession(primaryIP, "table-b") {
			t.Fatal("table B must have its own rate limit")
		}

		if !h.allowSession(primaryIP, "table-c") {
			t.Fatal("another table behind the same NAT was blocked")
		}
	})

	t.Run("ExactIPLimitAcrossTables", func(t *testing.T) {
		h := NewGuestHandler(nil)

		for i := 0; i < testGuestIPLimit; i++ {
			table := "table-" + uuid.NewString()

			if !h.allowSession(primaryIP, table) {
				t.Fatalf(
					"IP session %d blocked before aggregate limit",
					i+1,
				)
			}
		}

		if h.allowSession(primaryIP, "table-overflow") {
			t.Fatal("the 121st session from the same IP must be blocked")
		}

		if h.allowSession(primaryIP, "another-table") {
			t.Fatal("changing tables must not bypass the IP limit")
		}
	})

	t.Run("IndependentIPAddresses", func(t *testing.T) {
		h := NewGuestHandler(nil)

		for range testGuestIPLimit {
			if !h.allowSession(
				primaryIP,
				"primary-"+uuid.NewString(),
			) {
				t.Fatal("primary IP blocked before its limit")
			}
		}

		if h.allowSession(primaryIP, "primary-overflow") {
			t.Fatal("primary IP must be rate limited")
		}

		for range testGuestIPLimit {
			if !h.allowSession(
				otherIP,
				"secondary-"+uuid.NewString(),
			) {
				t.Fatal("primary IP limit affected another IP")
			}
		}

		if h.allowSession(otherIP, "secondary-overflow") {
			t.Fatal("secondary IP must have its own aggregate limit")
		}
	})

	t.Run("ConcurrentTableSessions", func(t *testing.T) {
		h := NewGuestHandler(nil)

		const attempts = 30

		start := make(chan struct{})
		results := make(chan bool, attempts)

		var wg sync.WaitGroup

		for range attempts {
			wg.Add(1)

			go func() {
				defer wg.Done()

				<-start

				results <- h.allowSession(primaryIP, "shared-table")
			}()
		}

		close(start)
		wg.Wait()
		close(results)

		allowed := 0

		for result := range results {
			if result {
				allowed++
			}
		}

		if allowed != testGuestTableLimit {
			t.Fatalf(
				"concurrent table sessions = %d, want %d",
				allowed,
				testGuestTableLimit,
			)
		}
	})

	t.Run("ConcurrentIPLimitAcrossTables", func(t *testing.T) {
		h := NewGuestHandler(nil)

		const attempts = 150

		start := make(chan struct{})
		results := make(chan bool, attempts)

		var wg sync.WaitGroup

		for range attempts {
			wg.Add(1)

			go func() {
				defer wg.Done()

				<-start

				results <- h.allowSession(
					primaryIP,
					"table-"+uuid.NewString(),
				)
			}()
		}

		close(start)
		wg.Wait()
		close(results)

		allowed := 0

		for result := range results {
			if result {
				allowed++
			}
		}

		if allowed != testGuestIPLimit {
			t.Fatalf(
				"concurrent IP sessions = %d, want %d",
				allowed,
				testGuestIPLimit,
			)
		}
	})
}
