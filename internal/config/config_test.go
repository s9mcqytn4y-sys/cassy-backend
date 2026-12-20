package config_test

import (
	"os"
	"strings"
	"testing"

	"github.com/s9mcqytn4y-sys/cassy-backend/internal/config"
)

const (
	testJWTSecret = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testOrigin    = "https://pos.cassy.example"
	testPublicURL = "https://pos.cassy.example"

	testDatabaseURL = "postgresql://cassy_app:fixture-db-secret-8392@postgres:5432/cassy_pos"

	testMerchantKey = "Mid-server-production-fixture-8392"
	testPlatformKey = "Mid-server-platform-fixture-7261"

	testSMTPHost     = "email-smtp.ap-southeast-2.amazonaws.com"
	testSMTPUsername = "fixture-smtp-user"
	testSMTPPassword = "fixture-smtp-secret-8392"
	testEmailAddress = "noreply@cassy.example"
)

// validProductionConfig returns an independent configuration fixture.
//
// All credentials are synthetic test values. No external services are
// contacted by configuration validation tests.
func validProductionConfig() *config.Config {
	return &config.Config{
		AppEnv:                       "production",
		JWTSecret:                    testJWTSecret,
		DatabaseURL:                  testDatabaseURL,
		AllowedOrigins:               []string{testOrigin},
		MidtransIsProduction:         true,
		MidtransServerKey:            testMerchantKey,
		PlatformMidtransIsProduction: true,
		PlatformMidtransServerKey:    testPlatformKey,
		EmailDriver:                  "smtp",
		SMTPHost:                     testSMTPHost,
		SMTPUsername:                 testSMTPUsername,
		SMTPPassword:                 testSMTPPassword,
		EmailFromEmail:               testEmailAddress,
		SMTPTLSMode:                  "implicit",
		AppPublicURL:                 testPublicURL,
	}
}

func validStagingConfig() *config.Config {
	return &config.Config{
		AppEnv:      "staging",
		JWTSecret:   testJWTSecret,
		EmailDriver: "log",
	}
}

func assertConfigError(
	t *testing.T,
	err error,
	wantField string,
) {
	t.Helper()

	if err == nil {
		t.Fatalf("expected validation error for %s", wantField)
	}

	if wantField != "" && !strings.Contains(err.Error(), wantField) {
		t.Errorf(
			"validation error = %q, want reference to %q",
			err.Error(),
			wantField,
		)
	}
}

