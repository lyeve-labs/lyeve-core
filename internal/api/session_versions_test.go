package api

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/domain"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/engine"
)

// gatedVersions is an account store whose reads take their answer when they
// start and return it when the test lets them.
type gatedVersions struct {
	started chan []uuid.UUID
	finish  chan error

	mu       sync.Mutex
	versions map[uuid.UUID]int
	locked   map[uuid.UUID]int // left out of a shared read
}

func newGatedVersions() *gatedVersions {
	return &gatedVersions{started: make(chan []uuid.UUID, 64), finish: make(chan error), versions: map[uuid.UUID]int{}}
}

func (g *gatedVersions) set(id uuid.UUID, version int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.versions[id] = version
}

func (g *gatedVersions) GetTokenVersions(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	g.mu.Lock()
	got := map[uuid.UUID]int{}
	for _, id := range ids {
		if v, ok := g.versions[id]; ok {
			got[id] = v
		}
	}
	g.mu.Unlock()
	g.started <- ids
	select {
	case err := <-g.finish:
		if err != nil {
			return nil, err
		}
		return got, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// GetTokenVersion is the read of one account that the shared one left out.
func (g *gatedVersions) GetTokenVersion(_ context.Context, id uuid.UUID) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if v, ok := g.locked[id]; ok {
		return v, nil
	}
	return 0, domain.ErrNotFound
}

// poolStats is a pool that reports what the test says.
type poolStats sql.DBStats

func (p poolStats) Stats() sql.DBStats { return sql.DBStats(p) }

var (
	roomyPool = poolStats{MaxOpenConnections: 4}
	fullPool  = poolStats{MaxOpenConnections: 4, InUse: 4}
)

type versionAnswer struct {
	version int
	err     error
}

// ask asks for id's version aside and returns where the answer arrives.
func ask(ctx context.Context, v *sessionVersions, id uuid.UUID) <-chan versionAnswer {
	out := make(chan versionAnswer, 1)
	go func() {
		version, err := v.GetTokenVersion(ctx, id)
		out <- versionAnswer{version, err}
	}()
	return out
}

// waiting waits until n accounts have joined the read that starts next.
func waiting(t *testing.T, v *sessionVersions, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		v.mu.Lock()
		defer v.mu.Unlock()
		return v.next != nil && len(v.next.ids) == n
	}, 10*time.Second, time.Millisecond, "%d accounts never waited for the next read", n)
}

// occupy starts as many reads as may run at once and returns their answers.
func occupy(t *testing.T, g *gatedVersions, v *sessionVersions) []<-chan versionAnswer {
	t.Helper()
	var out []<-chan versionAnswer
	for range maxVersionReads {
		id := uuid.New()
		g.set(id, 1)
		out = append(out, ask(context.Background(), v, id))
		<-g.started
	}
	return out
}

func TestSessionVersions_RequestsThatWaitShareOneRead(t *testing.T) {
	g := newGatedVersions()
	v := newSessionVersions(g, roomyPool)
	first := occupy(t, g, v)

	ids := make([]uuid.UUID, 40)
	answers := make([]<-chan versionAnswer, len(ids))
	for i := range ids {
		ids[i] = uuid.New()
		g.set(ids[i], i)
		answers[i] = ask(context.Background(), v, ids[i])
	}
	gone, locked := uuid.New(), uuid.New()
	g.locked = map[uuid.UUID]int{locked: 8}
	missing := ask(context.Background(), v, gone)
	held := ask(context.Background(), v, locked)
	waiting(t, v, len(ids)+2)

	for range first {
		g.finish <- nil
	}
	asked := <-g.started
	assert.ElementsMatch(t, append(slices.Clone(ids), gone, locked), asked)
	g.finish <- nil
	for i, answer := range answers {
		assert.Equal(t, versionAnswer{version: i}, <-answer)
	}
	assert.ErrorIs(t, (<-missing).err, domain.ErrNotFound, "an account that does not exist")
	assert.Equal(t, versionAnswer{version: 8}, <-held, "an account whose row was locked")
	assert.Empty(t, g.started, "the waiting requests took more than one read")
}

// A session that ended while a read was running is not judged by that read: a
// request that comes after the end asks a read that starts later.
func TestSessionVersions_ARequestNeverGetsAVersionReadBeforeItAsked(t *testing.T) {
	g := newGatedVersions()
	v := newSessionVersions(g, roomyPool)
	id := uuid.New()
	g.set(id, 1)
	before := ask(context.Background(), v, id)
	<-g.started
	other := ask(context.Background(), v, uuid.New())
	<-g.started

	g.set(id, 2)
	after := ask(context.Background(), v, id)
	waiting(t, v, 1)
	g.finish <- nil
	g.finish <- nil
	<-g.started
	g.finish <- nil
	assert.Equal(t, 1, (<-before).version)
	assert.ErrorIs(t, (<-other).err, domain.ErrNotFound)
	assert.Equal(t, 2, (<-after).version, "the request was judged by a version read before it came")
}

func TestSessionVersions_ARequestThatLeavesTakesNobodyWithIt(t *testing.T) {
	g := newGatedVersions()
	v := newSessionVersions(g, roomyPool)
	id := uuid.New()
	g.set(id, 3)
	ctx, leave := context.WithCancel(context.Background())
	opener := ask(ctx, v, id)
	<-g.started
	leave()
	assert.ErrorIs(t, (<-opener).err, context.Canceled)
	g.finish <- nil

	stays := ask(context.Background(), v, id)
	<-g.started
	g.finish <- nil
	assert.Equal(t, versionAnswer{version: 3}, <-stays)
}

