package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/lyeve-labs/lyeve-core/internal/db"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

const (
	// maxVersionReads is how many reads of session versions run at once. With
	// two, a request that just missed one read seldom waits for all of it.
	maxVersionReads = 2
	// maxVersionBatch is how many accounts one read asks for.
	maxVersionBatch = 512
	// versionReadLimit ends a read the database never answers, so a stuck one
	// cannot keep the next from starting. By then every request that joined it
	// has reached its own bound.
	versionReadLimit = db.AcquireWaitLimit + time.Second
)

// tokenVersionsStore reads the token version of several accounts at once. It
// leaves out an account that does not exist, and may leave out one it could not
// read without waiting for a lock.
type tokenVersionsStore interface {
	tokenVersionStore
	GetTokenVersions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]int, error)
}

// sessionVersions answers the session check of every authenticated request, and
// shares one read among the requests that ask at the same time.
//
// The check runs before the handler takes the request's own connection, so with
// a connection for each check a request on a busy pool waited its turn twice.
// Here the checks that wait need one connection between them, however many
// there are.
//
// A request only ever joins a read that has not started. So the version it gets
// was read after it asked, as with a read of its own, and a session ended
// before the request is refused.
//
// A request that already holds its tenant connection reads on that. Waiting for
// a shared read, which needs the pool, while keeping a connection from it is how
// requests end up waiting on each other.
//
// Each request waits for its read on the terms it would wait for a connection:
// for its own bound, and seen by the load shedder.
type sessionVersions struct {
	store     tokenVersionsStore
	pool      interface{ Stats() sql.DBStats }
	readLimit time.Duration

	mu      sync.Mutex
	next    *versionBatch // collects accounts until a read takes it, or nil
	reading int
}

// versionBatch is one read. Its answer is set before done closes.
type versionBatch struct {
	ids      map[uuid.UUID]struct{}
	done     chan struct{}
	versions map[uuid.UUID]int
	err      error
}

func newSessionVersions(s tokenVersionsStore, pool interface{ Stats() sql.DBStats }) *sessionVersions {
	return &sessionVersions{store: s, pool: pool, readLimit: versionReadLimit}
}

// GetTokenVersion returns the account's current token version, read after the
// call began, or domain.ErrNotFound.
func (v *sessionVersions) GetTokenVersion(ctx context.Context, id uuid.UUID) (int, error) {
	if db.TenantConn(ctx) != nil {
		return v.store.GetTokenVersion(ctx, id)
	}
	versions, err := db.AwaitPool(ctx, v.pool, func(ctx context.Context) (map[uuid.UUID]int, error) {
		batch := v.join(id)
		select {
		case <-batch.done:
			return batch.versions, batch.err
		case <-ctx.Done():
			return nil, fmt.Errorf("get token version: %w", context.Cause(ctx))
		}
	})
	if err != nil {
		return 0, err
	}
	if version, ok := versions[id]; ok {
		return version, nil
	}
	// The account is gone, or a lock was in the way. Its own read tells which, and
	// keeps nobody else waiting.
	return v.store.GetTokenVersion(ctx, id)
}

// join adds id to the read that starts next, and starts it when fewer than
// maxVersionReads are running.
func (v *sessionVersions) join(id uuid.UUID) *versionBatch {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.next == nil {
		v.next = &versionBatch{ids: make(map[uuid.UUID]struct{}, 1), done: make(chan struct{})}
	}
	batch := v.next
	batch.ids[id] = struct{}{}
	if v.reading < maxVersionReads {
		v.start()
	}
	return batch
}

// start hands the collected batch to a read of its own. v.mu is held.
func (v *sessionVersions) start() {
	batch := v.next
	v.next = nil
	v.reading++
	engine.GoSafe("session-versions", func() { v.run(batch) })
}

// run reads batch, answers everyone who joined it, and starts the read that
// collected meanwhile.
func (v *sessionVersions) run(batch *versionBatch) {
	// Set first, so a read that panics is answered as a failed one.
	batch.err = errVersionRead
	defer func() {
		close(batch.done)
		v.mu.Lock()
		defer v.mu.Unlock()
		v.reading--
		if v.next != nil {
			v.start()
		}
	}()
	// The read belongs to no one request: it carries none of their values and
	// goes on when one of them leaves.
	ctx, cancel := context.WithTimeout(context.Background(), v.readLimit)
	defer cancel()
	batch.versions, batch.err = v.read(ctx, slices.Collect(maps.Keys(batch.ids)))
}

var errVersionRead = errors.New("get token versions: the read did not finish")

func (v *sessionVersions) read(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	versions := make(map[uuid.UUID]int, len(ids))
	for part := range slices.Chunk(ids, maxVersionBatch) {
		got, err := v.store.GetTokenVersions(ctx, part)
		if err != nil {
			return nil, err
		}
		maps.Copy(versions, got)
	}
	return versions, nil
}
