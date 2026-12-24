package api

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
	"github.com/lyeve-labs/lyeve-core/internal/i18n"
)

// passwordVerifier checks a password against a stored hash.
type passwordVerifier interface {
	VerifyPassword(algo, hash, password string) error
}

// hashVerifier is the engine's verifier, auth.VerifyPassword.
type hashVerifier struct{}

func (hashVerifier) VerifyPassword(algo, hash, password string) error {
	return auth.VerifyPassword(algo, hash, password)
}

// errComparesBusy is the answer of a compare that found no free slot within
// the bound's wait. The password was not checked.
var errComparesBusy = errors.New("password compare refused: every slot is busy")

// compareWait is how long a compare waits for a slot. A compare costs about
// 50 ms of CPU, so a slot frees several times within it unless the engine is
// past what its CPUs can hash.
const compareWait = 250 * time.Millisecond

// compareRetryAfter is the Retry-After, in seconds, of a refused compare.
const compareRetryAfter = "1"

// compareBound holds the password compares in flight to its number of slots.
//
// A compare is pure CPU. Past the CPUs the process may use, more compares
// make every compare slower and starve the rest of the engine of CPU,
// including requests that hold a pool connection while they wait to run. A
// compare that finds no slot within the wait is refused instead of queued.
//
// The number of slots is read each time a compare asks for one, because the
// CPUs the process may use change while it runs: CPU_QUOTA, the CPU setting
// and a container's CPU limit all move GOMAXPROCS after start. A count that
// drops below the compares in flight takes effect as they finish.
type compareBound struct {
	slots    func() int
	wait     time.Duration
	verifier passwordVerifier

	mu       sync.Mutex
	inFlight int
	// freed is closed, and replaced, each time a compare finishes, which
	// wakes every compare waiting for a slot to count again.
	freed chan struct{}
}

func newCompareBound(slots func() int, wait time.Duration, v passwordVerifier) *compareBound {
	return &compareBound{slots: slots, wait: wait, verifier: v, freed: make(chan struct{})}
}

// cpuSlots leaves one of the CPUs the process may use to the rest of the
// engine, and keeps at least one slot. With a slot for every CPU, compares
// alone kept every CPU busy, and a read that held a pool connection waited
// for a CPU to run on, so the pool still filled.
func cpuSlots() int {
	return max(runtime.GOMAXPROCS(0)-1, 1)
}

// passwordCompares is the one bound every password compare in the engine
// takes, whichever router serves it.
var passwordCompares = newCompareBound(cpuSlots, compareWait, hashVerifier{})

// verify checks password against hash once a slot is free. It answers
// errComparesBusy, having compared nothing, when no slot frees within the
// wait or the request ends first, as when its client has gone.
func (b *compareBound) verify(ctx context.Context, algo, hash, password string) error {
	if !b.acquire(ctx) {
		return errComparesBusy
	}
	defer b.release()
	return b.verifier.VerifyPassword(algo, hash, password)
}

func (b *compareBound) acquire(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	freed, ok := b.take()
	if ok {
		return true
	}
	timer := time.NewTimer(b.wait)
	defer timer.Stop()
	for {
		select {
		case <-freed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
		if freed, ok = b.take(); ok {
			return true
		}
	}
}

// take claims a slot when one is free. Otherwise it returns the channel the
// next compare to finish closes.
func (b *compareBound) take() (<-chan struct{}, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inFlight < max(b.slots(), 1) {
		b.inFlight++
		return nil, true
	}
	return b.freed, false
}

func (b *compareBound) release() {
	b.mu.Lock()
	b.inFlight--
	close(b.freed)
	b.freed = make(chan struct{})
	b.mu.Unlock()
}

// checkPassword compares password against hash through the engine's bound.
func (h *AuthHandler) checkPassword(ctx context.Context, hash, password string) error {
	return h.compares.verify(ctx, h.passwordHashAlgo, hash, password)
}

// decoyCompare runs the compare a sign-in pays when it has no stored hash to
// check, so the answer costs what a wrong password costs. It takes the same
// bound as a real compare, so a refusal for capacity says nothing about the
// account either. It reports false when the compare was refused, having
// answered the request.
func (h *AuthHandler) decoyCompare(w http.ResponseWriter, r *http.Request, password string) bool {
	if errors.Is(h.checkPassword(r.Context(), auth.DecoyHash(h.passwordHashAlgo), password), errComparesBusy) {
		respondComparesBusy(w, r)
		return false
	}
	return true
}

// respondComparesBusy answers a sign-in whose compare was refused for
// capacity. The engine is overloaded, so the answer is a 503 the caller may
// retry, never a credential failure.
func respondComparesBusy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", compareRetryAfter)
	respondErrCode(w, r, http.StatusServiceUnavailable, i18n.CodeSignInBusy, nil)
}
