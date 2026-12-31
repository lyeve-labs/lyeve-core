package runtime

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lyeve-labs/lyeve-core/internal/api"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/cluster"
	"github.com/lyeve-labs/lyeve-core/pkg/core/enginehost"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// Topics the engine itself uses on the instance bus. Plugin topics are
// prefixed with "plugin.<name>." by the host, so they cannot collide.
const (
	topicContentFlush    = "core.content.flush"
	topicSettingsChanged = "core.settings.changed"
)

// broadcastTimeout bounds a broadcast made from a request path. The write it
// follows has already committed, so a slow notice must not hold the response.
const broadcastTimeout = 2 * time.Second

// replicaSync carries what one replica changes to the others: every cache
// the engine keeps in process memory, and, through the bus it hands the
// licensing implementation, the license. It wires its
// subscriptions during boot, long before anything can say whether this
// install runs more than one replica, so the relay it wires them on exists
// from the start and a transport is attached later or never. Never is the
// single-instance install: every method below still runs, and every broadcast
// it makes is dropped because there is nobody to tell.
type replicaSync struct {
	bus    *cluster.Relay
	logger *slog.Logger

	content      atomic.Pointer[db.ContentStore]
	contentFlush *cluster.Coalescer

	// settingsDue asks for the stored settings to be read, and settingsUntold
	// for a save to be announced again. Each holds one request, which stands
	// for all that came in since the last.
	settingsDue, settingsUntold chan struct{}
	settingsRetry               time.Duration
}

// newReplicaSync builds the relay this process broadcasts and subscribes on.
// instanceID is what the operator set, and an empty one is generated.
func newReplicaSync(instanceID string, logger *slog.Logger) *replicaSync {
	relay := cluster.NewRelay(instanceID, logger)
	return &replicaSync{
		bus:          relay,
		logger:       logger,
		contentFlush: cluster.NewCoalescer(relay, topicContentFlush, 250*time.Millisecond),

		settingsDue:    make(chan struct{}, 1),
		settingsUntold: make(chan struct{}, 1),
		settingsRetry:  5 * time.Second,
	}
}

// attach starts carrying broadcasts over t, which a plugin owns. Polling runs
// on ctx.
func (r *replicaSync) attach(ctx context.Context, t cluster.Transport) {
	r.bus.Attach(ctx, t)
}

// Bus returns the relay.
func (r *replicaSync) Bus() cluster.Bus { return r.bus }

// broadcast sends payload detached from the caller's cancellation. See
// broadcastOn.
func (r *replicaSync) broadcast(ctx context.Context, topic string, payload any) {
	broadcastOn(ctx, r.bus, r.logger, topic, payload)
}

// broadcastOn sends payload on bus detached from the caller's cancellation. A
// failure is logged: the local change stands, and the other replicas converge
// when their TTL lapses. A nil bus is a process with no replicas to tell.
func broadcastOn(ctx context.Context, bus cluster.Bus, logger *slog.Logger, topic string, payload any) {
	if bus == nil {
		return
	}
	bctx, cancel := context.WithTimeout(engine.Detach(ctx), broadcastTimeout)
	defer cancel()
	if err := bus.Broadcast(bctx, topic, payload); err != nil {
		logger.WarnContext(ctx, "instance bus broadcast failed", "topic", topic, "err", err)
	}
}

// wireContent is called with every content store a router build creates. The
// latest is the one reads are served from. The content caches live in process
// memory, so without this a write on one replica would leave the others
// serving the old rows until CACHE_TTL.
func (r *replicaSync) wireContent(cs *db.ContentStore) {
	if cs == nil {
		return
	}
	first := r.content.Swap(cs) == nil
	cs.OnInvalidate(func(_ context.Context, inv db.Invalidation) { r.contentFlush.Mark(contentFlushKey(inv)) })
	if first {
		r.bus.Subscribe(topicContentFlush, r.flushContent)
	}
}

// contentFlushAll is the flush key of a write whose rows nobody can name.
const contentFlushAll = "*"

// contentFlushKey is the key a write marks for the other replicas: the tenant
// and the schema it wrote, the tenant alone for a write that changed several
// types, or contentFlushAll for a write whose rows the store cannot name.
func contentFlushKey(inv db.Invalidation) string {
	if inv.Every {
		return contentFlushAll
	}
	return inv.Tenant + ":" + inv.Schema
}

