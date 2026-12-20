package handler

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/redispool"
)

func TestLoginFailureLimiterAtomicAttempts(t *testing.T) {
	const (
		limit    = 10
		attempts = 40
		window   = 10 * time.Minute
	)

	for _, mode := range []string{
		"memory",
		"unavailable_redis",
		"shared_redis",
	} {
		t.Run(mode, func(t *testing.T) {
			now := time.Date(
				2026, 11, 1, 9, 0, 0, 0, time.UTC,
			)

			first := newLoginFailureLimiter(limit, window)
			first.pool = nil
			first.now = func() time.Time {
				return now
			}

			second := first

			switch mode {
			case "unavailable_redis":
				first.pool = redispool.New("127.0.0.1:1")
				first.pool.Close()

				if _, ok := first.redisTryRecord("probe", now); ok {
					t.Fatal("closed Redis pool must be unavailable")
				}

			case "shared_redis":
				addr := strings.TrimSpace(
					os.Getenv("TEST_REDIS_ADDR"),
				)

				if addr == "" {
					if os.Getenv("TEST_APP_DATABASE_URL") != "" {
						t.Fatal("integration suite requires TEST_REDIS_ADDR")
					}

					t.Skip("TEST_REDIS_ADDR not configured")
				}

				first.pool = redispool.New(addr)
				t.Cleanup(first.pool.Close)

				// Prevent collisions with other integration tests.
				first.prefix += uuid.NewString() + ":"

				second = newLoginFailureLimiter(limit, window)
				second.pool = redispool.New(addr)
				second.prefix = first.prefix
				second.now = first.now

				t.Cleanup(second.pool.Close)

				// Both instances must execute Redis successfully.
				if allowed, ok := first.redisTryRecord("probe", now); !ok || !allowed {
					t.Fatal("first Redis instance unavailable")
				}

				if allowed, ok := second.redisTryRecord("probe", now); !ok || !allowed {
					t.Fatal("second Redis instance unavailable")
				}

				if count, ok := first.redisCount("probe", now); !ok || count != 2 {
					t.Fatalf(
						"shared Redis probe: count=%d available=%v",
						count, ok,
					)
				}
			}

			var accepted atomic.Int32
			var rejected atomic.Int32
			var wg sync.WaitGroup

			start := make(chan struct{})
			done := make(chan struct{})

			for i := 0; i < attempts; i++ {
				limiter := first

				if i%2 == 1 {
					limiter = second
				}

				wg.Add(1)

				go func() {
					defer wg.Done()

					<-start

					if limiter.TryRecord("guest") {
						accepted.Add(1)
					} else {
						rejected.Add(1)
					}
				}()
			}

			go func() {
				wg.Wait()
				close(done)
			}()

			close(start)

			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("concurrent limiter attempts timed out")
			}

			if got := accepted.Load(); got != limit {
				t.Fatalf(
					"accepted=%d, want=%d",
					got, limit,
				)
			}

			if got := rejected.Load(); got != attempts-limit {
				t.Fatalf(
					"rejected=%d, want=%d",
					got, attempts-limit,
				)
			}

			if !first.Blocked("guest") || !second.Blocked("guest") {
				t.Fatal("both instances must observe the exhausted window")
			}

			// Rejected attempts must not increase admitted attempts.
			if first.TryRecord("guest") || second.TryRecord("guest") {
				t.Fatal("exhausted guest must remain blocked")
			}

			if mode == "shared_redis" {
				for _, limiter := range []*loginFailureLimiter{
					first,
					second,
				} {
					count, ok := limiter.redisCount("guest", now)

					if !ok || count != limit {
						t.Fatalf(
							"Redis count=%d available=%v, want=%d",
							count, ok, limit,
						)
					}
				}
			}

			// Different identities must have independent limits.
			if !first.TryRecord("another-guest") {
				t.Fatal("another guest must have an independent limit")
			}

			if first.Blocked("another-guest") {
				t.Fatal("another guest blocked prematurely")
			}

			// Verify recovery after the sliding window expires.
			now = now.Add(window + time.Second)

			if first.Blocked("guest") || second.Blocked("guest") {
				t.Fatal("expired guest must no longer be blocked")
			}

			if !first.TryRecord("guest") {
				t.Fatal("guest must recover after window expiry")
			}

			if !second.TryRecord("guest") {
				t.Fatal("second instance must observe window recovery")
			}

			if mode == "shared_redis" {
				if count, ok := first.redisCount("guest", now); !ok || count != 2 {
					t.Fatalf(
						"Redis recovered count=%d available=%v, want=2",
						count, ok,
					)
				}
			}
		})
	}
}

