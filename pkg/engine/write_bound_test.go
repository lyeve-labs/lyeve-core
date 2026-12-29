package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadlines records each write deadline the bound sets on the response.
type deadlines struct {
	mu  sync.Mutex
	set []time.Time
}

func (d *deadlines) record(t time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.set = append(d.set, t)
	return nil
}

func (d *deadlines) all() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.set...)
}

func TestWriteBound_CutsWorkThatHasNotCommitted(t *testing.T) {
	ctx, b := WithWriteBound(context.Background(), 20*time.Millisecond, time.Second, (&deadlines{}).record)
	defer b.End()
	<-ctx.Done()
	assert.True(t, b.Cut())
	assert.ErrorIs(t, context.Cause(ctx), ErrWriteBound)
	assert.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
	assert.ErrorIs(t, StartCommit(ctx), ErrWriteBound, "a commit after the cut must not start")
}

func TestWriteBound_CommitLiftsTheBound(t *testing.T) {
	d := &deadlines{}
	ctx, b := WithWriteBound(context.Background(), 20*time.Millisecond, time.Minute, d.record)
	defer b.End()
	require.NoError(t, StartCommit(ctx))
	time.Sleep(60 * time.Millisecond)
	assert.NoError(t, ctx.Err(), "the bound canceled a request whose commit had started")
	assert.False(t, CommitPending(ctx))

	b.Answering()
	got := d.all()
	require.Len(t, got, 1, "a committed answer gets the listener's write timeout again")
	assert.WithinDuration(t, time.Now().Add(time.Minute), got[0], 5*time.Second)
}

// The cut and a commit's start are exclusive: either the commit starts and
// the context is never canceled, or the commit is refused and the context is
// already canceled when it is.
func TestWriteBound_CommitAndCutNeverBothHappen(t *testing.T) {
	for range 200 {
		ctx, b := WithWriteBound(context.Background(), time.Millisecond, time.Second, (&deadlines{}).record)
		time.Sleep(time.Millisecond)
		err := StartCommit(ctx)
		if err != nil {
			assert.Error(t, ctx.Err(), "the commit was refused before the context was canceled")
		} else {
			time.Sleep(2 * time.Millisecond)
			assert.NoError(t, ctx.Err(), "the context was canceled after the commit started")
		}
		b.End()
	}
}

func TestWriteBound_ReleaseClearsTheWriteDeadline(t *testing.T) {
	d := &deadlines{}
	ctx, b := WithWriteBound(context.Background(), 20*time.Millisecond, time.Second, d.record)
	defer b.End()
	ReleaseWriteBound(ctx)
	time.Sleep(60 * time.Millisecond)
	assert.NoError(t, ctx.Err())
	assert.Equal(t, []time.Time{{}}, d.all(), "released work's answer has no write deadline")
	b.Answering()
	assert.Len(t, d.all(), 1, "the bound moves no deadline once released")
}

func TestWriteBound_DetachCarriesNoBound(t *testing.T) {
	ctx, b := WithWriteBound(context.Background(), time.Hour, time.Second, (&deadlines{}).record)
	defer b.End()
	assert.Nil(t, WriteBoundFrom(Detach(ctx)))
	require.NoError(t, StartCommit(Detach(ctx)))
	assert.True(t, CommitPending(ctx), "detached work lifted the request's bound")
}

func TestWriteBound_EndedBoundNeitherCutsNorLifts(t *testing.T) {
	ctx, b := WithWriteBound(context.Background(), 20*time.Millisecond, time.Second, (&deadlines{}).record)
	b.End()
	time.Sleep(60 * time.Millisecond)
	assert.False(t, errors.Is(context.Cause(ctx), ErrWriteBound))
	assert.False(t, CommitPending(ctx))
}
