package handler

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/pkg/redispool"
)

func TestLoginFailureLimiterAtomicAttempts(t *testing.T) {
	for _, mode := range []string{"memory", "unavailable_redis", "shared_redis"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
			first := newLoginFailureLimiter(10, 10*time.Minute)
			first.pool = nil
			first.now = func() time.Time { return now }
			second := first
			if mode == "unavailable_redis" {
				first.pool = redispool.New("127.0.0.1:1")
				first.pool.Close()
			}
			if mode == "shared_redis" {
				addr := os.Getenv("TEST_REDIS_ADDR")
				if addr == "" {
					if os.Getenv("TEST_APP_DATABASE_URL") != "" {
						t.Fatal("the full integration suite requires TEST_REDIS_ADDR")
					}
					t.Skip("TEST_REDIS_ADDR is required for the Redis integration case")
				}
				first.pool = redispool.New(addr)
				t.Cleanup(first.pool.Close)
				first.prefix += uuid.NewString() + ":"
				second = newLoginFailureLimiter(10, 10*time.Minute)
				second.pool = redispool.New(addr)
				t.Cleanup(second.pool.Close)
				second.prefix, second.now = first.prefix, first.now
				// A successful EVAL is required so an unavailable Redis cannot pass via fallback.
				if allowed, ok := first.redisTryRecord("probe", now); !ok || !allowed {
					t.Fatal("Redis atomic admission unavailable")
				}
			}
			var accepted atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < 40; i++ {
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
					}
				}()
			}
			close(start)
			wg.Wait()
			if got := accepted.Load(); got != 10 {
				t.Fatalf("40 concurrent attempts admitted %d, want exactly 10", got)
			}
			if mode == "shared_redis" {
				if count, ok := first.redisCount("guest", now); !ok || count != 10 {
					t.Fatalf("Redis must record all 10 admissions, got %d (available %v)", count, ok)
				}
			}
			if !first.Blocked("guest") || !second.Blocked("guest") {
				t.Fatal("both instances must observe the exhausted window")
			}
			if !first.TryRecord("another-guest") {
				t.Fatal("guest limits must be independent")
			}
			now = now.Add(10*time.Minute + time.Second)
			if !first.TryRecord("guest") {
				t.Fatal("guest must recover after the window")
			}
		})
	}
}

func TestLoginFailureLimiterSlidingWindow(t *testing.T) {
	now := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	l := newLoginFailureLimiter(3, 15*time.Minute)
	l.pool = nil
	l.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if l.Blocked("203.0.113.7") {
			t.Fatalf("blocked after %d failures", i)
		}
		l.RecordFailure("203.0.113.7")
	}
	if !l.Blocked("203.0.113.7") {
		t.Fatal("expected block at the limit")
	}
	if l.Blocked("198.51.100.9") {
		t.Fatal("limit must be per IP")
	}
	now = now.Add(15*time.Minute + time.Second)
	if l.Blocked("203.0.113.7") {
		t.Fatal("failures outside the window must expire")
	}
	if len(l.failures) != 0 {
		t.Fatalf("expired IPs must be dropped, have %d", len(l.failures))
	}
}

func TestLoginFailureLimiterRedisRESP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	counts := map[string]int{}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					var argc int
					fmt.Sscanf(strings.TrimSpace(line), "*%d", &argc)
					args := make([]string, 0, argc)
					for i := 0; i < argc; i++ {
						_, _ = r.ReadString('\n')
						val, _ := r.ReadString('\n')
						args = append(args, strings.TrimSpace(val))
					}
					if len(args) == 0 {
						continue
					}
					mu.Lock()
					switch strings.ToUpper(args[0]) {
					case "ZREMRANGEBYSCORE":
						_, _ = c.Write([]byte(":0\r\n"))
					case "ZADD":
						counts[args[1]]++
						_, _ = c.Write([]byte(":1\r\n"))
					case "PEXPIRE":
						_, _ = c.Write([]byte(":1\r\n"))
					case "ZCARD":
						_, _ = fmt.Fprintf(c, ":%d\r\n", counts[args[1]])
					}
					mu.Unlock()
				}
			}(conn)
		}
	}()

	l := newLoginFailureLimiter(2, 10*time.Minute)
	l.pool = redispool.New(ln.Addr().String())
	defer l.pool.Close()
	if l.Blocked("192.0.2.10") {
		t.Fatal("must not be blocked initially")
	}
	l.RecordFailure("192.0.2.10")
	l.RecordFailure("192.0.2.10")
	if !l.Blocked("192.0.2.10") {
		t.Fatal("expected Redis ZSET count to block at limit 2")
	}
}
