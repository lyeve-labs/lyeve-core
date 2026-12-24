package core

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markRecorder is a store with every optional interface a writer may have,
// and it records the writer name each call's context carried.
type markRecorder struct {
	seen map[string]string
}

func (f *markRecorder) note(ctx context.Context, op string) {
	name, ok := ContentWriterPlugin(ctx)
	if !ok {
		name = "<none>"
	}
	f.seen[op] = name
}

func (f *markRecorder) SaveContentEntry(ctx context.Context, _ ContentEntryInput) (ContentEntrySaved, error) {
	f.note(ctx, "save")
	return ContentEntrySaved{}, nil
}

func (f *markRecorder) DeleteContentEntry(ctx context.Context, _ uuid.UUID) error {
	f.note(ctx, "delete")
	return nil
}

func (f *markRecorder) SaveContentEntries(ctx context.Context, in []ContentEntryInput) []ContentEntryResult {
	f.note(ctx, "batch")
	return make([]ContentEntryResult, len(in))
}

func (f *markRecorder) DeleteContentEntryAt(ctx context.Context, _ uuid.UUID, _ int) error {
	f.note(ctx, "delete at")
	return nil
}

func (f *markRecorder) ContentEntry(ctx context.Context, _ uuid.UUID) (ContentEntry, error) {
	f.note(ctx, "read")
	return ContentEntry{}, nil
}

func (f *markRecorder) ContentEntryRevision(ctx context.Context, _ uuid.UUID, _ int) (ContentEntry, error) {
	f.note(ctx, "read revision")
	return ContentEntry{}, nil
}

func (f *markRecorder) ContentEntryVersions(ctx context.Context, _ uuid.UUID, _ ContentEntryVersionQuery) (ContentEntryVersionPage, error) {
	f.note(ctx, "versions")
	return ContentEntryVersionPage{}, nil
}

// Every call through the writer a plugin's scoped host hands out names that
// plugin, whatever the context it started from claimed.
func TestScopedHost_ContentEntryWriter_MarksPluginName(t *testing.T) {
	inner := &entryWriterHost{stubHost: &stubHost{}}
	owner := NewScopedHost(inner, "content", CapAll)
	review := NewScopedHost(inner, "review", CapRoutes)
	rec := &markRecorder{seen: map[string]string{}}
	require.NoError(t, owner.RegisterContentEntryWriter(rec))

	w := review.ContentEntryWriter()
	require.NotNil(t, w)
	ctx := markContentWriter(WithTenantID(context.Background(), "acme"), "forms")
	id := uuid.New()
	_, err := w.SaveContentEntry(ctx, ContentEntryInput{Schema: "posts"})
	require.NoError(t, err)
	require.NoError(t, w.DeleteContentEntry(ctx, id))
	w.(ContentEntryBatchWriter).SaveContentEntries(ctx, []ContentEntryInput{{Schema: "posts"}})
	require.NoError(t, w.(ContentEntryRevisionDeleter).DeleteContentEntryAt(ctx, id, 1))
	_, err = w.(ContentEntryReader).ContentEntry(ctx, id)
	require.NoError(t, err)
	_, err = w.(ContentEntryReader).ContentEntryRevision(ctx, id, 1)
	require.NoError(t, err)
	_, err = w.(ContentEntryVersionLister).ContentEntryVersions(ctx, id, ContentEntryVersionQuery{Limit: 1})
	require.NoError(t, err)

	for _, op := range []string{"save", "delete", "batch", "delete at", "read", "read revision", "versions"} {
		assert.Equal(t, "review", rec.seen[op], op)
	}
}

