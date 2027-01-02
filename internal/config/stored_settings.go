package config

import (
	"reflect"
	"sort"
	"strings"
)

// Settings the engine reads at boot and their stored values.
//
// Load runs before the database is open, so it cannot see a value the admin
// layer holds. Once that layer is installed, boot reads the settings again and
// a stored value takes effect at that start. Without this second read, a value
// saved in the console for the token lifetime or the body limits would be
// accepted and never used.

// bootFields are the settings the engine acts on before the stored layer can be
// read, each with the keys it is read from: reaching and sizing the database,
// decrypting what it holds, the listeners, telemetry, storage, the license and
// the resource limits. They keep the values Load read, because the engine is
// already running on them, and the resolver never answers one of their keys
// from the stored layer. PoolSizing has no key here, because its POOL_*
// variables are in envOnlyKeys.
var bootFields = map[string][]string{
	"Mode":                      {"LYEVE_MODE", "LYEVE_SETUP_MODE"},
	"AdminListenAddr":           {"ADMIN_LISTEN_ADDR"},
	"APIListenAddr":             {"API_LISTEN_ADDR"},
	"DatabaseURL":               {"DATABASE_URL"},
	"DatabaseDriver":            {"DATABASE_DRIVER"},
	"DatabaseMaxConns":          {"DATABASE_MAX_CONNECTIONS"},
	"DatabaseMinConns":          {"DB_POOL_MIN_CONNS"},
	"DatabaseHealthCheckPeriod": {"DB_POOL_HEALTH_CHECK_PERIOD"},
	"DatabaseConnMaxLifetime":   {"DB_CONN_MAX_LIFETIME"},
	"DatabaseConnMaxIdleTime":   {"DB_CONN_MAX_IDLE_TIME"},
	"DatabaseReplicaURL":        {"DATABASE_REPLICA_URL"},
	"DatabaseReplicaMaxConns":   {"DATABASE_REPLICA_MAX_CONNS"},
	"PoolSizing":                nil,
	"PoolerMode":                {"CONNECTION_POOLER"},
	"DBWarmupParallelism":       {"DB_WARMUP_PARALLELISM"},
	"MigrationsPath":            {"MIGRATIONS_PATH"},
	"EncryptionKey":             {"ENCRYPTION_KEY"},
	"JWTKeyPath":                {"JWT_KEY_PATH"},
	"InstanceID":                {"INSTANCE_ID"},
	"Environment":               {"APP_ENV"},
	"MultiTenant":               {"MULTI_TENANT"},
	"OTLPEndpoint":              {"OTEL_EXPORTER_OTLP_ENDPOINT"},
	//lyeve:allow-test-seam OpenTelemetry's own variable, named here only so the resolver knows it is read at boot
	"OTLPInsecure":                      {"OTEL_EXPORTER_OTLP_INSECURE"},
	"TracingSamplingRate":               {"TRACING_SAMPLING_RATE"},
	"TracingTenantSamplingRates":        {"TRACING_TENANT_SAMPLING_RATES"},
	"OutboundAllowCGNAT":                {"LYEVE_OUTBOUND_ALLOW_CGNAT"},
	"StorageDriver":                     {"STORAGE_DRIVER"},
	"StorageLocalPath":                  {"STORAGE_LOCAL_PATH"},
	"StorageBaseURL":                    {"STORAGE_BASE_URL"},
	"LicenseKey":                        {"LYEVE_LICENSE_KEY"},
	"LicenseCacheDir":                   {"LYEVE_LICENSE_CACHE_DIR"},
	"LicenseServerURL":                  {"LYEVE_LICENSE_SERVER_URL"},
	"BackpressureEnabled":               {"BACKPRESSURE_ENABLED"},
	"BackpressureMaxInflight":           {"BACKPRESSURE_MAX_INFLIGHT"},
	"BackpressureTenantQuotaPct":        {"BACKPRESSURE_TENANT_QUOTA_PCT"},
	"BackpressurePoolPressureThreshold": {"BACKPRESSURE_POOL_PRESSURE_THRESHOLD"},
	"MemoryLimitBytes":                  {"MEMORY_LIMIT_BYTES"},
	"CPUQuota":                          {"CPU_QUOTA"},
}

// bootKeys are the keys of bootFields.
var bootKeys = func() map[string]bool {
	out := make(map[string]bool, len(bootFields))
	for _, keys := range bootFields {
		for _, key := range keys {
			out[key] = true
		}
	}
	return out
}()

