package config

import (
	"strings"
	"testing"
)

// TestValidateWhatsAppConfigBridge verifies the existing bridge configuration
// contract across supported environments.
//
// Configuration acceptance does not establish production readiness,
// provider compliance, or authorization to deliver sensitive messages.
func TestValidateWhatsAppConfigBridge(t *testing.T) {
	t.Parallel()

	const (
		bridgeURL  = "http://wa-bridge:8090"
		validToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	tests := []struct {
		name    string
		env     string
		url     string
		token   string
		wantErr string
	}{
		{
			name:  "accepts configured bridge in development",
			env:   "development",
			url:   bridgeURL,
			token: validToken,
		},
		{
			name:  "accepts configured bridge in test",
			env:   "test",
			url:   bridgeURL,
			token: validToken,
		},
		{
			name:  "accepts configured bridge in staging",
			env:   "staging",
			url:   bridgeURL,
			token: validToken,
		},
		{
			name:  "accepts configured bridge in production",
			env:   "production",
			url:   bridgeURL,
			token: validToken,
		},
		{
			name:    "rejects placeholder token in production",
			env:     "production",
			url:     bridgeURL,
			token:   "placeholder_" + strings.Repeat("x", 20),
			wantErr: "placeholder credentials",
		},
		{
			name:    "rejects missing bridge URL",
			env:     "production",
			token:   validToken,
			wantErr: "WHATSAPP_BRIDGE_URL",
		},
		{
			name:    "rejects missing bridge token",
			env:     "production",
			url:     bridgeURL,
			wantErr: "WHATSAPP_BRIDGE_TOKEN",
		},
		{
			name:    "rejects short bridge token",
			env:     "production",
			url:     bridgeURL,
			token:   "short",
			wantErr: "WHATSAPP_BRIDGE_TOKEN",
		},
		{
			name:    "rejects whitespace-only bridge token",
			env:     "production",
			url:     bridgeURL,
			token:   strings.Repeat(" ", 32),
			wantErr: "WHATSAPP_BRIDGE_TOKEN",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{
				AppEnv:              tt.env,
				WhatsAppDriver:      "bridge",
				WhatsAppBridgeURL:   tt.url,
				WhatsAppBridgeToken: tt.token,
			}

			err := validateWhatsAppConfig(cfg)

			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf(
						"valid bridge configuration rejected in %s",
						tt.env,
					)
				}

				return
			}

			if err == nil {
				t.Fatalf(
					"expected validation error containing %q",
					tt.wantErr,
				)
			}

			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf(
					"validation error does not reference %q",
					tt.wantErr,
				)
			}

			// Validation errors must never disclose authentication tokens.
			if strings.TrimSpace(tt.token) != "" &&
				strings.Contains(err.Error(), tt.token) {
				t.Error("validation error exposes bridge authentication token")
			}
		})
	}
}