func TestValidateConfigProductionFailClosed(t *testing.T) {
	t.Parallel()

	// Establish a valid baseline before testing individual mutations.
	// Otherwise, unrelated validation failures may hide regressions.
	if err := config.ValidateConfig(validProductionConfig()); err != nil {
		t.Fatalf("valid production baseline rejected: %v", err)
	}

	tests := []struct {
		name      string
		mutate    func(*config.Config)
		wantField string
	}{
		{
			name: "unknown application environment",
			mutate: func(c *config.Config) {
				c.AppEnv = "uat_environment_unsupported"
			},
			wantField: "APP_ENV",
		},
		{
			name: "empty application environment",
			mutate: func(c *config.Config) {
				c.AppEnv = ""
			},
			wantField: "APP_ENV",
		},
		{
			name: "empty JWT secret",
			mutate: func(c *config.Config) {
				c.JWTSecret = ""
			},
			wantField: "JWT_SECRET_KEY",
		},
		{
			name: "short JWT secret",
			mutate: func(c *config.Config) {
				c.JWTSecret = "weak_key"
			},
			wantField: "JWT_SECRET_KEY",
		},
		{
			name: "placeholder JWT secret",
			mutate: func(c *config.Config) {
				c.JWTSecret = "some_insecure_key_change_me_later_please"
			},
			wantField: "JWT_SECRET_KEY",
		},
		{
			name: "empty database URL",
			mutate: func(c *config.Config) {
				c.DatabaseURL = ""
			},
			wantField: "DATABASE_URL",
		},
		{
			name: "placeholder database password",
			mutate: func(c *config.Config) {
				c.DatabaseURL = "postgres://cassy_app:change_me_in_production@postgres:5432/cassy_pos"
			},
			wantField: "DATABASE_URL",
		},
		{
			name: "merchant sandbox mode in production",
			mutate: func(c *config.Config) {
				c.MidtransIsProduction = false
			},
			wantField: "MIDTRANS_IS_PRODUCTION",
		},
		{
			name: "merchant sandbox key in production",
			mutate: func(c *config.Config) {
				c.MidtransServerKey = "SB-Mid-server-fixture"
			},
			wantField: "MIDTRANS_SERVER_KEY",
		},
		{
			name: "missing merchant server key",
			mutate: func(c *config.Config) {
				c.MidtransServerKey = ""
			},
			wantField: "MIDTRANS_SERVER_KEY",
		},
		{
			name: "placeholder merchant server key",
			mutate: func(c *config.Config) {
				c.MidtransServerKey = "Mid-server-placeholder-key"
			},
			wantField: "MIDTRANS_SERVER_KEY",
		},
		{
			name: "platform sandbox mode in production",
			mutate: func(c *config.Config) {
				c.PlatformMidtransIsProduction = false
			},
			wantField: "PLATFORM_MIDTRANS_IS_PRODUCTION",
		},
		{
			name: "platform sandbox key in production",
			mutate: func(c *config.Config) {
				c.PlatformMidtransServerKey = "SB-Mid-server-fixture"
			},
			wantField: "PLATFORM_MIDTRANS_SERVER_KEY",
		},
		{
			name: "missing platform server key",
			mutate: func(c *config.Config) {
				c.PlatformMidtransServerKey = ""
			},
			wantField: "PLATFORM_MIDTRANS_SERVER_KEY",
		},
		{
			name: "wildcard allowed origin",
			mutate: func(c *config.Config) {
				c.AllowedOrigins = []string{"*"}
			},
			wantField: "ALLOWED_ORIGINS",
		},
		{
			name: "localhost allowed origin",
			mutate: func(c *config.Config) {
				c.AllowedOrigins = []string{
					"http://localhost:3000",
				}
			},
			wantField: "ALLOWED_ORIGINS",
		},
		{
			name: "log email driver in production",
			mutate: func(c *config.Config) {
				c.EmailDriver = "log"
			},
			wantField: "EMAIL_DRIVER",
		},
		{
			name: "missing SMTP password",
			mutate: func(c *config.Config) {
				c.SMTPPassword = ""
			},
			wantField: "SMTP_PASSWORD",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := validProductionConfig()
			tt.mutate(cfg)

			assertConfigError(
				t,
				config.ValidateConfig(cfg),
				tt.wantField,
			)
		})
	}
}

func TestValidateConfigProductionEnvironmentNormalization(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  string
	}{
		{
			name: "canonical",
			env:  "production",
		},
		{
			name: "title case",
			env:  "Production",
		},
		{
			name: "uppercase",
			env:  "PRODUCTION",
		},
		{
			name: "surrounding whitespace",
			env:  "  production  ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := validProductionConfig()
			cfg.AppEnv = tt.env

			if err := config.ValidateConfig(cfg); err != nil {
				t.Fatalf(
					"valid production environment %q rejected: %v",
					tt.env,
					err,
				)
			}

			cfg = validProductionConfig()
			cfg.AppEnv = tt.env
			cfg.JWTSecret = "weak_key"

			assertConfigError(
				t,
				config.ValidateConfig(cfg),
				"JWT_SECRET_KEY",
			)
		})
	}
}

// unsetTestEnv temporarily removes an environment variable while
// preserving its original value and presence.
//
// Tests modifying process environment must not run in parallel.
func unsetTestEnv(t *testing.T, key string) {
	t.Helper()

	original, existed := os.LookupEnv(key)

	// Register environment mutation with testing.T so parallel
	// execution is rejected by the testing framework.
	t.Setenv(key, "")

	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset environment variable %s: %v", key, err)
	}

	t.Cleanup(func() {
		var err error

		if existed {
			err = os.Setenv(key, original)
		} else {
			err = os.Unsetenv(key)
		}

		if err != nil {
			t.Errorf(
				"restore environment variable %s: %v",
				key,
				err,
			)
		}
	})
}

