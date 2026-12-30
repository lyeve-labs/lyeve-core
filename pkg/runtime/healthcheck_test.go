package runtime

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
)

// healthListener serves /healthz the way the Content API does, and returns
// the address it listens on.
func healthListener(t *testing.T, useTLS bool) string {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewUnstartedServer(h)
	if useTLS {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// probeWith points the healthcheck at a configuration file and clears the
// variables that would outrank it.
func probeWith(t *testing.T, yaml string) {
	t.Helper()
	prev := config.ActiveResolver()
	t.Cleanup(func() { config.SetActiveResolver(prev) })
	for _, key := range []string{"API_LISTEN_ADDR", "TLS_CERT_FILE"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	file := filepath.Join(t.TempDir(), "lyeve.yaml")
	require.NoError(t, os.WriteFile(file, []byte(yaml), 0o600))
	t.Setenv(config.ConfigPathEnv, file)
}

// An install that sets its listener only in lyeve.yaml is probed where it
// serves, and over TLS when the file names a certificate.
func TestHealthcheck_ProbesTheListenerTheConfigurationFileDescribes(t *testing.T) {
	t.Run("address", func(t *testing.T) {
		probeWith(t, "api:\n  listen_addr: "+healthListener(t, false)+"\n")
		// The engine does not read PORT, so a platform that sets it for its
		// own use must not move the probe.
		t.Setenv("PORT", "1")
		assert.True(t, healthy())
	})
	t.Run("address and TLS", func(t *testing.T) {
		probeWith(t, "api:\n  listen_addr: "+healthListener(t, true)+"\ntls:\n  cert_file: /etc/lyeve/tls.crt\n")
		assert.True(t, healthy())
	})
	t.Run("nothing listens there", func(t *testing.T) {
		probeWith(t, "api:\n  listen_addr: 127.0.0.1:1\n")
		assert.False(t, healthy())
	})
}

func TestHealthcheck_TheEnvironmentOutranksTheFile(t *testing.T) {
	probeWith(t, "api:\n  listen_addr: 127.0.0.1:1\n")
	t.Setenv("API_LISTEN_ADDR", healthListener(t, false))
	assert.True(t, healthy())
}

// A certificate stored through the console is in the database, which the probe
// does not open.
func TestHealthcheck_FollowsATLSListenerNoLayerDescribes(t *testing.T) {
	probeWith(t, "api:\n  listen_addr: "+healthListener(t, true)+"\n")
	assert.True(t, healthy())
}

// The engine keeps serving on what it read when it started, so a file broken
// afterwards must not mark it unhealthy.
func TestHealthcheck_AFileThatNoLongerLoadsLeavesTheEnvironment(t *testing.T) {
	probeWith(t, "api: [\n")
	t.Setenv("API_LISTEN_ADDR", healthListener(t, false))
	assert.True(t, healthy())
}

func TestHealthcheckTarget_ReachesAWildcardAddressOverLoopback(t *testing.T) {
	for addr, want := range map[string]string{
		"0.0.0.0:3002":  "http://127.0.0.1:3002/healthz",
		":8080":         "http://127.0.0.1:8080/healthz",
		"[::]:3002":     "http://127.0.0.1:3002/healthz",
		"10.0.0.5:3002": "http://10.0.0.5:3002/healthz",
	} {
		url, _, err := healthcheckTarget(addr, false)
		require.NoError(t, err)
		assert.Equal(t, want, url)
	}
	_, _, err := healthcheckTarget("3002", false)
	assert.Error(t, err)
}

// A TLS listener answers a plain request with 400, so the probe has to speak
// TLS when the listener does, or the container never turns healthy.
func TestProbeStatus_APlainProbeOfATLSListenerIsNotHealthy(t *testing.T) {
	addr := healthListener(t, true)
	assert.Equal(t, http.StatusOK, probeStatus(addr, true))
	assert.Equal(t, http.StatusBadRequest, probeStatus(addr, false))
}
