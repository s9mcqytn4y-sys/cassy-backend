package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRetryConnect(t *testing.T) {
	t.Parallel()

	const (
		maxAttempts = 3
		retryDelay  = time.Second
	)

	refused := errors.New("connection refused")

	starting := fmt.Errorf("ping: %w", &pgconn.PgError{
		Code: pgCannotConnectNow,
	})

	badCredentials := fmt.Errorf("ping: %w", &pgconn.PgError{
		Code: "28P01",
	})

	tests := []struct {
		name       string
		errs       []error
		wantCalls  int
		wantSleeps int
		wantErr    error
	}{
		{
			name:      "connects first time",
			errs:      []error{nil},
			wantCalls: 1,
		},
		{
			name:       "retries refused connection",
			errs:       []error{refused, refused, nil},
			wantCalls:  3,
			wantSleeps: 2,
		},
		{
			name:       "retries while PostgreSQL starts",
			errs:       []error{starting, nil},
			wantCalls:  2,
			wantSleeps: 1,
		},
		{
			name:      "stops immediately on invalid credentials",
			errs:      []error{badCredentials},
			wantCalls: 1,
			wantErr:   badCredentials,
		},
		{
			name:       "exhausts all connection attempts",
			errs:       []error{refused, refused, refused},
			wantCalls:  3,
			wantSleeps: 2,
			wantErr:    refused,
		},
		{
			name:       "stops on permanent error after transient failure",
			errs:       []error{refused, badCredentials},
			wantCalls:  2,
			wantSleeps: 1,
			wantErr:    badCredentials,
		},
		{
			name:       "exhausts attempts while PostgreSQL starts",
			errs:       []error{starting, starting, starting},
			wantCalls:  3,
			wantSleeps: 2,
			wantErr:    starting,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			calls := 0
			sleeps := 0

			connect := func() (int, error) {
				t.Helper()

				if calls >= len(tt.errs) {
					t.Fatalf(
						"unexpected connection attempt: %d",
						calls+1,
					)
				}

				err := tt.errs[calls]
				calls++

				if err != nil {
					return 0, err
				}

				return calls, nil
			}

			sleep := func(delay time.Duration) {
				t.Helper()

				sleeps++

				if delay != retryDelay {
					t.Errorf(
						"retry delay = %v, want %v",
						delay,
						retryDelay,
					)
				}
			}

			got, err := retryConnect(
				connect,
				maxAttempts,
				retryDelay,
				sleep,
			)

			if !errors.Is(err, tt.wantErr) {
				t.Errorf(
					"retryConnect() error = %v, want %v",
					err,
					tt.wantErr,
				)
			}

			if calls != tt.wantCalls {
				t.Errorf(
					"connection attempts = %d, want %d",
					calls,
					tt.wantCalls,
				)
			}

			if sleeps != tt.wantSleeps {
				t.Errorf(
					"retry sleeps = %d, want %d",
					sleeps,
					tt.wantSleeps,
				)
			}

			if tt.wantErr == nil && got != tt.wantCalls {
				t.Errorf(
					"retryConnect() result = %d, want %d",
					got,
					tt.wantCalls,
				)
			}
		})
	}
}