// The wrapper keeps exactly the optional interfaces the registered writer
// has, so a consumer still tells a store that reads from one that does not.
func TestScopedHost_ContentEntryWriter_KeepsOptionalInterfaces(t *testing.T) {
	cases := []struct {
		name                             string
		writer                           ContentEntryWriter
		batch, deleteAt, reads, versions bool
	}{
		{"every interface", &markRecorder{seen: map[string]string{}}, true, true, true, true},
		{"writer only", &fakeEntryWriter{}, false, false, false, false},
		{"writer and reader", &fakeEntryStore{}, false, false, true, false},
		{"reader and versions", &fakeVersionStore{}, false, false, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inner := &entryWriterHost{stubHost: &stubHost{}}
			owner := NewScopedHost(inner, "content", CapAll)
			require.NoError(t, owner.RegisterContentEntryWriter(tc.writer))
			w := NewScopedHost(inner, "review", CapRoutes).ContentEntryWriter()
			require.NotNil(t, w)

			_, batch := w.(ContentEntryBatchWriter)
			_, deleteAt := w.(ContentEntryRevisionDeleter)
			_, reads := w.(ContentEntryReader)
			_, versions := w.(ContentEntryVersionLister)
			assert.Equal(t, tc.batch, batch, "ContentEntryBatchWriter")
			assert.Equal(t, tc.deleteAt, deleteAt, "ContentEntryRevisionDeleter")
			assert.Equal(t, tc.reads, reads, "ContentEntryReader")
			assert.Equal(t, tc.versions, versions, "ContentEntryVersionLister")
		})
	}
}

// editorHost is a stubHost whose update on a plugin's behalf records the
// writer name the context carried.
type editorHost struct {
	*stubHost
	seen []string
}

func (h *editorHost) UpdateContentAs(ctx context.Context, _, _ string, _ uuid.UUID, _ map[string]any) error {
	name, _ := ContentWriterPlugin(ctx)
	h.seen = append(h.seen, name)
	return nil
}

func (h *editorHost) DeleteContentAs(context.Context, string, string, uuid.UUID) error { return nil }

// An update through a plugin's scoped host names that plugin, whatever name
// the caller passes.
func TestScopedHost_UpdateContentAs_MarksPluginName(t *testing.T) {
	inner := &editorHost{stubHost: &stubHost{}}
	sh := NewScopedHost(inner, "review", CapAll)
	ctx := WithTenantID(context.Background(), "acme")

	require.NoError(t, sh.UpdateContentAs(ctx, "content", "posts", uuid.New(), map[string]any{"state": "approved"}))
	require.NoError(t, sh.UpdateContent(ctx, "posts", uuid.New(), map[string]any{"state": "approved"}))
	assert.Equal(t, []string{"review", "review"}, inner.seen)
}

// conditionalHost is an editorHost that also compares updated_at.
type conditionalHost struct {
	*editorHost
	plugin string
	at     time.Time
}

func (h *conditionalHost) UpdateContentAtAs(ctx context.Context, plugin, _ string, _ uuid.UUID, _ map[string]any, updatedAt time.Time) error {
	h.plugin, h.at = plugin, updatedAt
	return h.UpdateContentAs(ctx, "", "", uuid.Nil, nil)
}

// A conditional update through a plugin's scoped host names that plugin and
// carries the updated_at on. A host that cannot compare it writes nothing,
// because a plain update in its place would overwrite the edit it raced.
func TestScopedHost_UpdateContentAt_NeverWritesWithoutTheComparison(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 123456700, time.UTC)
	ctx := WithTenantID(context.Background(), "acme")
	inner := &conditionalHost{editorHost: &editorHost{stubHost: &stubHost{}}}
	sh := NewScopedHost(NewScopedHost(inner, "review", CapAll), "forms", CapAll)
	require.NoError(t, sh.UpdateContentAt(ctx, "posts", uuid.New(), map[string]any{"state": "approved"}, at))
	assert.Equal(t, []string{"review"}, inner.seen)
	assert.Equal(t, "review", inner.plugin)
	assert.Equal(t, at, inner.at)

	plain := &editorHost{stubHost: &stubHost{}}
	require.Error(t, NewScopedHost(plain, "review", CapAll).UpdateContentAt(ctx, "posts", uuid.New(), nil, at))
	assert.Empty(t, plain.seen)
}

// A context no scoped writer touched names no plugin, and clearing a named
// one leaves none.
func TestContentWriterPlugin_NoneWithoutScopedWriter(t *testing.T) {
	_, ok := ContentWriterPlugin(context.Background())
	assert.False(t, ok)
	_, ok = ContentWriterPlugin(WithTenantID(context.Background(), "acme"))
	assert.False(t, ok)

	marked := markContentWriter(context.Background(), "review")
	name, ok := ContentWriterPlugin(marked)
	require.True(t, ok)
	assert.Equal(t, "review", name)
	_, ok = ContentWriterPlugin(WithoutContentWriterPlugin(marked))
	assert.False(t, ok)
}