// setDevelopmentEnv establishes the relevant development defaults
// without relying on credentials inherited from the host environment.
func setDevelopmentEnv(t *testing.T) {
	t.Helper()

	env := map[string]string{
		"APP_ENV":                         "development",
		"JWT_SECRET_KEY":                  testJWTSecret,
		"JWT_EXPIRED_HOURS":               "12",
		"DATABASE_URL":                    testDatabaseURL,
		"ALLOWED_ORIGINS":                 "http://localhost:3000",
		"MIDTRANS_IS_PRODUCTION":          "false",
		"MIDTRANS_SERVER_KEY":             "",
		"PLATFORM_MIDTRANS_IS_PRODUCTION": "false",
		"PLATFORM_MIDTRANS_SERVER_KEY":    "",
		"MIDTRANS_API_BASE_URL":           "",
		"TRUSTED_PROXIES":                 "",
		"EMAIL_DRIVER":                    "log",
		"SMTP_HOST":                       "",
		"SMTP_PORT":                       "587",
		"SMTP_USERNAME":                   "",
		"SMTP_PASSWORD":                   "",
		"SMTP_TLS_MODE":                   "",
		"EMAIL_FROM_EMAIL":                "",
		"APP_PUBLIC_URL":                  "http://localhost:3000",
		"WHATSAPP_DRIVER":                 "",
		"WHATSAPP_BRIDGE_URL":             "",
		"WHATSAPP_BRIDGE_TOKEN":           "",
		"SMS_DRIVER":                      "disabled",
		"SMS_EMAIL_TO":                    "",
		"SMS_WEBHOOK_URL":                 "",
	}

	for key, value := range env {
		t.Setenv(key, value)
	}
}

func TestLoadConfigStrictParsing(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
		unset bool
	}{
		{
			name:  "unset application environment",
			key:   "APP_ENV",
			unset: true,
		},
		{
			name: "empty application environment",
			key:  "APP_ENV",
		},
		{
			name:  "whitespace application environment",
			key:   "APP_ENV",
			value: "   ",
		},
		{
			name:  "unknown application environment",
			key:   "APP_ENV",
			value: "custom_sandbox_env",
		},
		{
			name:  "invalid merchant production boolean",
			key:   "MIDTRANS_IS_PRODUCTION",
			value: "not_a_boolean",
		},
		{
			name:  "invalid platform production boolean",
			key:   "PLATFORM_MIDTRANS_IS_PRODUCTION",
			value: "not_a_boolean",
		},
		{
			name:  "invalid JWT expiry integer",
			key:   "JWT_EXPIRED_HOURS",
			value: "not_an_integer",
		},
		{
			name:  "negative JWT expiry",
			key:   "JWT_EXPIRED_HOURS",
			value: "-5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setDevelopmentEnv(t)

			if _, err := config.LoadConfig(); err != nil {
				t.Fatalf(
					"development baseline rejected: %v",
					err,
				)
			}

			if tt.unset {
				unsetTestEnv(t, tt.key)
			} else {
				t.Setenv(tt.key, tt.value)
			}

			_, err := config.LoadConfig()

			assertConfigError(t, err, tt.key)
		})
	}
}

