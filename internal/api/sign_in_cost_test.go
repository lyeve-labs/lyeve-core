package api

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/lyeve-labs/lyeve-core/internal/auth"
)

// compareLog verifies passwords by the engine's own rules and keeps the work
// of every compare those rules run, a decoy's included.
//
// The password compare is what one sign-in answer can cost and another not: it
// takes tens of milliseconds, and everything else a refusal does takes less
// than one. Two sign-ins that log the same work cannot be told apart by it, and
// a log, unlike a clock or a CPU timer, reads the same on a busy host.
type compareLog struct {
	mu   sync.Mutex
	work []string
}

func (l *compareLog) VerifyPassword(algo, hash, password string) error {
	return auth.VerifyPasswordWith(func(hash, password string) error {
		l.mu.Lock()
		l.work = append(l.work, compareWork(hash))
		l.mu.Unlock()
		return auth.CompareHash(hash, password)
	}, algo, hash, password)
}

// during returns the work of the compares serve ran.
func (l *compareLog) during(serve func()) []string {
	l.mu.Lock()
	l.work = nil
	l.mu.Unlock()
	serve()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.work
}

func (l *compareLog) bound() *compareBound {
	return newCompareBound(fixedSlots(math.MaxInt32), time.Minute, l)
}

// logCompares makes h log the work of its password compares.
func logCompares(h *AuthHandler) *compareLog {
	l := &compareLog{}
	h.compares = l.bound()
	return l
}

// logEngineCompares makes every handler built until the test ends log the work
// of its compares, for a test that builds whole routers. The bound is the
// package's own, so the test must not run in parallel.
func logEngineCompares(t *testing.T) *compareLog {
	t.Helper()
	l := &compareLog{}
	prev := passwordCompares
	passwordCompares = l.bound()
	t.Cleanup(func() { passwordCompares = prev })
	return l
}

// compareWork names what decides the time a compare against hash takes: the
// algorithm and its cost parameters.
func compareWork(hash string) string {
	if strings.HasPrefix(hash, "$argon2id$") {
		return strings.Join(strings.Split(hash, "$")[1:4], " ")
	}
	cost, err := bcrypt.Cost([]byte(hash))
	if err != nil {
		return "no work: " + err.Error()
	}
	return fmt.Sprintf("bcrypt cost %d", cost)
}

// oneBcrypt is the work of one compare against a hash the engine writes.
var oneBcrypt = []string{fmt.Sprintf("bcrypt cost %d", bcrypt.DefaultCost)}
