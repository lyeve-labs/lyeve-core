package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/testdb"
	"github.com/lyeve-labs/lyeve-core/pkg/cluster"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
)

// sharedTransport hands every message one replica publishes to all of them,
// the publisher included, as a transport over one table does.
type sharedTransport struct {
	mu       sync.Mutex
	deliver  []func(context.Context, cluster.Message)
	failures []error
	sent     []string
}

// fail has the next publishes fail, one with each of errs.
func (s *sharedTransport) fail(errs ...error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = errs
}

// topics lists what was published.
func (s *sharedTransport) topics() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.sent...)
}

func (s *sharedTransport) Publish(ctx context.Context, m cluster.Message) error {
	s.mu.Lock()
	if len(s.failures) > 0 {
		err := s.failures[0]
		s.failures = s.failures[1:]
		s.mu.Unlock()
		return err
	}
	s.sent = append(s.sent, m.Topic)
	all := append([]func(context.Context, cluster.Message){}, s.deliver...)
	s.mu.Unlock()
	for _, d := range all {
		d(ctx, m)
	}
	return nil
}

func (s *sharedTransport) Run(ctx context.Context, deliver func(context.Context, cluster.Message)) {
	s.mu.Lock()
	s.deliver = append(s.deliver, deliver)
	s.mu.Unlock()
	<-ctx.Done()
}

func (s *sharedTransport) running() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.deliver)
}

// next waits for one apply on ch.
func next(t *testing.T, ch <-chan struct{}, why string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(why)
	}
}

// followingReplica is a replica on table that follows saves. Each of its reads
// is reported on the channel, and fails with the next of errs.
func followingReplica(t *testing.T, table *sharedTransport, errs []error) (*replicaSync, chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r, applied := newReplicaSync("", slog.Default()), make(chan struct{}, 8)
	r.settingsRetry = 10 * time.Millisecond
	r.followSettings(ctx, func(context.Context) error {
		var err error
		if len(errs) > 0 {
			err, errs = errs[0], errs[1:]
		}
		applied <- struct{}{}
		return err
	}, func(context.Context) {})
	before := table.running()
	r.attach(ctx, table)
	require.Eventually(t, func() bool { return table.running() == before+1 }, 5*time.Second, time.Millisecond)
	return r, applied
}

// A save has every other replica install the stored settings.
func TestReplicaSync_SettingsSaveReachesTheOtherReplicas(t *testing.T) {
	table := &sharedTransport{}
	a, appliedA := followingReplica(t, table, nil)
	_, appliedB := followingReplica(t, table, nil)
	_, appliedC := followingReplica(t, table, nil)

	settingsReloader{replicas: a}.SettingsSaved(context.Background(), true)
	next(t, appliedB, "replica b never heard of the save")
	next(t, appliedC, "replica c never heard of the save")
	assert.Empty(t, appliedA, "the replica that saved applied its own message")
}

// The replica that saved, and could not read the settings back, tells the
// others and reads them again itself.
func TestReplicaSync_ASaveItCouldNotReadIsReadAgain(t *testing.T) {
	table := &sharedTransport{}
	a, appliedA := followingReplica(t, table, nil)
	_, appliedB := followingReplica(t, table, nil)

	settingsReloader{replicas: a}.SettingsSaved(context.Background(), false)
	next(t, appliedB, "replica b never heard of the save")
	next(t, appliedA, "the replica that saved stays on the old values")
}

// No cached setting expires, so a read that fails is made again until it
// succeeds, and so is an announcement.
func TestReplicaSync_AFailedReadOrAnnouncementIsMadeAgain(t *testing.T) {
	down := errors.New("the database is away")
	table := &sharedTransport{}
	a, _ := followingReplica(t, table, nil)
	_, appliedB := followingReplica(t, table, []error{down, down})
	table.fail(down, down)

	settingsReloader{replicas: a}.SettingsSaved(context.Background(), true)
	for range 3 {
		next(t, appliedB, "the read was given up")
	}
	select {
	case <-appliedB:
		t.Fatal("a read that succeeded was made again")
	case <-time.After(100 * time.Millisecond):
	}
}

// A plugin that takes long to reload holds up no later save: its values are
// installed at once, and one more reload answers for all that came meanwhile.
func TestReplicaSync_ASlowReloadHoldsUpNoLaterSave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := newReplicaSync("", slog.Default())
	installed, reloading, finish := make(chan struct{}, 8), make(chan struct{}, 8), make(chan struct{})
	answer := make(chan error, 8)
	r.followSettings(ctx,
		func(context.Context) error { installed <- struct{}{}; return <-answer },
		func(context.Context) { reloading <- struct{}{}; <-finish })

	answer <- nil
	request(r.settingsDue)
	next(t, installed, "the first save was never installed")
	next(t, reloading, "the first reload never ran")
	for range 3 {
		answer <- nil
		request(r.settingsDue)
		next(t, installed, "a later save waited for the reload")
	}
	// A read that fails asks for no reload. Once it runs, the three before it
	// have asked for theirs.
	answer <- errors.New("the database is away")
	request(r.settingsDue)
	next(t, installed, "a later save waited for the reload")
	finish <- struct{}{}
	next(t, reloading, "the saves installed during a reload never reached the plugins")
	finish <- struct{}{}
	select {
	case <-reloading:
		t.Fatal("three saves took more than one further reload")
	case <-time.After(100 * time.Millisecond):
	}
}

