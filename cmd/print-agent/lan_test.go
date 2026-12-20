package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	lanTestTimeout = 5 * time.Second
	lanTestToken   = "test-printer-token"
)

// TestLANFallbackPrintsWithCachedSettings verifies that printer settings
// survive an agent restart and remain usable during an API outage.
//
// Offline tickets must be routed to the configured station and explicitly
// marked OFFLINE. Successful TCP delivery does not prove physical printing.
func TestLANFallbackPrintsWithCachedSettings(t *testing.T) {
	t.Parallel()

	api := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/print-agent/printer" {
				http.NotFound(w, r)
				return
			}

			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}

			if r.Header.Get("Authorization") != "Printer "+lanTestToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}

			w.Header().Set("Content-Type", "application/json")

			settings := map[string]any{
				"station":        "kitchen",
				"format":         "escpos",
				"paper_width_mm": 58,
				"copies":         1,
				"footer":         "",
			}

			if err := json.NewEncoder(w).Encode(settings); err != nil {
				t.Errorf("encode printer settings: %v", err)
			}
		},
	))

	t.Cleanup(api.Close)

	addr, prints := fakePrinter(t)

	key := strings.Repeat("k", 32)
	cacheFile := filepath.Join(t.TempDir(), "cache.json")

	cfg := Config{
		APIURL:      api.URL,
		PollSeconds: 1,
		Printers: []PrinterConfig{
			{
				Name:    "Dapur",
				Token:   lanTestToken,
				Address: addr,
			},
		},
		LAN: &LANConfig{
			Key:       key,
			CacheFile: cacheFile,
		},
	}

	if err := cfg.validate(); err != nil {
		t.Fatalf("validate LAN configuration: %v", err)
	}

	a := newAgent(cfg)

	ctx, cancel := context.WithTimeout(
		context.Background(),
		lanTestTimeout,
	)
	defer cancel()

	a.refreshConfig(ctx)

	// Verify that the settings were persisted before simulating an outage.
	cache, err := os.ReadFile(cacheFile)
	if err != nil {
		t.Fatalf("read printer settings cache: %v", err)
	}

	if !json.Valid(cache) {
		t.Fatal("printer settings cache must contain valid JSON")
	}

	if len(bytes.TrimSpace(cache)) == 0 {
		t.Fatal("printer settings cache must not be empty")
	}

	// Simulate backend unavailability.
	api.Close()

	ticket := newLANTestTicket()

	t.Run("rejects unauthorized requests", func(t *testing.T) {
		handler := a.lanHandler()

		tests := []struct {
			name string
			auth string
		}{
			{
				name: "missing authorization",
			},
			{
				name: "incorrect bearer key",
				auth: "Bearer wrong",
			},
			{
				name: "incorrect authorization scheme",
				auth: "Printer " + key,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				res := postLANPrint(
					t,
					handler,
					tt.auth,
					ticket,
				)

				if res.Code != http.StatusUnauthorized {
					t.Errorf(
						"response status = %d, want %d",
						res.Code,
						http.StatusUnauthorized,
					)
				}
			})
		}
	})

	t.Run("restores cached settings after restart", func(t *testing.T) {
		restarted := newAgent(cfg)
		restarted.loadCache()

		res := postLANPrint(
			t,
			restarted.lanHandler(),
			"Bearer "+key,
			ticket,
		)

		if res.Code != http.StatusOK {
			t.Fatalf(
				"response status = %d, want %d; body = %s",
				res.Code,
				http.StatusOK,
				res.Body.String(),
			)
		}

		var result struct {
			Printed []string `json:"printed"`
		}

		if err := json.Unmarshal(
			res.Body.Bytes(),
			&result,
		); err != nil {
			t.Fatalf("decode LAN print response: %v", err)
		}

		if len(result.Printed) != 1 ||
			result.Printed[0] != "Dapur" {
			t.Fatalf(
				"printed destinations = %v, want [Dapur]",
				result.Printed,
			)
		}

		out := receiveLANPrint(t, prints)

		required := []string{
			"DAPUR",
			"OFFLINE",
			"X1-007",
			"Nasi Goreng",
		}

		for _, want := range required {
			if !strings.Contains(out, want) {
				t.Errorf(
					"kitchen ticket missing %q; payload = %q",
					want,
					out,
				)
			}
		}

		if strings.Contains(out, "Americano") {
			t.Errorf(
				"bar item must not appear on kitchen ticket: %q",
				out,
			)
		}
	})

	t.Run("fails closed without cached settings", func(t *testing.T) {
		emptyCfg := Config{
			APIURL:      api.URL,
			PollSeconds: 1,
			Printers:    cfg.Printers,
			LAN: &LANConfig{
				Key: key,
				CacheFile: filepath.Join(
					t.TempDir(),
					"missing-cache.json",
				),
			},
		}

		if err := emptyCfg.validate(); err != nil {
			t.Fatalf("validate empty-cache configuration: %v", err)
		}

		empty := newAgent(emptyCfg)
		empty.loadCache()

		res := postLANPrint(
			t,
			empty.lanHandler(),
			"Bearer "+key,
			ticket,
		)

		if res.Code != http.StatusServiceUnavailable {
			t.Errorf(
				"response status = %d, want %d; body = %s",
				res.Code,
				http.StatusServiceUnavailable,
				res.Body.String(),
			)
		}
	})
}

func TestLANConfigValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{
			name:    "rejects empty key",
			wantErr: true,
		},
		{
			name:    "rejects short key",
			key:     "short",
			wantErr: true,
		},
		{
			name: "accepts 32-byte key",
			key:  strings.Repeat("k", 32),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := Config{
				APIURL:      "http://127.0.0.1:8080",
				PollSeconds: 1,
				Printers: []PrinterConfig{
					{
						Name:    "Dapur",
						Token:   lanTestToken,
						Address: "127.0.0.1:9100",
					},
				},
				LAN: &LANConfig{
					Key: tt.key,
					CacheFile: filepath.Join(
						t.TempDir(),
						"cache.json",
					),
				},
			}

			err := cfg.validate()

			if (err != nil) != tt.wantErr {
				t.Errorf(
					"Config.validate() error = %v, wantErr = %v",
					err,
					tt.wantErr,
				)
			}
		})
	}
}

// newLANTestTicket returns synthetic data covering multiple stations.
func newLANTestTicket() map[string]any {
	return map[string]any{
		"queue_number":  "X1-007",
		"customer_name": "Test Customer",
		"lines": []map[string]any{
			{
				"name":     "Americano",
				"quantity": 1,
				"station":  "bar",
			},
			{
				"name":     "Nasi Goreng",
				"quantity": 2,
				"station":  "kitchen",
			},
		},
	}
}

// postLANPrint submits a bounded JSON request to the local print handler.
func postLANPrint(
	t *testing.T,
	handler http.Handler,
	auth string,
	body any,
) *httptest.ResponseRecorder {
	t.Helper()

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("encode LAN print request: %v", err)
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		lanTestTimeout,
	)
	defer cancel()

	req := httptest.NewRequest(
		http.MethodPost,
		"/print",
		bytes.NewReader(raw),
	).WithContext(ctx)

	req.Header.Set("Content-Type", "application/json")

	if auth != "" {
		req.Header.Set("Authorization", auth)
	}

	res := httptest.NewRecorder()

	handler.ServeHTTP(res, req)

	return res
}

// receiveLANPrint waits for the raw printer payload with a bounded timeout.
func receiveLANPrint(
	t *testing.T,
	prints <-chan []byte,
) string {
	t.Helper()

	timer := time.NewTimer(lanTestTimeout)
	defer timer.Stop()

	select {
	case payload, ok := <-prints:
		if !ok {
			t.Fatal("printer connection closed before receiving payload")
		}

		if len(payload) == 0 {
			t.Fatal("printer received an empty payload")
		}

		return string(payload)

	case <-timer.C:
		t.Fatal("printer did not receive payload before timeout")
		return ""
	}
}