func TestIsOriginAllowed(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		AllowedOrigins: []string{
			"http://localhost:3000",
			"https://app.cassy.example",
		},
	}

	tests := []struct {
		name   string
		origin string
		want   bool
	}{
		{
			name:   "allowed local development origin",
			origin: "http://localhost:3000",
			want:   true,
		},
		{
			name:   "allowed HTTPS origin",
			origin: "https://app.cassy.example",
			want:   true,
		},
		{
			name:   "unrelated origin",
			origin: "https://untrusted.example",
		},
		{
			name:   "lookalike domain",
			origin: "https://app.cassy.example.untrusted.example",
		},
		{
			name:   "unapproved subdomain",
			origin: "https://other.cassy.example",
		},
		{
			name:   "different scheme",
			origin: "http://app.cassy.example",
		},
		{
			name:   "different port",
			origin: "https://app.cassy.example:8443",
		},
		{
			name:   "different local port",
			origin: "http://localhost:3001",
		},
		{
			name:   "origin containing path",
			origin: "https://app.cassy.example/path",
		},
		{
			name:   "origin containing user information",
			origin: "https://app.cassy.example@untrusted.example",
		},
		{
			name:   "opaque browser origin",
			origin: "null",
		},
		{
			name:   "wildcard origin",
			origin: "*",
		},
		{
			name: "empty origin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := cfg.IsOriginAllowed(tt.origin)

			if got != tt.want {
				t.Errorf(
					"IsOriginAllowed(%q) = %v, want %v",
					tt.origin,
					got,
					tt.want,
				)
			}
		})
	}
}

func TestValidateMigrateConfigLeastPrivilege(t *testing.T) {
	t.Parallel()

	baseline := func() *config.Config {
		return &config.Config{
			AppEnv: "production",
			DatabaseMigrationURL: "postgresql://cassy_migrator:" +
				"fixture-migration-secret-8392@postgres:5432/" +
				"cassy_pos?sslmode=disable",
			DBAppUser:     "cassy_app",
			DBAppPassword: "fixture-app-secret-7261",
		}
	}

	t.Run("does not require runtime application secrets", func(t *testing.T) {
		t.Parallel()

		cfg := baseline()

		if err := config.ValidateMigrateConfig(cfg); err != nil {
			t.Fatalf(
				"migration configuration requires unrelated runtime secrets: %v",
				err,
			)
		}
	})

	t.Run("rejects placeholder migration password", func(t *testing.T) {
		t.Parallel()

		cfg := baseline()
		cfg.DatabaseMigrationURL = "postgresql://cassy_migrator:" +
			"change_me_in_production@postgres:5432/cassy_pos"

		if err := config.ValidateMigrateConfig(cfg); err == nil {
			t.Fatal("placeholder migration password accepted")
		}
	})
}

func TestLoadConfigTrustedProxies(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{
			name:  "trims whitespace and ignores empty entries",
			value: " 172.18.0.0/16 , ,10.0.0.5",
			want: []string{
				"172.18.0.0/16",
				"10.0.0.5",
			},
		},
		{
			name: "empty configuration trusts no proxies",
		},
		{
			name:  "whitespace configuration trusts no proxies",
			value: "  ,  , ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setDevelopmentEnv(t)
			t.Setenv("TRUSTED_PROXIES", tt.value)

			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatalf("LoadConfig(): %v", err)
			}

			if len(cfg.TrustedProxies) != len(tt.want) {
				t.Fatalf(
					"TrustedProxies = %q, want %q",
					cfg.TrustedProxies,
					tt.want,
				)
			}

			for i, want := range tt.want {
				if cfg.TrustedProxies[i] != want {
					t.Errorf(
						"TrustedProxies[%d] = %q, want %q",
						i,
						cfg.TrustedProxies[i],
						want,
					)
				}
			}
		})
	}
}

