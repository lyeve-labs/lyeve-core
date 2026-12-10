//go:build integration
// +build integration

// Multi-tenancy isolation integration tests.
//
// These tests write content into two tenants of one generated table and
// verify that each tenant lists and reads only its own rows. The tenant_id
// predicate on every query is what enforces it. The second tenant is reached
// through the super admin's X-Tenant-ID override.
//
// Requires: testcontainers (Docker). Run with:
//
//	go test -tags=integration -run TestTenantIsolation ./tests/ -v

package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/lyeve-labs/lyeve-core/internal/api"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// Tenant isolation via API router

func TestTenantIsolation_Postgres(t *testing.T) {
	pool := testdb.Postgres(t)
	testTenantIsolation(t, pool, "postgres")
}

func TestTenantIsolation_MySQL(t *testing.T) {
	pool := testdb.MySQL(t)
	testTenantIsolation(t, pool, "mysql")
}

func TestTenantIsolation_MSSQL(t *testing.T) {
	pool := testdb.MSSQL(t)
	testTenantIsolation(t, pool, "mssql")
}

func testTenantIsolation(t *testing.T, pool db.DB, dialect string) {
	t.Helper()
	ctx := context.Background()
	cfg := testConfigFor(dialect)

	pool.Exec(ctx, "DELETE FROM sys_users") //nolint:errcheck

	adminRouter, err := api.NewAdminRouter(pool, cfg)
	if err != nil {
		t.Fatalf("admin router: %v", err)
	}

	rr := doJSON(t, adminRouter, "POST", "/api/admin/setup",
		mustJSON(t, map[string]string{"email": "admin@test.local", "password": "password123"}), setupHeaders)
	if rr.Code != http.StatusCreated {
		t.Fatalf("setup failed: %d %s", rr.Code, rr.Body)
	}

	const schemaName = "tenant_isolated_items"
	t.Cleanup(func() { cleanupSchema(t, pool, schemaName) })
	eng := supplyEngine(t, pool, schemaName,
		map[string]any{"name": "label", "field_type": "text", "required": true})

	// The engine hands the content routes the schema engine's source and its
	// content rules. Without the rules every content write is refused before
	// any tenant is consulted.
	hookReg := hooks.NewRegistry()
	apiRouter, err := api.NewAPIRouter(pool, cfg, hookReg,
		api.WithSchemaSource(eng.SchemaSource()), api.WithContentRules(core.ContentRulesOf(eng)))
	if err != nil {
		t.Fatalf("api router: %v", err)
	}

	rr = doJSON(t, apiRouter, "POST", "/api/v1/auth/token",
		mustJSON(t, map[string]string{"email": "admin@test.local", "password": "password123"}), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rr.Code, rr.Body)
	}
	apiToken := parseBody(t, rr)["token"].(string)

	// The token resolves the default tenant. The same token with the header
	// override acts in the second tenant.
	const otherTenant = "tenant_b"
	tenants := map[string]map[string]string{
		"default":   {"Authorization": "Bearer " + apiToken},
		otherTenant: {"Authorization": "Bearer " + apiToken, "X-Tenant-ID": otherTenant},
	}
	ids := map[string]string{}

	t.Run("create_item_in_each_tenant", func(t *testing.T) {
		for name, h := range tenants {
			payload := map[string]any{"data": map[string]any{"label": name + "-item"}}
			rr := doJSON(t, apiRouter, "POST", "/api/v1/content/"+schemaName, mustJSON(t, payload), h)
			if rr.Code != http.StatusCreated {
				t.Fatalf("create in %s: %d %s", name, rr.Code, rr.Body)
			}
			ids[name] = fmt.Sprintf("%v", parseBody(t, rr)["id"])
		}
	})

	t.Run("each_tenant_lists_only_its_own", func(t *testing.T) {
		for name, h := range tenants {
			rr := doJSON(t, apiRouter, "GET", "/api/v1/content/"+schemaName, "", h)
			if rr.Code != http.StatusOK {
				t.Fatalf("list in %s: %d %s", name, rr.Code, rr.Body)
			}
			// The list endpoint answers a bare array.
			var items []struct {
				ID   any            `json:"id"`
				Data map[string]any `json:"data"`
			}
			if err := json.NewDecoder(rr.Body).Decode(&items); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("%s lists %d items, want only its own: %+v", name, len(items), items)
			}
			if got := fmt.Sprintf("%v", items[0].ID); got != ids[name] {
				t.Errorf("%s lists item %s, want its own %s", name, got, ids[name])
			}
			if items[0].Data["label"] != name+"-item" {
				t.Errorf("%s lists label %v, want %s-item", name, items[0].Data["label"], name)
			}
		}
	})

	t.Run("each_tenant_cannot_read_the_others_item", func(t *testing.T) {
		for name, h := range tenants {
			for owner, id := range ids {
				if owner == name {
					continue
				}
				rr := doJSON(t, apiRouter, "GET", "/api/v1/content/"+schemaName+"/"+id, "", h)
				if rr.Code != http.StatusNotFound {
					t.Errorf("%s read %s's item %s: %d %s, want 404", name, owner, id, rr.Code, rr.Body)
				}
			}
		}
	})
}
