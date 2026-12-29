package enginehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

func TestHookBusAdapter_Publish_StampsTenantIDOnCtx(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	// Register a subscriber that reads the tenant from ctx.
	var capturedTenant string
	sub := adapter.Subscribe("articles", core.AfterCreate, func(ctx context.Context, e core.Event) error {
		capturedTenant = core.TenantIDFromCtx(ctx)
		return nil
	})
	defer sub.Unsubscribe()

	event := core.Event{
		Type:     core.AfterCreate,
		Schema:   "articles",
		TenantID: "tenant-abc",
	}

	// Publish with a bare context (no tenant stamped).
	err := adapter.Publish(context.Background(), event)
	require.NoError(t, err)
	assert.Equal(t, "tenant-abc", capturedTenant,
		"Publish must stamp event.TenantID onto ctx so subscribers reading core.TenantIDFromCtx get it")
}

func TestHookBusAdapter_Publish_ForwardsTenantIDToHooksEvent(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var capturedTenant string
	sub := adapter.Subscribe("articles", core.AfterCreate, func(ctx context.Context, e core.Event) error {
		capturedTenant = e.TenantID
		return nil
	})
	defer sub.Unsubscribe()

	event := core.Event{
		Type:     core.AfterCreate,
		Schema:   "articles",
		TenantID: "tenant-xyz",
	}

	err := adapter.Publish(context.Background(), event)
	require.NoError(t, err)
	assert.Equal(t, "tenant-xyz", capturedTenant,
		"Publish must forward TenantID into the hooks.Event so subscribers can read e.TenantID")
}

func TestHookBusAdapter_Publish_EmptyTenantID_NoStamp(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var tenantFromCtx string
	var tenantFromEvent string
	sub := adapter.Subscribe("articles", core.AfterCreate, func(ctx context.Context, e core.Event) error {
		tenantFromCtx = core.TenantIDFromCtx(ctx)
		tenantFromEvent = e.TenantID
		return nil
	})
	defer sub.Unsubscribe()

	event := core.Event{
		Type:     core.AfterCreate,
		Schema:   "articles",
		TenantID: "", // empty
	}

	err := adapter.Publish(context.Background(), event)
	require.NoError(t, err)
	assert.Empty(t, tenantFromCtx,
		"empty TenantID must not stamp ctx (no-op)")
	assert.Empty(t, tenantFromEvent,
		"empty TenantID must produce empty TenantID in hooks.Event")
}

func TestHookBusAdapter_Subscribe_ReceivesTenantIDFromCtx(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var capturedEvent core.Event
	sub := adapter.Subscribe("posts", core.AfterUpdate, func(ctx context.Context, e core.Event) error {
		capturedEvent = e
		return nil
	})
	defer sub.Unsubscribe()

	// Pre-stamp the ctx with a tenant.
	ctx := core.WithTenantID(context.Background(), "ctx-tenant")

	event := core.Event{
		Type:   core.AfterUpdate,
		Schema: "posts",
		// Even without setting event.TenantID, if the ctx already carries
		// a tenant, Publish should NOT lose it.
		TenantID: "event-tenant",
	}

	err := adapter.Publish(ctx, event)
	require.NoError(t, err)

	// The event's TenantID takes precedence over ctx (authoritative).
	assert.Equal(t, "event-tenant", capturedEvent.TenantID,
		"Subscribe handler must receive event.TenantID forwarded from hooks.Event")
	// ctx should have the event tenant stamped, overriding the original ctx tenant.
	// (Verify by reading from ctx inside the subscriber)
}

func TestHookBusAdapter_Publish_MultipleSubscribers_AllGetTenantID(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var tenant1, tenant2 string

	sub1 := adapter.Subscribe("items", core.AfterDelete, func(ctx context.Context, e core.Event) error {
		tenant1 = e.TenantID
		return nil
	})
	defer sub1.Unsubscribe()

	sub2 := adapter.Subscribe("items", core.AfterDelete, func(ctx context.Context, e core.Event) error {
		tenant2 = e.TenantID
		return nil
	})
	defer sub2.Unsubscribe()

	event := core.Event{
		Type:     core.AfterDelete,
		Schema:   "items",
		TenantID: "multi-tenant",
	}

	err := adapter.Publish(context.Background(), event)
	require.NoError(t, err)
	assert.Equal(t, "multi-tenant", tenant1)
	assert.Equal(t, "multi-tenant", tenant2,
		"all subscribers must receive TenantID, not just the first one")
}

