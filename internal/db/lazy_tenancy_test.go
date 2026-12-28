package db

import (
	"context"
	"database/sql"
	"testing"
)

// Unit tests: no DB dependency

func TestLazyTenantConn_Acquired_BeforeAcquire(t *testing.T) {
	lt := NewLazyTenantConn(nil, &noopTenancy{})
	if c := lt.Acquired(); c != nil {
		t.Error("Acquired() should return nil before Acquire() is called")
	}
}

func TestWithLazyTenantConn_RoundTrip(t *testing.T) {
	lt := NewLazyTenantConn(nil, &noopTenancy{})
	ctx := WithLazyTenantConn(context.Background(), lt)

	got := LazyTenantConnFromCtx(ctx)
	if got != lt {
		t.Error("LazyTenantConnFromCtx returned unexpected value")
	}
}

func TestLazyTenantConnFromCtx_NoTenant(t *testing.T) {
	if c := LazyTenantConnFromCtx(context.Background()); c != nil {
		t.Error("LazyTenantConnFromCtx should return nil on bare context")
	}
}

func TestTenantConn_NoTenantScope(t *testing.T) {
	conn, _, err := tenantConn(context.Background())
	if conn != nil || err != nil {
		t.Errorf("tenantConn() = (%v, %v), want (nil, nil)", conn, err)
	}
}

func TestTenantConn_EagerAlreadySet(t *testing.T) {
	// A pin that already holds a conn answers with it and acquires nothing.
	// The pool is nil, so an acquire would panic.
	held := new(sql.Conn)
	ctx, _ := HoldTenantConn(context.Background(), nil, &noopTenancy{}, "acme", held)
	conn, _, err := tenantConn(ctx)
	if conn != held || err != nil {
		t.Errorf("tenantConn(with a held conn) = (%p, %v), want (%p, nil)", conn, err, held)
	}
}

// noopTenancy: satisfies Tenancy without any DB calls

type noopTenancy struct{}

func (n *noopTenancy) Apply(_ context.Context, _ *sql.Conn) error { return nil }
func (n *noopTenancy) Tenant(context.Context) string              { return "" }
func (n *noopTenancy) Reset(_ context.Context, _ *sql.Conn) error { return nil }
