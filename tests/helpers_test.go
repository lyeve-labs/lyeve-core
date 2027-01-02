//go:build integration
// +build integration

// Package tests drives the engine through its routers against a real database.
// Each test starts from internal/testdb, and make test-integration runs them.
package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/internal/testhost"
	"github.com/lyeve-labs/lyeve-core/internal/testsupply/schemaengine"
)

// Test helpers

func testConfig() *config.Config {
	return testConfigFor("postgres")
}

// testConfigFor builds the config for a given driver. The routers read the
// dialect from DatabaseDriver, not from the pool, and an empty value resolves
// to Postgres, so a MySQL or MSSQL pool driven by the default config gets
// PostgreSQL syntax and fails on the first dialect-specific statement.
func testConfigFor(driver string) *config.Config {
	const secret = "test-secret-32-bytes-long-enough!"
	return &config.Config{
		JWTSecret: secret,
		// The routers verify against JWTSecrets. JWTSecret alone only signs.
		// config.Load derives one from the other, which a literal skips, and
		// an empty verification set rejects every token the handlers issue.
		JWTSecrets:       []string{secret},
		DatabaseDriver:   driver,
		JWTExpirySecs:    3600,
		CORSOrigins:      []string{"*"},
		RateLimitRPS:     0,
		PasswordHashAlgo: "bcrypt",
		MaxBodyBytes:     1 << 20,
		SetupToken:       testSetupToken,
	}
}

// testSetupToken is the operator's LYEVE_SETUP_TOKEN in every config these
// tests build. First-run setup refuses a caller who does not present it.
const testSetupToken = "integration-setup-token-0123"

var setupHeaders = map[string]string{"X-Setup-Token": testSetupToken}

func doJSON(t *testing.T, handler http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody *strings.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	} else {
		reqBody = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reqBody)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	return rr
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(b)
}

func parseBody(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(rr.Body).Decode(&m); err != nil {
		t.Logf("response body: %s", rr.Body.String())
		t.Fatalf("decode response JSON: %v", err)
	}
	return m
}

// supplyEngine defines a content type and returns the engine that serves it.
// The kernel mounts no route that creates a schema, because authoring belongs to
// the plugin that registers the engine. The router reads the type through the
// engine's core.SchemaSource and its content rules, as it reads a plugin's.
func supplyEngine(t *testing.T, pool db.DB, name string, fields ...map[string]any) *schemaengine.Engine {
	t.Helper()
	def := mustJSON(t, map[string]any{"name": name, "fields": fields})
	eng := schemaengine.New(testhost.New(pool))
	if err := eng.Apply(context.Background(), name, json.RawMessage(def)); err != nil {
		t.Fatalf("define schema %s: %v", name, err)
	}
	return eng
}

func cleanupSchema(t *testing.T, pool db.DB, name string) {
	t.Helper()
	ctx := context.Background()
	table := domain.TableName(name)
	pool.Exec(ctx, fmt.Sprintf("DROP TABLE IF EXISTS %s CASCADE", table)) //nolint:errcheck
	// The supplied engine keeps the definition in memory, so the generated
	// table is all there is to clean up.
}
