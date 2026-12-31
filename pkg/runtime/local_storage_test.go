package runtime

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/config"
	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/core/enginehost"
)

func TestWireLocalStorage(t *testing.T) {
	wire := func(path string) (core.Storage, string) {
		var log bytes.Buffer
		cfg := &config.Config{StorageLocalPath: path}
		host := enginehost.NewHost(db.NoDatabase(), nil, cfg, hooks.NewRegistry(), "test")
		wireLocalStorage(host, cfg, slog.New(slog.NewTextHandler(&log, nil)))
		return host.(core.StorageProvider).Storage(), log.String()
	}

	t.Run("a directory it can create", func(t *testing.T) {
		s, log := wire(filepath.Join(t.TempDir(), "media"))
		assert.NotNil(t, s)
		assert.Empty(t, log)
	})

	// A plugin compares Storage() with nil, so a nil *Local in the interface
	// passes that check and panics on the first read.
	t.Run("a directory it cannot create", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		path := filepath.Join(file, "media")

		s, log := wire(path)
		assert.True(t, s == nil, "the host holds %#v", s)
		assert.Equal(t, 1, bytes.Count([]byte(log), []byte("\n")), log)
		assert.Contains(t, log, "path="+path)
	})
}