func TestHookBusAdapter_Publish_TenantIDFromCtxPreservedForSubscribers(t *testing.T) {
	// Verify that when event.TenantID is set, Publish stamps ctx so that
	// core.TenantIDFromCtx returns that tenant, and any further subscriber that
	// reads the context directly (not the event) sees it.
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var ctxTenant string
	// Register a raw hooks.Hook directly on the registry (bypassing Subscribe)
	// to simulate a subscriber that only reads the context, not the core.Event.
	reg.Register("direct", hooks.AfterCreate, func(ctx context.Context, e hooks.Event) error {
		ctxTenant = core.TenantIDFromCtx(ctx)
		return nil
	})

	event := core.Event{
		Type:     core.AfterCreate,
		Schema:   "direct",
		TenantID: "direct-tenant",
	}

	err := adapter.Publish(context.Background(), event)
	require.NoError(t, err)
	assert.Equal(t, "direct-tenant", ctxTenant,
		"even raw hooks (not via Subscribe) must see the tenant from ctx after Publish stamps it")
}

// A subscriber that also writes content skips the events its own writes
// produce by Source, and a flow trigger reads the row by RecordID. Both have
// to survive between Publish and Subscribe, or every subscriber sees an
// anonymous event about no row.
func TestHookBusAdapter_Publish_ForwardsRecordIDAndSource(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var got core.Event
	sub := adapter.Subscribe("*", core.AfterUpdate, func(ctx context.Context, e core.Event) error {
		got = e
		return nil
	})
	defer sub.Unsubscribe()

	ctx := core.WithTenantID(context.Background(), "tenant-rec")
	sent := core.ContentEvent(ctx, "graphql", core.AfterUpdate, "articles", "rec-1",
		map[string]any{"title": "old"}, map[string]any{"title": "new"})
	require.NoError(t, adapter.Publish(ctx, sent))

	assert.Equal(t, "rec-1", got.RecordID)
	assert.Equal(t, "graphql", got.Source)
	assert.Equal(t, "tenant-rec", got.TenantID)
	assert.Equal(t, "new", got.Data["title"])
	assert.Equal(t, "old", got.OldData["title"])
}

// A subscriber reads the actor from the event it is handed, because it often
// runs after the request is gone. The adapter rebuilds the event on both
// sides of the registry, so the actor has to survive both copies.
func TestHookBusAdapter_Publish_ForwardsActorID(t *testing.T) {
	reg := hooks.NewRegistry()
	adapter := &hookBusAdapter{registry: reg}

	var got core.Event
	sub := adapter.Subscribe("*", core.AfterCreate, func(ctx context.Context, e core.Event) error {
		got = e
		return nil
	})
	defer sub.Unsubscribe()

	ctx := core.WithTenantID(context.Background(), "tenant-actor")
	ctx = context.WithValue(ctx, core.ClaimsKey, &core.AuthClaims{UserID: "user-7"})
	require.NoError(t, adapter.Publish(ctx, core.ContentEvent(ctx, "graphql", core.AfterCreate, "articles", "rec-2", nil, map[string]any{"title": "x"})))

	assert.Equal(t, "user-7", got.ActorID)
	assert.Equal(t, core.ActorKindUser, got.ActorKind)
}