func TestLoginFailureLimiterSlidingWindow(t *testing.T) {
	const (
		limit  = 3
		window = 15 * time.Minute
		ip     = "203.0.113.7"
	)

	now := time.Date(
		2026, 11, 1, 9, 0, 0, 0, time.UTC,
	)

	l := newLoginFailureLimiter(limit, window)
	l.pool = nil
	l.now = func() time.Time {
		return now
	}

	// First failure at T+0.
	if l.Blocked(ip) {
		t.Fatal("new identity must not be blocked")
	}
	l.RecordFailure(ip)

	// Second failure at T+5 minutes.
	now = now.Add(5 * time.Minute)

	if l.Blocked(ip) {
		t.Fatal("identity blocked after one failure")
	}
	l.RecordFailure(ip)

	// Third failure at T+10 minutes.
	now = now.Add(5 * time.Minute)

	if l.Blocked(ip) {
		t.Fatal("identity blocked before reaching the limit")
	}
	l.RecordFailure(ip)

	if !l.Blocked(ip) {
		t.Fatal("identity must be blocked at the limit")
	}

	if l.Blocked("198.51.100.9") {
		t.Fatal("rate limit must be isolated per identity")
	}

	// T+14:59: every failure remains inside the window.
	now = now.Add(5*time.Minute - time.Second)

	if !l.Blocked(ip) {
		t.Fatal("identity recovered before the oldest failure expired")
	}

	// T+15:01: only the oldest failure expires.
	now = now.Add(2 * time.Second)

	if l.Blocked(ip) {
		t.Fatal("identity must recover when the oldest failure expires")
	}

	if !l.TryRecord(ip) {
		t.Fatal("one admission must become available")
	}

	if !l.Blocked(ip) {
		t.Fatal("remaining failures must still count toward the limit")
	}

	if l.TryRecord(ip) {
		t.Fatal("additional attempt must be rejected")
	}

	// Advance beyond every recorded failure.
	now = now.Add(window + time.Second)

	if l.Blocked(ip) {
		t.Fatal("expired failures must not block the identity")
	}

	if len(l.failures) != 0 {
		t.Fatalf(
			"expired identities must be removed, got %d",
			len(l.failures),
		)
	}
}

func TestLoginFailureLimiterRejectedAttemptsDoNotExtendWindow(t *testing.T) {
	const window = 10 * time.Minute

	now := time.Date(
		2026, 11, 1, 9, 0, 0, 0, time.UTC,
	)

	l := newLoginFailureLimiter(2, window)
	l.pool = nil
	l.now = func() time.Time {
		return now
	}

	const identity = "192.0.2.20"

	for i := 0; i < 2; i++ {
		if !l.TryRecord(identity) {
			t.Fatalf("attempt %d rejected prematurely", i+1)
		}
	}

	now = now.Add(window - time.Second)

	for i := 0; i < 20; i++ {
		if l.TryRecord(identity) {
			t.Fatalf("blocked attempt %d unexpectedly admitted", i+1)
		}
	}

	now = now.Add(2 * time.Second)

	if l.Blocked(identity) {
		t.Fatal("rejected attempts must not extend the blocking window")
	}

	if !l.TryRecord(identity) {
		t.Fatal("identity must recover after the original window")
	}
}

