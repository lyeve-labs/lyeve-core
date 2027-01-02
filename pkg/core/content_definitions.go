package core

import (
	"context"
	"slices"
	"sync"
)

// contentDefinitions holds the registered sources. A registration or a
// removal replaces the slice rather than editing it, so a reader may keep the
// slice it was handed after the lock is released.
var contentDefinitions = struct {
	mu      sync.RWMutex
	sources []*SchemaSource
}{}

// RegisterContentDefinitions adds a registry of content types that
// AuthorizeContent reads. Its callers hand it no definition, and access rules
// that know nothing of rows cannot vouch for a type whose rows are private.
// The runtime registers the engine's own registry before any plugin starts.
//
// A source only ever closes a type. One registered source that says a type
// has owners is enough, whatever another says of it, so a plugin that
// registers one opens nothing. remove takes this source out again.
func RegisterContentDefinitions(src SchemaSource) (remove func()) {
	entry := &src
	contentDefinitions.mu.Lock()
	defer contentDefinitions.mu.Unlock()
	contentDefinitions.sources = append(slices.Clone(contentDefinitions.sources), entry)
	return func() {
		contentDefinitions.mu.Lock()
		defer contentDefinitions.mu.Unlock()
		contentDefinitions.sources = slices.DeleteFunc(slices.Clone(contentDefinitions.sources),
			func(have *SchemaSource) bool { return have == entry })
	}
}

// typeKeepsPrivateRows reports whether a registered source says schema, in
// the tenant on ctx, keeps an owner or an organization on each row. A process that runs no engine
// has no source and no content type, so it answers false.
func typeKeepsPrivateRows(ctx context.Context, schema string) (bool, error) {
	contentDefinitions.mu.RLock()
	sources := contentDefinitions.sources
	contentDefinitions.mu.RUnlock()
	for _, src := range sources {
		sc, err := (*src).GetByName(ctx, schema)
		switch {
		case unknownType(err):
		case err != nil:
			return false, err
		case sc != nil && sc.KeepsPrivateRows():
			return true, nil
		}
	}
	return false, nil
}
