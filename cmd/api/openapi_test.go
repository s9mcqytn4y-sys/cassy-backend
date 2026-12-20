package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"
	"github.com/s9mcqytn4y-sys/cassy-backend/internal/handler"
)

func TestOpenAPIRoutes(t *testing.T) {
	data, err := os.ReadFile("../../docs/Api/OpenApi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}

	mode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(mode) })
	router := gin.New()
	registerRoutes(router, &handlerSet{
		auth:       &handler.AuthHandler{},
		governance: &handler.GovernanceHandler{},
		realtime:   &handler.RealtimeHandler{},
		guestSplit: true,
	})

	parameters := regexp.MustCompile(`:[[:alnum:]_]+|\{[^}]+\}`)
	documented := make(map[string]bool)
	for path, operations := range spec.Paths {
		for method := range operations {
			switch method {
			case "get", "head", "post", "put", "patch", "delete", "options", "trace":
				documented[strings.ToUpper(method)+" "+parameters.ReplaceAllString(path, "{}")] = true
			}
		}
	}

	// Operational probes, the greeting and the vendor-only inbound webhook are outside the client contract.
	operational := []string{
		"GET /",
		"HEAD /health",
		"HEAD /health/live",
		"HEAD /health/ready",
		"GET /api/v1/payments/midtrans/webhook",
		"HEAD /api/v1/payments/midtrans/webhook",
		"GET /api/v1/payments/midtrans/webhook/{}",
		"HEAD /api/v1/payments/midtrans/webhook/{}",
		"GET /api/v1/integrations/klikit/webhook/{}",
		"HEAD /api/v1/integrations/klikit/webhook/{}",
		"POST /api/v1/integrations/klikit/webhook/{}",
	}
	for _, route := range router.Routes() {
		path := parameters.ReplaceAllString(route.Path, "{}")
		operation := route.Method + " " + path
		if !documented[operation] && !slices.Contains(operational, operation) {
			t.Errorf("route missing from OpenAPI: %s", operation)
		}
		delete(documented, operation)
	}
	for operation := range documented {
		t.Errorf("OpenAPI operation has no registered route: %s", operation)
	}
}