// flushContent drops what another replica's writes changed: for each tenant
// the message names, that schema's items and lists, or every item and list
// of the tenant when it names no schema. A key that names no tenant, such as
// contentFlushAll or the bare schema a replica of an earlier release sends,
// and a message that cannot be read drop every cache.
func (r *replicaSync) flushContent(ctx context.Context, m cluster.Message) {
	cur := r.content.Load()
	if cur == nil {
		return
	}
	var p cluster.KeysPayload
	if err := json.Unmarshal(m.Payload, &p); err != nil || len(p.Keys) == 0 {
		cur.FlushCaches(ctx)
		return
	}
	for _, k := range p.Keys {
		if !strings.Contains(k, ":") {
			cur.FlushCaches(ctx)
			return
		}
	}
	for _, k := range p.Keys {
		// A schema name holds no colon, so the last one ends the tenant.
		i := strings.LastIndexByte(k, ':')
		cur.FlushTenantSchema(ctx, k[:i], k[i+1:])
	}
}

// settingsReloader is what a settings save reloads the plugins through, and
// it tells the other replicas of the save.
type settingsReloader struct {
	api.PluginConfigReloader
	replicas *replicaSync
}

var _ api.SaveListener = settingsReloader{}

// SettingsSaved announces the save, and has this replica read the stored
// settings again when it could not.
func (s settingsReloader) SettingsSaved(ctx context.Context, applied bool) {
	if !applied {
		request(s.replicas.settingsDue)
	}
	s.replicas.announceSettings(ctx)
}

// request puts one request on ch unless one is waiting there already.
func request(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// announceSettings tells the other replicas that a setting was saved. The
// message holds no setting: each replica reads the stored ones itself. No
// cached setting expires on its own, so an announcement that fails is made
// again.
func (r *replicaSync) announceSettings(ctx context.Context) {
	bctx, cancel := context.WithTimeout(engine.Detach(ctx), broadcastTimeout)
	defer cancel()
	if err := r.bus.Broadcast(bctx, topicSettingsChanged, struct{}{}); err != nil {
		r.logger.WarnContext(ctx, "the other replicas were not told of a settings save, trying again", "after", r.settingsRetry, "err", err)
		time.AfterFunc(r.settingsRetry, func() { request(r.settingsUntold) })
	}
}

// followSettings runs install, which reads the stored settings, each time
// another replica reports a save, and again after a while when it fails.
// After each install that succeeds it runs reload. A plugin can take a while
// to rebuild a client, so reload has a goroutine of its own, and a later save
// is installed meanwhile and answered by one more reload. Both end with ctx.
func (r *replicaSync) followSettings(ctx context.Context, install func(context.Context) error, reload func(context.Context)) {
	installed := make(chan struct{}, 1)
	r.bus.Subscribe(topicSettingsChanged, func(context.Context, cluster.Message) { request(r.settingsDue) })
	engine.GoSafe("replica-settings", func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.settingsUntold:
				r.announceSettings(ctx)
			case <-r.settingsDue:
				if install(ctx) != nil {
					time.AfterFunc(r.settingsRetry, func() { request(r.settingsDue) })
					continue
				}
				request(installed)
			}
		}
	})
	engine.GoSafe("replica-settings-reload", func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-installed:
				reload(ctx)
			}
		}
	})
}

// wireQueryCache makes a plugin's InvalidateCache reach every replica's query
// cache. The host sends. This subscribes.
func (r *replicaSync) wireQueryCache(host any) {
	local, ok := host.(interface{ InvalidateCacheLocal(string) int })
	if !ok {
		return
	}
	r.bus.Subscribe(enginehost.TopicQueryCacheInvalidate, func(_ context.Context, m cluster.Message) {
		var p cluster.KeysPayload
		if err := json.Unmarshal(m.Payload, &p); err != nil {
			r.logger.Warn("instance bus: unreadable query cache invalidation", "err", err)
			return
		}
		for _, k := range p.Keys {
			local.InvalidateCacheLocal(k)
		}
	})
}
