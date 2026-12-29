package core

import (
	"context"

	"github.com/google/uuid"
)

// contentWriterKey holds, on the context of a content write, the name of the
// plugin whose scoped host made it. Only this package sets it, and only from
// the name a plugin was registered under, so no plugin can claim another's.
type contentWriterKey struct{}

// ContentWriterPlugin answers the name of the plugin whose scoped host made
// the content write ctx carries: through the writer ContentEntryWriter
// returns, or through UpdateContentAs. A rule that reserves a change to one
// plugin reads it. A write no plugin made, such as an edit in the console,
// answers false. So does a hook subscriber's context, because the hook
// registry clears the name before it calls one, and a subscriber never
// writes under the name of the plugin whose write it heard.
func ContentWriterPlugin(ctx context.Context) (string, bool) {
	name, _ := ctx.Value(contentWriterKey{}).(string)
	return name, name != ""
}

// WithoutContentWriterPlugin answers ctx with no writer name, for a caller
// that hands the context on to code the writer did not choose to call, as
// the hook registry does with its subscribers. It only ever removes a name.
func WithoutContentWriterPlugin(ctx context.Context) context.Context {
	if _, ok := ContentWriterPlugin(ctx); !ok {
		return ctx
	}
	return context.WithValue(ctx, contentWriterKey{}, "")
}

// markContentWriter names plugin as the writer on ctx. A scoped host that
// wraps another names its plugin first and the inner one names its own
// after, so the name a rule reads is the one next to the engine, as with
// the plugin an event names.
func markContentWriter(ctx context.Context, plugin string) context.Context {
	return context.WithValue(ctx, contentWriterKey{}, plugin)
}

// markEntryWriter wraps w so every call names plugin on its context. The
// wrapper keeps exactly the optional interfaces w has, because a consumer
// decides by type assertion whether to batch, guard a delete, read a
// revision or list versions, and a store without one must still read as
// without it.
func markEntryWriter(w ContentEntryWriter, plugin string) ContentEntryWriter {
	m := markedWriter{w, plugin}
	b, isB := w.(ContentEntryBatchWriter)
	d, isD := w.(ContentEntryRevisionDeleter)
	r, isR := w.(ContentEntryReader)
	v, isV := w.(ContentEntryVersionLister)
	mb, md, mr, mv := markedBatch{b, plugin}, markedDeleteAt{d, plugin}, markedReader{r, plugin}, markedVersions{v, plugin}
	switch [4]bool{isB, isD, isR, isV} {
	case [4]bool{true, true, true, true}:
		return struct {
			markedWriter
			markedBatch
			markedDeleteAt
			markedReader
			markedVersions
		}{m, mb, md, mr, mv}
	case [4]bool{true, true, true, false}:
		return struct {
			markedWriter
			markedBatch
			markedDeleteAt
			markedReader
		}{m, mb, md, mr}
	case [4]bool{true, true, false, true}:
		return struct {
			markedWriter
			markedBatch
			markedDeleteAt
			markedVersions
		}{m, mb, md, mv}
	case [4]bool{true, true, false, false}:
		return struct {
			markedWriter
			markedBatch
			markedDeleteAt
		}{m, mb, md}
	case [4]bool{true, false, true, true}:
		return struct {
			markedWriter
			markedBatch
			markedReader
			markedVersions
		}{m, mb, mr, mv}
	case [4]bool{true, false, true, false}:
		return struct {
			markedWriter
			markedBatch
			markedReader
		}{m, mb, mr}
	case [4]bool{true, false, false, true}:
		return struct {
			markedWriter
			markedBatch
			markedVersions
		}{m, mb, mv}
	case [4]bool{true, false, false, false}:
		return struct {
			markedWriter
			markedBatch
		}{m, mb}
	case [4]bool{false, true, true, true}:
		return struct {
			markedWriter
			markedDeleteAt
			markedReader
			markedVersions
		}{m, md, mr, mv}
	case [4]bool{false, true, true, false}:
		return struct {
			markedWriter
			markedDeleteAt
			markedReader
		}{m, md, mr}
	case [4]bool{false, true, false, true}:
		return struct {
			markedWriter
			markedDeleteAt
			markedVersions
		}{m, md, mv}
	case [4]bool{false, true, false, false}:
		return struct {
			markedWriter
			markedDeleteAt
		}{m, md}
	case [4]bool{false, false, true, true}:
		return struct {
			markedWriter
			markedReader
			markedVersions
		}{m, mr, mv}
	case [4]bool{false, false, true, false}:
		return struct {
			markedWriter
			markedReader
		}{m, mr}
	case [4]bool{false, false, false, true}:
		return struct {
			markedWriter
			markedVersions
		}{m, mv}
	default:
		return m
	}
}

type markedWriter struct {
	inner  ContentEntryWriter
	plugin string
}

func (m markedWriter) SaveContentEntry(ctx context.Context, in ContentEntryInput) (ContentEntrySaved, error) {
	return m.inner.SaveContentEntry(markContentWriter(ctx, m.plugin), in)
}

func (m markedWriter) DeleteContentEntry(ctx context.Context, id uuid.UUID) error {
	return m.inner.DeleteContentEntry(markContentWriter(ctx, m.plugin), id)
}

type markedBatch struct {
	inner  ContentEntryBatchWriter
	plugin string
}

func (m markedBatch) SaveContentEntries(ctx context.Context, in []ContentEntryInput) []ContentEntryResult {
	return m.inner.SaveContentEntries(markContentWriter(ctx, m.plugin), in)
}

type markedDeleteAt struct {
	inner  ContentEntryRevisionDeleter
	plugin string
}

func (m markedDeleteAt) DeleteContentEntryAt(ctx context.Context, id uuid.UUID, revision int) error {
	return m.inner.DeleteContentEntryAt(markContentWriter(ctx, m.plugin), id, revision)
}

type markedReader struct {
	inner  ContentEntryReader
	plugin string
}

func (m markedReader) ContentEntry(ctx context.Context, id uuid.UUID) (ContentEntry, error) {
	return m.inner.ContentEntry(markContentWriter(ctx, m.plugin), id)
}

func (m markedReader) ContentEntryRevision(ctx context.Context, id uuid.UUID, revision int) (ContentEntry, error) {
	return m.inner.ContentEntryRevision(markContentWriter(ctx, m.plugin), id, revision)
}

type markedVersions struct {
	inner  ContentEntryVersionLister
	plugin string
}

func (m markedVersions) ContentEntryVersions(ctx context.Context, id uuid.UUID, q ContentEntryVersionQuery) (ContentEntryVersionPage, error) {
	return m.inner.ContentEntryVersions(markContentWriter(ctx, m.plugin), id, q)
}
