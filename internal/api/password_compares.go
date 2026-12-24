package api

import (
	"errors"
	"net/http"
	"runtime"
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
type compareBound struct {
	slots    chan struct{}
	wait     time.Duration
	verifier passwordVerifier
}

func newCompareBound(slots int, wait time.Duration, v passwordVerifier) *compareBound {
	return &compareBound{slots: make(chan struct{}, max(slots, 1)), wait: wait, verifier: v}
}

// passwordCompares is the one bound every password compare in the engine
// takes, whichever router serves it. It leaves one of the process's CPUs to
// the rest of the engine. With a slot for every CPU, compares alone kept every
// CPU busy, and a read that held a pool connection waited for a CPU to run on,
// so the pool still filled.
var passwordCompares = newCompareBound(runtime.GOMAXPROCS(0)-1, compareWait, hashVerifier{})

// verify checks password against hash once a slot is free. It answers
// errComparesBusy when none frees within the wait.
func (b *compareBound) verify(algo, hash, password string) error {
	select {
	case b.slots <- struct{}{}:
	default:
		timer := time.NewTimer(b.wait)
		select {
		case b.slots <- struct{}{}:
			timer.Stop()
		case <-timer.C:
			return errComparesBusy
		}
	}
	defer func() { <-b.slots }()
	return b.verifier.VerifyPassword(algo, hash, password)
}

// checkPassword compares password against hash through the engine's bound.
func (h *AuthHandler) checkPassword(hash, password string) error {
	return h.compares.verify(h.passwordHashAlgo, hash, password)
}

// decoyCompare runs the compare a sign-in pays when it has no stored hash to
// check, so the answer costs what a wrong password costs. It takes the same
// bound as a real compare, so a refusal for capacity says nothing about the
// account either. It reports false when the compare was refused, having
// answered the request.
func (h *AuthHandler) decoyCompare(w http.ResponseWriter, r *http.Request, password string) bool {
	if errors.Is(h.checkPassword(auth.DecoyHash(h.passwordHashAlgo), password), errComparesBusy) {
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
