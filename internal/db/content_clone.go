package db

import "github.com/lyeve-labs/lyeve-core/internal/domain"

// Content read caches store what the database returned, and every caller gets
// its own copy of it.
//
// The read paths hand callers a *domain.Content whose Data map is decorated
// afterwards: PopulateWithConfigBatch writes the resolved relation into
// Data[field], the API layer replaces Data with a masked copy, and the
// after-response hook is handed the map to do as it likes with. If the cache
// stored and returned the same object, two concurrent requests for the same
// page would share one map. One request writing a populated relation into it
// while another marshals it for its ETag ends the process with
//
//	fatal error: concurrent map iteration and map write
//
// which is not a panic and cannot be recovered.
//
// Copying at the cache boundary rather than adding populate to the cache key
// is deliberate. A key that carried populate would still leave two concurrent
// identical populate requests mutating one shared map. A shared object would
// also let whichever request missed the cache first decide whether every later
// reader sees populated relations or not. A cache of raw rows has no such
// ambiguity.
//
// The cost is one copy per read of a cached row. These are single content
// documents, and the copy is a map walk rather than a re-serialization.

// cloneContent returns a copy of c that shares no mutable state with it.
// The scalar fields are copied by value. Only Data needs deep work.
func cloneContent(c *domain.Content) *domain.Content {
	if c == nil {
		return nil
	}
	out := *c
	out.Data = domain.CloneJSONMap(c.Data)
	return &out
}

// cloneContents copies a page of rows. A nil slice stays nil, because callers
// distinguish "no cache entry" from "an entry holding no rows".
func cloneContents(in []*domain.Content) []*domain.Content {
	if in == nil {
		return nil
	}
	out := make([]*domain.Content, len(in))
	for i, c := range in {
		out[i] = cloneContent(c)
	}
	return out
}

// PageBytes estimates the memory a cached page holds: each row's fixed
// fields and pointer, and its data walked the way cloneContents copies it.
// The list cache counts its bound in these bytes.
func PageBytes(page []*domain.Content) int64 {
	n := int64(24)
	for _, c := range page {
		n += 128 + int64(len(c.SchemaName)+len(c.ResolvedLocale)) + valueBytes(c.Data)
	}
	return n
}

// valueBytes estimates a decoded JSON value: a string or a key by its length
// and header, a container by its elements and header, anything else as one
// word pair.
func valueBytes(v any) int64 {
	switch v := v.(type) {
	case string:
		return 16 + int64(len(v))
	case []byte:
		return 24 + int64(len(v))
	case map[string]any:
		n := int64(48)
		for k, e := range v {
			n += 16 + int64(len(k)) + valueBytes(e)
		}
		return n
	case []any:
		n := int64(24)
		for _, e := range v {
			n += valueBytes(e)
		}
		return n
	case []string:
		n := int64(24)
		for _, e := range v {
			n += 16 + int64(len(e))
		}
		return n
	default:
		return 16
	}
}
