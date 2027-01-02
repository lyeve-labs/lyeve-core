package plugin_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugin"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest"
)

// diaryPlugin declares the erasure of its table, and exports from it only
// once it has started.
type diaryPlugin struct{ notesPlugin }

func (p *diaryPlugin) SubjectErasures() []compliance.SubjectErasure {
	return []compliance.SubjectErasure{{
		Tables: []string{p.table},
		Erase: func(ctx context.Context, host core.Host, identifier string) (int64, error) {
			tag, err := host.Querier(ctx).Exec(ctx, `DELETE FROM `+p.table+` WHERE subject = $1`, identifier)
			return tag.RowsAffected, err
		},
	}}
}

// An erasure takes the rows of a plugin that no longer starts, and an export
// listed nothing of them and read as complete.
func TestSubjectExports_NameAPluginThatIsNotRunningAndLeftRows(t *testing.T) {
	plugintest.ForEachDialect(t, func(t *testing.T, host core.Host) {
		ctx := core.WithTenantID(context.Background(), "acme")
		q := host.Querier(ctx)
		reset := func() {
			compliance.ResetSubjectErasers()
			compliance.ResetSubjectExporters()
			compliance.SetExportSectionResolver(nil)
		}
		reset()
		t.Cleanup(reset)

		tag := strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
		table, name, subject := "diary_"+tag, "diary-"+tag, uuid.NewString()
		plugin.RegisterPluginWithCaps(name, func() core.Plugin {
			return &diaryPlugin{notesPlugin{name: name, db: host, table: table}}
		}, core.CapDBRead|core.CapDBWrite)
		t.Cleanup(func() { plugin.UnregisterPlugin(name) })

		boot := func(running bool) {
			reset()
			a := plugin.NewActivator(host, nil)
			a.Resolve(startOnly{name: running}, "")
			require.NoError(t, a.Start(ctx))
			a.RegisterSubjectErasures()
			a.RegisterSubjectExporters()
		}
		gaps := func() []compliance.ExportError {
			t.Helper()
			one, err := compliance.RunSubjectExport(ctx, subject)
			require.NoError(t, err)
			all, err := compliance.RunSubjectExportAcrossTenants(ctx, subject, []string{"acme", "globex"}, nil)
			require.NoError(t, err)
			chosen, err := compliance.RunSubjectExportSections(ctx, subject, nil)
			require.NoError(t, err)
			assert.Equal(t, one.Errors, all.Errors, "a sweep says it once")
			assert.Equal(t, one.Errors, chosen.Errors)
			for _, res := range []*compliance.SubjectExportResult{one, all, chosen.SubjectExportResult} {
				assert.Equal(t, len(res.Errors) > 0, res.Incomplete)
			}
			return one.Errors
		}

		boot(false)
		assert.Empty(t, gaps(), "the plugin never ran here")

		_, err := q.Exec(ctx, `CREATE TABLE `+table+` (owner_name VARCHAR(20) NOT NULL, subject VARCHAR(64) NOT NULL, tenant_id VARCHAR(64) NOT NULL, note VARCHAR(64) NOT NULL)`)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = q.Exec(context.Background(), `DROP TABLE `+table) })
		assert.Empty(t, gaps(), "the plugin left no row")

		_, err = q.Exec(ctx, `INSERT INTO `+table+` (owner_name, subject, tenant_id, note) VALUES ('plugin', $1, 'acme', 'left')`, subject)
		require.NoError(t, err)
		found := gaps()
		require.Len(t, found, 1)
		assert.Equal(t, name, found[0].Section)

		boot(true)
		assert.Empty(t, gaps(), "a running plugin's exporter lists the row")

		boot(false)
		rows, err := compliance.RunSubjectErasure(ctx, subject)
		require.NoError(t, err)
		assert.Equal(t, int64(1), rows, "the erasure reaches what the export named")
		assert.Empty(t, gaps())
	})
}
