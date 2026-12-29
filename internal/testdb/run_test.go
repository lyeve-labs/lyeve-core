package testdb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A container names the repository and the branch whose test started it.
func TestContainerName_NamesTheCheckout(t *testing.T) {
	cases := []struct {
		name, folder, head, want string
	}{
		{"a branch", "example-plugin", "ref: refs/heads/fix/ABC-123-tenant-slug\n", "example-plugin-abc-123-tenant-slug-postgres-7f3a2c01"},
		{"a branch with no slash", "example-plugin", "ref: refs/heads/dev\n", "example-plugin-dev-postgres-7f3a2c01"},
		{"a branch past the bound", "example-plugin", "ref: refs/heads/feat/a-branch-name-that-is-cut-at-forty-letters-in-all\n", "example-plugin-a-branch-name-that-is-cut-at-forty-lette-postgres-7f3a2c01"},
		{"characters Docker refuses", ".Example Plugin", "ref: refs/heads/fix/a/b+c\n", "example-plugin-a-b-c-postgres-7f3a2c01"},
		{"a folder with no letter Docker takes", "データ", "ref: refs/heads/dev\n", "testdb-dev-postgres-7f3a2c01"},
		{"a detached HEAD", "example-plugin", "0ffe75a1c2d3e4f5061728394a5b6c7d8e9f0a1b\n", "example-plugin-postgres-7f3a2c01"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), c.folder)
			pkg := filepath.Join(root, "plugin", "store")
			require.NoError(t, os.MkdirAll(pkg, 0o750))
			require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte(c.head), 0o600))
			assert.Equal(t, c.want, containerName(pkg, "postgres", "7f3a2c01"))
		})
	}
	t.Run("outside a repository", func(t *testing.T) {
		assert.Equal(t, "testdb-postgres-7f3a2c01", containerName(t.TempDir(), "postgres", "7f3a2c01"))
	})
}

func TestRunID_IsNotRepeated(t *testing.T) {
	assert.Regexp(t, "^[0-9a-f]{8}$", runID)
	assert.NotEqual(t, newRunID(), newRunID())
}