func TestLoadConfigEmailDriver(t *testing.T) {
	t.Run("development defaults to log driver", func(t *testing.T) {
		setDevelopmentEnv(t)
		unsetTestEnv(t, "EMAIL_DRIVER")

		cfg, err := config.LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig(): %v", err)
		}

		if cfg.EmailDriver != "log" {
			t.Errorf(
				"EmailDriver = %q, want log",
				cfg.EmailDriver,
			)
		}
	})

	tests := []struct {
		name     string
		port     string
		wantMode string
	}{
		{
			name:     "port 465 uses implicit TLS",
			port:     "465",
			wantMode: "implicit",
		},
		{
			name:     "port 587 uses STARTTLS",
			port:     "587",
			wantMode: "starttls",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setDevelopmentEnv(t)

			t.Setenv("EMAIL_DRIVER", "smtp")
			t.Setenv("SMTP_HOST", testSMTPHost)
			t.Setenv("SMTP_PORT", tt.port)
			t.Setenv("SMTP_USERNAME", testEmailAddress)
			t.Setenv("SMTP_PASSWORD", testSMTPPassword)
			t.Setenv("APP_PUBLIC_URL", testPublicURL+"/")

			unsetTestEnv(t, "SMTP_TLS_MODE")
			unsetTestEnv(t, "EMAIL_FROM_EMAIL")

			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatalf("LoadConfig() SMTP: %v", err)
			}

			if cfg.SMTPTLSMode != tt.wantMode {
				t.Errorf(
					"SMTPTLSMode = %q, want %q",
					cfg.SMTPTLSMode,
					tt.wantMode,
				)
			}

			if cfg.EmailFromEmail != testEmailAddress {
				t.Errorf(
					"EmailFromEmail = %q, want %q",
					cfg.EmailFromEmail,
					testEmailAddress,
				)
			}

			if cfg.AppPublicURL != testPublicURL {
				t.Errorf(
					"AppPublicURL = %q, want %q",
					cfg.AppPublicURL,
					testPublicURL,
				)
			}

			t.Setenv("SMTP_PASSWORD", "")

			_, err = config.LoadConfig()

			assertConfigError(t, err, "SMTP_PASSWORD")
		})
	}
}

// Publicly reachable staging environments require non-placeholder
// JWT signing secrets even when payment integrations use sandbox mode.
func TestValidateConfigStagingRequiresStrongJWTSecret(t *testing.T) {
	t.Parallel()

	if err := config.ValidateConfig(validStagingConfig()); err != nil {
		t.Fatalf("valid staging baseline rejected: %v", err)
	}

	tests := []struct {
		name   string
		secret string
	}{
		{
			name: "empty secret",
		},
		{
			name:   "short secret",
			secret: "short-secret",
		},
		{
			name:   "demo placeholder",
			secret: "demo-only-jwt-secret-key-minimum-32-characters",
		},
		{
			name:   "replacement placeholder",
			secret: "replace-with-a-very-long-random-secret-key-min-32-chars",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := validStagingConfig()
			cfg.JWTSecret = tt.secret

			assertConfigError(
				t,
				config.ValidateConfig(cfg),
				"JWT_SECRET_KEY",
			)
		})
	}
}

func TestValidateConfigWhatsAppDriver(t *testing.T) {
	t.Parallel()

	const bridgeURL = "http://wa-bridge:8090"

	bridgeToken := strings.Repeat("t", 32)

	tests := []struct {
		name      string
		mutate    func(*config.Config)
		wantErr   bool
		wantField string
	}{
		{
			name: "valid staging bridge configuration",
			mutate: func(c *config.Config) {
				c.WhatsAppDriver = "bridge"
				c.WhatsAppBridgeURL = bridgeURL
				c.WhatsAppBridgeToken = bridgeToken
			},
		},
		{
			name: "rejects short bridge token",
			mutate: func(c *config.Config) {
				c.WhatsAppDriver = "bridge"
				c.WhatsAppBridgeURL = bridgeURL
				c.WhatsAppBridgeToken = "short"
			},
			wantErr:   true,
			wantField: "WHATSAPP_BRIDGE_TOKEN",
		},
		{
			name: "rejects missing bridge token",
			mutate: func(c *config.Config) {
				c.WhatsAppDriver = "bridge"
				c.WhatsAppBridgeURL = bridgeURL
			},
			wantErr: true,
		},
		{
			name: "rejects cloud driver without credentials",
			mutate: func(c *config.Config) {
				c.WhatsAppDriver = "cloud"
			},
			wantErr: true,
		},
		{
			name: "rejects unsupported driver",
			mutate: func(c *config.Config) {
				c.WhatsAppDriver = "unsupported-driver"
			},
			wantErr:   true,
			wantField: "WHATSAPP_DRIVER",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := validStagingConfig()
			tt.mutate(cfg)

			err := config.ValidateConfig(cfg)

			if tt.wantErr {
				assertConfigError(t, err, tt.wantField)
				return
			}

			if err != nil {
				t.Fatalf(
					"valid WhatsApp configuration rejected: %v",
					err,
				)
			}
		})
	}
}