// A subscriber orders and ages events by their timestamp and tells replicas
// apart by the instance, so an event reaches it with both whoever published
// it: the engine's own handlers through the registry, or a plugin through
// the host's publisher. The instance is the one the engine was configured
// with, and a publisher's own timestamp is kept.
func TestHookBusAdapter_Subscribe_CarriesTimestampAndInstance(t *testing.T) {
	reg := hooks.NewRegistry()
	h := &engineHost{registry: reg, cfg: &config.Config{InstanceID: "replica-a"}}

	var got []core.Event
	sub := h.Hooks().Subscribe("articles", core.AfterCreate, func(_ context.Context, e core.Event) error {
		got = append(got, e)
		return nil
	})
	defer sub.Unsubscribe()

	before := time.Now().UTC()
	require.NoError(t, reg.Run(context.Background(), hooks.Event{Type: hooks.AfterCreate, Schema: "articles"}))
	require.NoError(t, h.HookPublisher().Publish(context.Background(), core.Event{Type: core.AfterCreate, Schema: "articles", Source: core.SourcePlugin}))
	stamped := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, h.HookPublisher().Publish(context.Background(), core.Event{Type: core.AfterCreate, Schema: "articles", Source: core.SourcePlugin, Timestamp: stamped}))
	after := time.Now().UTC()

	require.Len(t, got, 3)
	for i, e := range got[:2] {
		assert.False(t, e.Timestamp.Before(before) || e.Timestamp.After(after), "event %d timestamp %s", i, e.Timestamp)
		assert.Equal(t, "replica-a", e.InstanceID, "event %d", i)
	}
	assert.Equal(t, stamped, got[2].Timestamp)
	assert.Equal(t, "replica-a", got[2].InstanceID)
}

// A plugin subscribes through the host it was started with, so the warning a
// failed after-event logs names that plugin, and the error the publisher gets
// back reads and matches as the subscriber wrote it.
func TestScopedHookBus_AfterEventFailureNamesSubscriberPlugin(t *testing.T) {
	var buf bytes.Buffer
	previous, logOut, logFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(logOut)
		log.SetFlags(logFlags)
	})

	reg := hooks.NewRegistry()
	audit := core.NewScopedHost(&engineHost{registry: reg}, "audit", core.CapHooks)
	sub := audit.Hooks().Subscribe("articles", core.AfterDelete, func(context.Context, core.Event) error {
		return errors.New("audit store down")
	})
	defer sub.Unsubscribe()

	err := reg.Run(context.Background(), hooks.Event{Type: hooks.AfterDelete, Schema: "articles"})
	require.EqualError(t, err, "hook articles/after_delete: audit store down")

	var entry map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
	assert.Equal(t, "audit", entry["subscriber"])
	assert.Equal(t, "after_delete", entry["event"])

	refused := errors.New("title is taken")
	refusal := audit.Hooks().Subscribe("articles", core.BeforeCreate, func(context.Context, core.Event) error {
		return refused
	})
	defer refusal.Unsubscribe()
	require.ErrorIs(t, reg.Run(context.Background(), hooks.Event{Type: hooks.BeforeCreate, Schema: "articles"}), refused,
		"a refusal must still match through the plugin's name on it")
}

// A plugin hears license.changed through its host whether or not it holds
// CapHooks, so the warning a failed handler logs names that plugin either way,
// once per interval however often the license changes.
func TestScopedHookBus_SystemEventFailureNamesSubscriberPlugin(t *testing.T) {
	var buf bytes.Buffer
	previous, logOut, logFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(logOut)
		log.SetFlags(logFlags)
	})

	reg := hooks.NewRegistry()
	for _, host := range []*core.ScopedHost{
		core.NewScopedHost(&engineHost{registry: reg}, "ai", core.CapHooks),
		core.NewScopedHost(&engineHost{registry: reg}, "waf", 0),
	} {
		sub := host.Hooks().On(core.EventLicenseChanged, func(context.Context, core.HookEvent) error {
			return errors.New("gate store down")
		})
		defer sub.Unsubscribe()
	}

	for range 3 {
		err := reg.RunSystem(context.Background(), core.EventLicenseChanged, nil)
		require.EqualError(t, err, "system event license.changed: gate store down\nsystem event license.changed: gate store down")
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2, "each plugin's failing handler logs once per interval")
	var subscribers []string
	for _, line := range lines {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		assert.Equal(t, core.EventLicenseChanged, entry["event"])
		subscribers = append(subscribers, entry["subscriber"].(string))
	}
	assert.Equal(t, []string{"ai", "waf"}, subscribers)
}
