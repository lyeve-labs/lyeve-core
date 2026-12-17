package main

import (
	"context"
	"database/sql"
	"testing"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest/mockhost"
)

// migrationHost serves a migration handle, the way the engine's host serves
// its pool behind the scoped host.
type migrationHost struct {
	core.Host
	db *sql.DB
}

func (h migrationHost) MigrationDB() *sql.DB { return h.db }

// The goroutine engine keeps the runtime settings in a table of its own and
// reads and writes it through the migration handle, so its scoped host serves
// that handle. Without it, every write answers that nothing was stored.
func TestCapPolicy_GoroutineEngineReachesItsSettingsTable(t *testing.T) {
	// The build's own table stays installed, as it does once the binary
	// boots. A reset to nil would take it from every later test in the
	// process that starts a plugin under it.
	plugin.SetCapPolicy(capPolicy)

	inner := migrationHost{Host: mockhost.New(t).Host(), db: new(sql.DB)}
	sh := core.NewScopedHost(inner, "goroutine-engine", plugin.CapPolicy("goroutine-engine"))
	if sh.MigrationDB() != inner.db {
		t.Error("goroutine-engine's scoped host withholds the migration handle")
	}
}

// The logging plugin counts refused content writes on every tenant to feed
// its event alert rules. Without the hooks grant its scoped host hands it a
// bus that accepts the subscription and delivers nothing, so an alert on
// refused writes never fires.
func TestCapPolicy_LoggingReceivesRefusedWrites(t *testing.T) {
	plugin.SetCapPolicy(capPolicy)

	inner := mockhost.New(t)
	sh := core.NewScopedHost(inner.Host(), "logging", plugin.CapPolicy("logging"))
	received := 0
	sh.Hooks().Subscribe("*", core.EventType("content.validation_refused"), func(context.Context, core.Event) error {
		received++
		return nil
	})

	ev := core.Event{Type: core.EventType("content.validation_refused"), Schema: "articles", TenantID: "acme"}
	if err := inner.Hooks().Publish(context.Background(), ev); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if received != 1 {
		t.Errorf("logging's subscription received %d refused writes, want 1", received)
	}
}