// settingsPeer is a reloadable plugin that carries the engine's messages, so
// a test stands for the other replicas.
type settingsPeer struct {
	host     core.Host
	onStart  func(context.Context) error
	table    *sharedTransport
	reloaded chan string
}

func (p *settingsPeer) Name() string               { return "settings-peer" }
func (p *settingsPeer) Stop(context.Context) error { return nil }
func (p *settingsPeer) Start(ctx context.Context, host core.Host) error {
	p.host = host
	return p.onStart(ctx)
}
func (p *settingsPeer) ClusterTransport() cluster.Transport { return p.table }
func (p *settingsPeer) ReloadConfig(context.Context) error {
	cfg := p.host.Config()
	p.reloaded <- cfg.String("settings_peer_theirs") + " " + cfg.String("settings_peer_ours")
	return nil
}

// settingsPeerChild marks the process that runs the boot below.
const settingsPeerChild = "LYEVE_TEST_SETTINGS_PEER_CHILD"

// The runtime wires both halves: a save it serves is announced, and a save
// another replica announces is read from the database and reaches the plugins.
func TestRun_CarriesASettingsSaveBetweenReplicas(t *testing.T) {
	if !testdb.ShouldTest("postgres") {
		t.Skip("postgres not selected")
	}
	// A second database boot in one process registers its process-wide
	// providers again, so this one runs in a process of its own.
	if os.Getenv(settingsPeerChild) == "" {
		cmd := exec.Command(os.Args[0],
			"-test.run=^TestRun_CarriesASettingsSaveBetweenReplicas$", "-test.count=1", "-test.timeout=5m")
		cmd.Env = append(os.Environ(), settingsPeerChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "the boot failed in its own process:\n%s", out)
		return
	}
	pool, dsn := testdb.PostgresWithDSN(t)
	admin, state := freeAddr(t), t.TempDir()
	const setupToken, key = "settings-peer-setup-token-0001", "settings-peer-encryption-key-distinct-01234567"
	for k, v := range map[string]string{
		"DATABASE_URL":            dsn,
		"DATABASE_REPLICA_URL":    "",
		"APP_ENV":                 "development",
		"ADMIN_LISTEN_ADDR":       admin,
		"API_LISTEN_ADDR":         freeAddr(t),
		"JWT_SECRET":              "settings-peer-jwt-secret-0123456789abcdef0123456",
		"ENCRYPTION_KEY":          key,
		"JWT_KEY_PATH":            filepath.Join(state, "jwt_key.json"),
		"LYEVE_LICENSE_CACHE_DIR": state,
		"LYEVE_LICENSE_KEY":       "",
		"LYEVE_SETUP_TOKEN":       setupToken,
		"LYEVE_MODE":              "",
		"LYEVE_SETUP_MODE":        "",
		"LYEVE_PLUGINS":           "",
		"MIGRATIONS_PATH":         filepath.Join("..", "..", "migrations"),
		"STORAGE_LOCAL_PATH":      t.TempDir(),
	} {
		t.Setenv(k, v)
	}
	store := db.NewPluginConfigStore(pool).WithSealer(db.NewConfigSealer(key))
	save := func(ctx context.Context, value string) error {
		return store.Set(core.WithTenantID(ctx, "default"), "settings-peer", map[string]any{"settings_peer_theirs": value}, nil)
	}
	p := &settingsPeer{table: &sharedTransport{}, reloaded: make(chan string, 16)}
	// Another replica saves after this one read the settings and before its
	// transport listens, so no message tells it.
	p.onStart = func(ctx context.Context) error { return save(ctx, "early") }
	plugin.RegisterPluginWithCaps(p.Name(), func() core.Plugin { return p }, 0)
	t.Cleanup(func() { plugin.UnregisterPlugin(p.Name()) })
	forgetBootRegistries(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunWithOptions(ctx, Options{}) }()
	t.Cleanup(func() { cancel(); <-done })
	awaitStatus(t, "http://"+admin+"/api/admin/setup", http.StatusOK)

	reloadedWith := func(want, why string) {
		t.Helper()
		timeout := time.After(10 * time.Second)
		for {
			select {
			case got := <-p.reloaded:
				if got == want {
					return
				}
			case <-timeout:
				t.Fatal(why)
			}
		}
	}
	reloadedWith("early ", "a save made while this replica started never reached it")

	require.NoError(t, save(ctx, "theirs"))
	require.Eventually(t, func() bool { return p.table.running() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, p.table.Publish(ctx, cluster.Message{Topic: topicSettingsChanged, Origin: "another replica"}))
	reloadedWith("theirs ", "a save another replica announced never reached the plugin")

	call := func(method, path, token, body string) map[string]any {
		req, err := http.NewRequest(method, "http://"+admin+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var out map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		require.Less(t, resp.StatusCode, 300, "%s %s: %v", method, path, out)
		return out
	}
	const account = `"email":"peer@example.com","password":"Settings-Peer-2026!"`
	call(http.MethodPost, "/api/admin/setup", "", `{`+account+`,"setup_token":"`+setupToken+`"}`)
	token, _ := call(http.MethodPost, "/api/admin/auth/login", "", `{`+account+`}`)["token"].(string)
	require.NotEmpty(t, token)
	call(http.MethodPut, "/api/admin/config", token, `{"values":{"settings_peer_ours":"ours"}}`)
	assert.Equal(t, []string{topicSettingsChanged, topicSettingsChanged}, p.table.topics(), "one message from the peer, and one for the save made here")
	reloadedWith("theirs ours", "the save never reached this replica's own plugin")
}