func TestLoginFailureLimiterRedisRESP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		counts   = make(map[string]int)
		commands = make(map[string]int)
	)

	serverDone := make(chan struct{})

	go func() {
		defer close(serverDone)

		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}

			wg.Add(1)

			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()

				r := bufio.NewReader(c)

				for {
					if err := c.SetDeadline(
						time.Now().Add(5 * time.Second),
					); err != nil {
						return
					}

					args, err := readLimiterTestRESP(r)
					if err != nil {
						return
					}

					command := strings.ToUpper(args[0])

					mu.Lock()

					commands[command]++

					var response string

					switch command {
					case "PING":
						response = "+PONG\r\n"

					case "ZREMRANGEBYSCORE":
						if len(args) < 4 {
							response = "-ERR invalid arguments\r\n"
						} else {
							response = ":0\r\n"
						}

					case "ZADD":
						if len(args) < 4 {
							response = "-ERR invalid arguments\r\n"
						} else {
							counts[args[1]]++
							response = ":1\r\n"
						}

					case "PEXPIRE":
						if len(args) < 3 {
							response = "-ERR invalid arguments\r\n"
						} else {
							response = ":1\r\n"
						}

					case "ZCARD":
						if len(args) != 2 {
							response = "-ERR invalid arguments\r\n"
						} else {
							response = fmt.Sprintf(
								":%d\r\n",
								counts[args[1]],
							)
						}

					default:
						response = "-ERR unsupported test command\r\n"
					}

					mu.Unlock()

					if _, err := io.WriteString(c, response); err != nil {
						return
					}
				}
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()

		<-serverDone
		wg.Wait()
	})

	l := newLoginFailureLimiter(2, 10*time.Minute)
	l.pool = redispool.New(ln.Addr().String())

	// LIFO cleanup closes the pool before stopping the server.
	t.Cleanup(l.pool.Close)

	const identity = "192.0.2.10"

	if l.Blocked(identity) {
		t.Fatal("new Redis identity must not be blocked")
	}

	l.RecordFailure(identity)

	if l.Blocked(identity) {
		t.Fatal("identity blocked before reaching the Redis limit")
	}

	l.RecordFailure(identity)

	if !l.Blocked(identity) {
		t.Fatal("Redis ZSET count must block at limit 2")
	}

	if l.Blocked("192.0.2.11") {
		t.Fatal("Redis counters must be isolated per identity")
	}

	count, ok := l.redisCount(identity, l.now())

	if !ok || count != 2 {
		t.Fatalf(
			"Redis count=%d available=%v, want=2",
			count, ok,
		)
	}

	// A successful memory fallback alone must not pass this test.
	mu.Lock()

	zaddCalls := commands["ZADD"]
	zcardCalls := commands["ZCARD"]
	expireCalls := commands["PEXPIRE"]
	pruneCalls := commands["ZREMRANGEBYSCORE"]

	mu.Unlock()

	if zaddCalls != 2 {
		t.Fatalf("ZADD calls=%d, want=2", zaddCalls)
	}

	if zcardCalls == 0 {
		t.Fatal("Redis ZCARD was not executed")
	}

	if expireCalls == 0 {
		t.Fatal("Redis key expiration was not configured")
	}

	if pruneCalls == 0 {
		t.Fatal("Redis sliding-window pruning was not executed")
	}
}

// readLimiterTestRESP parses a bounded RESP2 array of bulk strings.
// Bulk values are read by byte length instead of line splitting.
func readLimiterTestRESP(r *bufio.Reader) ([]string, error) {
	const (
		maxArgs      = 64
		maxBulkBytes = 64 * 1024
	)

	header, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}

	if !strings.HasPrefix(header, "*") ||
		!strings.HasSuffix(header, "\r\n") {
		return nil, fmt.Errorf("invalid RESP array header")
	}

	argc, err := strconv.Atoi(header[1 : len(header)-2])
	if err != nil || argc < 1 || argc > maxArgs {
		return nil, fmt.Errorf("invalid RESP argument count")
	}

	args := make([]string, 0, argc)

	for i := 0; i < argc; i++ {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}

		if !strings.HasPrefix(header, "$") ||
			!strings.HasSuffix(header, "\r\n") {
			return nil, fmt.Errorf("invalid RESP bulk header")
		}

		size, err := strconv.Atoi(header[1 : len(header)-2])
		if err != nil || size < 0 || size > maxBulkBytes {
			return nil, fmt.Errorf("invalid RESP bulk length")
		}

		data := make([]byte, size+2)

		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}

		if data[size] != '\r' || data[size+1] != '\n' {
			return nil, fmt.Errorf("invalid RESP bulk terminator")
		}

		args = append(args, string(data[:size]))
	}

	return args, nil
}