// envOnlyKeys are the settings the engine reads straight from the environment.
// No reader of one asks the resolver for the value it acts on, so a value
// saved for it would do nothing at any start. JWT_ALG is here because the
// signing reads the variable, while Load only checks that a value set for it is
// one the engine knows. API_KEY_PEPPER can come from a plugin that holds
// secrets too, and the three GO keys are read by the Go runtime itself.
var envOnlyKeys = map[string]bool{
	"POOL_MAX_CLIENT_CONN":        true,
	"POOL_DEFAULT_POOL_SIZE":      true,
	"POOL_RESERVE_POOL_SIZE":      true,
	"POOL_TENANT_SIZES":           true,
	"POOL_HEALTH_MAX_LATENCY":     true,
	"POOL_HEALTH_MIN_IDLE":        true,
	"POOL_HEALTH_MAX_UTIL":        true,
	"POOL_EXHAUSTION_THRESHOLD":   true,
	"HEALTH_REDIS_PROBE_REQUIRED": true,
	"HEALTH_DISK_PATH":            true,
	"HEALTH_DISK_MIN_MB":          true,
	"HEALTH_GOROUTINE_MAX":        true,
	"COMPRESS_GZIP_JSON_LEVEL":    true,
	"COMPRESS_BROTLI_JSON_LEVEL":  true,
	"COMPRESS_GZIP_TEXT_LEVEL":    true,
	"COMPRESS_BROTLI_TEXT_LEVEL":  true,
	"JWT_ALG":                     true,
	"CONTROL_STRICT_MODE":         true,
	"LYEVE_GDPR_HOLD_CHECK":       true,
	ConfigPathEnv:                 true,
	OverridableEnvKey:             true,
	"API_KEY_PEPPER":              true,
	"GOMEMLIMIT":                  true,
	"GOGC":                        true,
	"GOMAXPROCS":                  true,

	// A plugin is the only reader of these, and it reads the variable.
	// SYNTHETIC_MONITORING_ALLOWED_TARGETS opens private networks to probes,
	// so a saved value must never reach it.
	"REALTIME_BACKEND":                     true,
	"REALTIME_REDIS_URL":                   true,
	"OAUTH_HEALTH_CHECK_TIMEOUT":           true,
	"SYNTHETIC_MONITORING_HTTP_TIMEOUT":    true,
	"SYNTHETIC_MONITORING_ALLOWED_TARGETS": true,
	"SYNTHETIC_MONITORING_MAX_TREND_RANGE": true,

	// Go's HTTP client looks these up itself.
	"HTTP_PROXY":  true,
	"HTTPS_PROXY": true,
	"NO_PROXY":    true,
}

// readFromEnvOnly reports whether the only reader of a key reads the
// environment. The AWS_ variables are the ones AWS documents for credentials,
// profiles and endpoints, and a plugin looks them up as an AWS SDK does. The PG
// variables are the ones Postgres documents for a client, and the driver takes
// from them whatever DATABASE_URL leaves out. None of them holds an underscore,
// so a plugin's PG_ setting is not one. The OTEL_ variables are read by the
// OpenTelemetry exporters themselves, except the endpoint and the TLS switch,
// which the engine resolves at boot.
func readFromEnvOnly(name string) bool {
	return envOnlyKeys[name] || strings.HasPrefix(name, "AWS_") || strings.HasPrefix(name, "PG") && !strings.Contains(name, "_") ||
		strings.HasPrefix(name, "OTEL_") && !bootKeys[name]
}

// ApplyStoredSettings reads the engine's settings again now that the stored
// layer is installed, and writes into c each one a stored value changed. The
// environment and the configuration file keep the precedence the resolver
// gives them, and the fields in bootFields keep their boot values. It returns
// the names of the fields it changed.
//
// Nothing is read again when no setting read at boot has a stored value. A
// stored value that fails validation leaves c as it was and returns the error,
// so a bad save cannot stop the engine from starting.
//
// Call it once during boot, before anything reads c concurrently.
func ApplyStoredSettings(c *Config) ([]string, error) {
	r := ActiveResolver()
	if !r.storedAtStart() {
		return nil, nil
	}
	// These reads are still part of starting, so the keys keep reporting that
	// a later save waits for the next start.
	r.rereading.Store(true)
	next, err := resolveConfig()
	r.rereading.Store(false)
	if err != nil {
		return nil, err
	}

	cur, upd := reflect.ValueOf(c).Elem(), reflect.ValueOf(next).Elem()
	var changed []string
	for i := 0; i < cur.NumField(); i++ {
		name := cur.Type().Field(i).Name
		if _, boot := bootFields[name]; boot || !cur.Field(i).CanSet() {
			continue
		}
		if reflect.DeepEqual(cur.Field(i).Interface(), upd.Field(i).Interface()) {
			continue
		}
		cur.Field(i).Set(upd.Field(i))
		changed = append(changed, name)
	}
	sort.Strings(changed)
	return changed, nil
}

// storedAtStart reports whether any key read only at start now resolves from
// the admin layer.
func (r *Resolver) storedAtStart() bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	keys := make([]string, 0, len(r.atStart))
	for k := range r.atStart {
		keys = append(keys, k)
	}
	r.mu.RUnlock()
	for _, k := range keys {
		if r.Resolve(k).From == SourceAdmin {
			return true
		}
	}
	return false
}