// A database that never answers keeps a read only for its limit. Meanwhile each
// request is refused at its own bound, and once the database answers again so
// do the checks.
func TestSessionVersions_AStuckReadHoldsNobodyPastTheBound(t *testing.T) {
	g := newGatedVersions()
	v := newSessionVersions(g, roomyPool)
	v.readLimit = 3 * time.Second
	stuck := occupy(t, g, v)

	const bound = 200 * time.Millisecond
	ctx, scope := engine.WithAcquireScope(context.Background(), bound)
	start := time.Now()
	_, err := v.GetTokenVersion(ctx, uuid.New())
	assert.ErrorIs(t, err, core.ErrDatabaseBusy)
	assert.GreaterOrEqual(t, time.Since(start), bound)
	assert.True(t, scope.Refused())

	for _, answer := range stuck {
		assert.ErrorIs(t, (<-answer).err, context.DeadlineExceeded)
	}
	<-g.started // the read of the request that was refused
	id := uuid.New()
	g.set(id, 4)
	after := ask(context.Background(), v, id)
	<-g.started
	g.finish <- nil
	g.finish <- nil
	assert.Equal(t, versionAnswer{version: 4}, <-after)
}

// A request the pool refused asks again when its route runs its own check. It
// is refused at once and starts no read.
func TestSessionVersions_ARefusedRequestDoesNotQueueAgain(t *testing.T) {
	g := newGatedVersions()
	v := newSessionVersions(g, fullPool)
	ctx, scope := engine.WithAcquireScope(context.Background(), time.Minute)
	scope.MarkRefused()
	_, err := v.GetTokenVersion(ctx, uuid.New())
	assert.ErrorIs(t, err, core.ErrDatabaseBusy)
	assert.Empty(t, g.started)
}

// Requests that share a read keep their own terms. One the load shedder
// shortened is refused early and the others wait on, whichever opened the read,
// and on a pool with room the shorter bound does not apply.
func TestSessionVersions_EachRequestWaitsForItsOwnBound(t *testing.T) {
	const shedWait = 50 * time.Millisecond
	shedFirst := func(first bool) func(t *testing.T) {
		return func(t *testing.T) {
			g := newGatedVersions()
			v := newSessionVersions(g, fullPool)
			occupied := occupy(t, g, v)
			id := uuid.New()
			g.set(id, 7)
			shedCtx, scope := engine.WithAcquireScope(context.Background(), time.Minute)
			scope.Shed(shedWait)
			patientCtx, _ := engine.WithAcquireScope(context.Background(), time.Minute)

			var shed, patient <-chan versionAnswer
			if first {
				shed = ask(shedCtx, v, id)
				waiting(t, v, 1)
				patient = ask(patientCtx, v, id)
			} else {
				patient = ask(patientCtx, v, id)
				waiting(t, v, 1)
				shed = ask(shedCtx, v, id)
			}
			assert.ErrorIs(t, (<-shed).err, core.ErrDatabaseBusy)
			for range occupied {
				g.finish <- nil
			}
			<-g.started
			g.finish <- nil
			assert.Equal(t, versionAnswer{version: 7}, <-patient)
		}
	}
	t.Run("shed request opens the read", shedFirst(true))
	t.Run("shed request joins it", shedFirst(false))

	t.Run("pool with room", func(t *testing.T) {
		g := newGatedVersions()
		v := newSessionVersions(g, roomyPool)
		id := uuid.New()
		g.set(id, 2)
		ctx, scope := engine.WithAcquireScope(context.Background(), time.Minute)
		scope.Shed(shedWait)
		answer := ask(ctx, v, id)
		<-g.started
		time.Sleep(3 * shedWait)
		g.finish <- nil
		assert.Equal(t, versionAnswer{version: 2}, <-answer)
	})
}

// A read that failed fails its requests and refuses none of them.
func TestSessionVersions_AFailedReadIsNoRefusal(t *testing.T) {
	g := newGatedVersions()
	v := newSessionVersions(g, fullPool)
	ctx, scope := engine.WithAcquireScope(context.Background(), time.Minute)
	broken := errors.New("connection reset")
	answer := ask(ctx, v, uuid.New())
	<-g.started
	g.finish <- broken
	assert.ErrorIs(t, (<-answer).err, broken)
	assert.False(t, scope.Refused())
}

// panickyVersions panics on as many reads as may run at once.
type panickyVersions struct {
	tokenVersionStore
	reads atomic.Int64
}

func (p *panickyVersions) GetTokenVersions(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]int, error) {
	if p.reads.Add(1) <= maxVersionReads {
		panic("driver bug")
	}
	return map[uuid.UUID]int{ids[0]: 5}, nil
}

func TestSessionVersions_AReadThatPanicsFailsAndGivesItsPlaceBack(t *testing.T) {
	v := newSessionVersions(&panickyVersions{}, roomyPool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range maxVersionReads {
		_, err := v.GetTokenVersion(ctx, uuid.New())
		assert.ErrorIs(t, err, errVersionRead)
	}
	version, err := v.GetTokenVersion(ctx, uuid.New())
	require.NoError(t, err)
	assert.Equal(t, 5, version)
}