func TestValidateConfigSMSDriver(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mutate    func(*config.Config)
		wantErr   bool
		wantField string
	}{
		{
			name: "rejects log driver in staging",
			mutate: func(c *config.Config) {
				c.SMSDriver = "log"
			},
			wantErr:   true,
			wantField: "SMS_DRIVER",
		},
		{
			name: "accepts disabled SMS integration",
			mutate: func(c *config.Config) {
				c.SMSDriver = "disabled"
			},
		},
		{
			name: "accepts staging email bridge",
			mutate: func(c *config.Config) {
				c.EmailDriver = "smtp"
				c.SMTPHost = testSMTPHost
				c.SMTPUsername = testSMTPUsername
				c.SMTPPassword = testSMTPPassword
				c.EmailFromEmail = testEmailAddress
				c.SMTPTLSMode = "starttls"
				c.AppPublicURL = testPublicURL
				c.SMSDriver = "email"
				c.SMSEmailTo = "operator@cassy.example"
			},
		},
		{
			name: "accepts configured staging webhook",
			mutate: func(c *config.Config) {
				c.SMSDriver = "webhook"
				c.SMSWebhookURL = "https://gateway.cassy.example/sms"
			},
		},
		{
			name: "rejects unsupported development driver",
			mutate: func(c *config.Config) {
				c.AppEnv = "development"
				c.SMSDriver = "unsupported-driver"
			},
			wantErr:   true,
			wantField: "SMS_DRIVER",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := validStagingConfig()
			tt.mutate(cfg)

			err := config.ValidateConfig(cfg)

			if tt.wantErr {
				assertConfigError(t, err, tt.wantField)
				return
			}

			if err != nil {
				t.Fatalf(
					"valid SMS configuration rejected: %v",
					err,
				)
			}
		})
	}
}

// Midtrans endpoint overrides are restricted to non-production
// environments and must never be used with live payment credentials.
func TestValidateConfigMidtransStubOverride(t *testing.T) {
	t.Parallel()

	const stubURL = "http://midtrans-stub:9200"

	t.Run("accepts staging sandbox override", func(t *testing.T) {
		t.Parallel()

		cfg := validStagingConfig()
		cfg.MidtransAPIBaseURL = stubURL

		if err := config.ValidateConfig(cfg); err != nil {
			t.Fatalf("valid staging override rejected: %v", err)
		}
	})

	tests := []struct {
		name   string
		config func() *config.Config
	}{
		{
			name: "rejects override in production",
			config: func() *config.Config {
				cfg := validProductionConfig()
				cfg.MidtransAPIBaseURL = stubURL

				return cfg
			},
		},
		{
			name: "rejects override with live merchant mode",
			config: func() *config.Config {
				cfg := validStagingConfig()
				cfg.MidtransAPIBaseURL = stubURL
				cfg.MidtransIsProduction = true
				cfg.MidtransServerKey = testMerchantKey

				return cfg
			},
		},
		{
			name: "rejects override with live platform mode",
			config: func() *config.Config {
				cfg := validStagingConfig()
				cfg.MidtransAPIBaseURL = stubURL
				cfg.PlatformMidtransIsProduction = true
				cfg.PlatformMidtransServerKey = testPlatformKey

				return cfg
			},
		},
		{
			name: "rejects override without URL scheme",
			config: func() *config.Config {
				cfg := validStagingConfig()
				cfg.MidtransAPIBaseURL = "midtrans-stub:9200"

				return cfg
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			assertConfigError(
				t,
				config.ValidateConfig(tt.config()),
				"MIDTRANS_API_BASE_URL",
			)
		})
	}
}
