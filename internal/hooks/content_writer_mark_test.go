package hooks_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/lyeve-labs/lyeve-core/internal/hooks"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/plugintest/mockhost"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// announcingWriter is a store that announces every save on the registry with
// the context the save was made under, as the content store does.
type announcingWriter struct {
	reg      *hooks.Registry
	writerAs string
}

func (w *announcingWriter) SaveContentEntry(ctx context.Context, in core.ContentEntryInput) (core.ContentEntrySaved, error) {
	w.writerAs, _ = core.ContentWriterPlugin(ctx)
	err := w.reg.Publish(ctx, core.Event{Type: core.AfterUpdate, Schema: in.Schema, Source: "content"})
	return core.ContentEntrySaved{}, err
}

func (w *announcingWriter) DeleteContentEntry(context.Context, uuid.UUID) error { return nil }

type entryWriterHost struct {
	core.Host
	w core.ContentEntryWriter
}

func (h entryWriterHost) ContentEntryWriter() core.ContentEntryWriter { return h.w }

// A subscriber hears a plugin's write with no writer name on its context, so
// it cannot write under the name of the plugin whose write it heard.
func TestRegistry_SubscriberContextNamesNoContentWriter(t *testing.T) {
	reg := hooks.NewRegistry()
	writer := &announcingWriter{reg: reg}
	host := core.NewScopedHost(entryWriterHost{Host: mockhost.New(t).Host(), w: writer}, "review", core.CapAll)

	heard, named := "", true
	reg.RegisterDynamic("*", hooks.AfterUpdate, func(ctx context.Context, _ hooks.Event) error {
		heard, named = core.ContentWriterPlugin(ctx)
		return nil
	})

	_, err := host.ContentEntryWriter().SaveContentEntry(core.WithTenantID(context.Background(), "acme"), core.ContentEntryInput{Schema: "posts"})
	require.NoError(t, err)
	assert.Equal(t, "review", writer.writerAs, "the store sees the writing plugin")
	assert.False(t, named, "the subscriber must not inherit the writer name %q", heard)
}
