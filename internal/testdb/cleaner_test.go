package testdb

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/testcontainers/testcontainers-go"
)

// The library reads its settings once, so this fails when they are set too
// late as well as when they are not set.
func TestCleaner_OutlivesTheGapBetweenTwoBinaries(t *testing.T) {
	for _, name := range []string{"RYUK_RECONNECTION_TIMEOUT", "TESTCONTAINERS_RYUK_RECONNECTION_TIMEOUT"} {
		if v := os.Getenv(name); v != "" && v != cleanerWait.String() {
			t.Skipf("the environment names another time: %s=%s", name, v)
		}
	}
	assert.Equal(t, cleanerWait, testcontainers.ReadConfig().Config.RyukReconnectionTimeout)
}

func TestHoldCleaner_KeepsWhatTheEnvironmentNames(t *testing.T) {
	const name, prefixed = "RYUK_RECONNECTION_TIMEOUT", "TESTCONTAINERS_RYUK_RECONNECTION_TIMEOUT"
	cases := []struct {
		about, plain, prefixed, want string
	}{
		{"nothing set", "", "", "1m0s"},
		{"the plain name", "30s", "", "30s"},
		{"the prefixed name", "", "30s", ""},
	}
	for _, c := range cases {
		t.Run(c.about, func(t *testing.T) {
			t.Setenv(name, c.plain)
			t.Setenv(prefixed, c.prefixed)
			holdCleaner()
			assert.Equal(t, c.want, os.Getenv(name))
			assert.Equal(t, c.prefixed, os.Getenv(prefixed))
		})
	}
}
