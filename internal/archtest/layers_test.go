// Package archtest enforces backend architectural boundaries (S5-Q6).
//
// The intended dependency direction is:
//
//	handler -> service -> repository -> domain
//
// Packages under internal/pkg provide shared utilities and must not depend
// on higher-level application layers.
//
// The import graph is obtained through go list without additional tooling.
// Test imports are intentionally excluded because integration tests may
// access multiple layers to prepare fixtures and verify behavior.
package archtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const goListTimeout = 2 * time.Minute

type pkg struct {
	ImportPath string
	Imports    []string
}

type layerRule struct {
	pkg       string
	forbidden []string
}

var rules = []layerRule{
	{
		pkg: "internal/domain",
		forbidden: []string{
			"internal",
		},
	},
	{
		pkg: "internal/repository",
		forbidden: []string{
			"internal/service",
			"internal/handler",
			"internal/realtime",
			"github.com/gin-gonic/gin",
		},
	},
	{
		pkg: "internal/service",
		forbidden: []string{
			"internal/handler",
			"github.com/gin-gonic/gin",
		},
	},
	{
		pkg: "internal/handler",
		forbidden: []string{
			"internal/repository",
		},
	},
	{
		pkg: "internal/pkg",
		forbidden: []string{
			"internal/service",
			"internal/handler",
			"internal/repository",
		},
	},
}

func TestLayering(t *testing.T) {
	ctx, cancel := context.WithTimeout(
		t.Context(),
		goListTimeout,
	)
	defer cancel()

	module := strings.TrimSpace(
		mustOutput(t, ctx, "go", "list", "-m"),
	)

	if module == "" || strings.ContainsAny(module, " \t\r\n") {
		t.Fatalf("expected a single module path, got %q", module)
	}

	out := mustOutput(
		t,
		ctx,
		"go",
		"list",
		"-json",
		"../...",
	)

	decoder := json.NewDecoder(strings.NewReader(out))
	matched := make(map[string]int, len(rules))
	checked := 0

	for {
		var p pkg

		err := decoder.Decode(&p)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode package import graph: %v", err)
		}

		if p.ImportPath == "" {
			t.Fatal("go list returned an empty package import path")
		}

		rel, ok := relativeImportPath(p.ImportPath, module)
		if !ok {
			continue
		}

		for _, rule := range rules {
			if !matchesPackagePrefix(rel, rule.pkg) {
				continue
			}

			matched[rule.pkg]++
			checked++

			for _, imp := range p.Imports {
				dep := imp

				if relative, internal := relativeImportPath(
					imp,
					module,
				); internal {
					dep = relative
				}

				for _, forbidden := range rule.forbidden {
					if !matchesPackagePrefix(dep, forbidden) {
						continue
					}

					t.Errorf(
						"architecture violation: %s imports %s; "+
							"layer %s forbids dependency %s",
						rel,
						dep,
						rule.pkg,
						forbidden,
					)
				}
			}
		}
	}

	// Verify every architectural layer independently. A total package
	// count alone cannot detect a missing or renamed layer.
	for _, rule := range rules {
		if matched[rule.pkg] == 0 {
			t.Errorf(
				"architecture rule matched no packages: %s; "+
					"check the module layout and rule configuration",
				rule.pkg,
			)
		}
	}

	t.Logf(
		"checked %d packages across %d architectural layers",
		checked,
		len(rules),
	)
}

// matchesPackagePrefix matches an exact package path or one of its
// descendants without matching unrelated packages with similar names.
func matchesPackagePrefix(path, prefix string) bool {
	prefix = strings.TrimSuffix(prefix, "/")

	if prefix == "" {
		return false
	}

	return path == prefix ||
		strings.HasPrefix(path, prefix+"/")
}

// relativeImportPath returns a module-relative package path only when
// the import belongs to the specified module.
func relativeImportPath(
	importPath string,
	module string,
) (string, bool) {
	return strings.CutPrefix(importPath, module+"/")
}

// mustOutput executes a command with cancellation and captures stderr
// separately so diagnostic output cannot corrupt structured stdout.
func mustOutput(
	t *testing.T,
	ctx context.Context,
	name string,
	args ...string,
) string {
	t.Helper()

	var stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			t.Fatalf(
				"%s %v interrupted: %v",
				name,
				args,
				ctx.Err(),
			)
		}

		t.Fatalf(
			"%s %v failed: %v\nstderr:\n%s",
			name,
			args,
			err,
			strings.TrimSpace(stderr.String()),
		)
	}

	return string(out)
}

func TestMatchesPackagePrefix(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		path   string
		prefix string
		want   bool
	}{
		{
			name:   "exact package",
			path:   "internal/service",
			prefix: "internal/service",
			want:   true,
		},
		{
			name:   "nested package",
			path:   "internal/service/payment",
			prefix: "internal/service",
			want:   true,
		},
		{
			name:   "similar package name",
			path:   "internal/servicehelper",
			prefix: "internal/service",
		},
		{
			name:   "unrelated package",
			path:   "internal/domain",
			prefix: "internal/service",
		},
		{
			name:   "prefix with trailing slash",
			path:   "internal/domain",
			prefix: "internal/",
			want:   true,
		},
		{
			name:   "exact external dependency",
			path:   "github.com/gin-gonic/gin",
			prefix: "github.com/gin-gonic/gin",
			want:   true,
		},
		{
			name:   "external dependency subpackage",
			path:   "github.com/gin-gonic/gin/binding",
			prefix: "github.com/gin-gonic/gin",
			want:   true,
		},
		{
			name:   "similar external dependency",
			path:   "github.com/gin-gonic/gin-contrib",
			prefix: "github.com/gin-gonic/gin",
		},
		{
			name: "empty prefix",
			path: "internal/service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := matchesPackagePrefix(tt.path, tt.prefix)

			if got != tt.want {
				t.Errorf(
					"matchesPackagePrefix(%q, %q) = %v, want %v",
					tt.path,
					tt.prefix,
					got,
					tt.want,
				)
			}
		})
	}
}

func TestRelativeImportPath(t *testing.T) {
	t.Parallel()

	const module = "github.com/example/backend"

	tests := []struct {
		name       string
		importPath string
		wantPath   string
		wantOK     bool
	}{
		{
			name:       "internal package",
			importPath: module + "/internal/service",
			wantPath:   "internal/service",
			wantOK:     true,
		},
		{
			name:       "nested internal package",
			importPath: module + "/internal/service/payment",
			wantPath:   "internal/service/payment",
			wantOK:     true,
		},
		{
			name:       "external dependency",
			importPath: "github.com/gin-gonic/gin",
			wantPath:   "github.com/gin-gonic/gin",
		},
		{
			name:       "standard library",
			importPath: "context",
			wantPath:   "context",
		},
		{
			name:       "similar module path",
			importPath: module + "-extension/internal/service",
			wantPath:   module + "-extension/internal/service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, ok := relativeImportPath(
				tt.importPath,
				module,
			)

			if got != tt.wantPath || ok != tt.wantOK {
				t.Errorf(
					"relativeImportPath(%q, %q) = (%q, %v), "+
						"want (%q, %v)",
					tt.importPath,
					module,
					got,
					ok,
					tt.wantPath,
					tt.wantOK,
				)
			}
		})
	}
}
