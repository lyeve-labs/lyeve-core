package auth

import (
	"encoding/base64"
	"math"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// The dummy hash exists so an unknown email costs the same bcrypt work as a
// known one. That only holds while its cost factor matches the one real
// hashes are written at: bcrypt doubles per factor, so a dummy one step
// higher makes every unknown email reliably twice as slow, which is the
// enumeration signal the dummy exists to remove.
//
// Deliberately checked here rather than by timing a request. The gap is exact
// and a wall clock cannot see it on a loaded runner.
func TestDummyBcryptHash_CostMatchesTheCostRealHashesUse(t *testing.T) {
	cost, err := bcrypt.Cost([]byte(DummyBcryptHash))
	if err != nil {
		t.Fatalf("DummyBcryptHash is not a bcrypt hash: %v", err)
	}
	if cost != bcrypt.DefaultCost {
		t.Errorf("dummy hash cost = %d, real hashes are written at %d; "+
			"an unknown email would take 2^%d times the work of a known one",
			cost, bcrypt.DefaultCost, cost-bcrypt.DefaultCost)
	}

	real, err := HashPassword("bcrypt", "any-password-at-all")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	realCost, err := bcrypt.Cost([]byte(real))
	if err != nil {
		t.Fatalf("cost of a real hash: %v", err)
	}
	if realCost != cost {
		t.Errorf("real hash cost = %d, dummy = %d", realCost, cost)
	}
}

// An account with no password stores an empty hash or a marker, and a sign-in
// attempt against it is refused. The refusal costs the bcrypt compare an
// unknown address gets, or a fast answer tells the caller the account exists.
//
// Each refused hash is timed in turn with the unknown address, so a burst of
// load on the runner reaches both, and each side keeps its fastest run, which
// load can only slow. A refusal that skips the compare is still a thousand
// times faster than one compare.
func TestVerifyPassword_RefusedHashesCostOneBcrypt(t *testing.T) {
	timed := func(hash string) time.Duration {
		start := time.Now()
		_ = VerifyPassword("bcrypt", hash, "not-the-password")
		return time.Since(start)
	}
	for _, hash := range []string{"", OAuthOnlyMarker, ExternalIssuerMarker} {
		if err := VerifyPassword("bcrypt", hash, "not-the-password"); err == nil {
			t.Errorf("hash %q verified a password", hash)
		}
		if err := VerifyPassword("bcrypt", hash, ""); err == nil {
			t.Errorf("hash %q verified an empty password", hash)
		}
		unknown, refused := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
		for i := 0; i < 7; i++ {
			unknown = min(unknown, timed(DummyBcryptHash))
			refused = min(refused, timed(hash))
		}
		if float64(refused) < 0.5*float64(unknown) {
			t.Errorf("hash %q is refused in %v, an unknown address costs %v", hash, refused, unknown)
		}
	}
}

// A sign-in with no stored hash to check compares against DecoyHash, so the
// decoy has to cost what a real hash of the configured algorithm costs. For
// argon2id the cost is the version, memory, passes, lanes and key length in
// the hash, so each has to match a hash HashPassword writes. A bcrypt decoy
// under argon2id costs twice as much as a known account's compare, which
// names the accounts that exist.
func TestDecoyHash_UsesTheAlgorithmAndParametersRealHashesUse(t *testing.T) {
	// $argon2id$v=19$m=65536,t=1,p=4$<salt>$<key> splits into six fields.
	shape := func(hash string) (params string, saltLen, keyLen int) {
		f := strings.Split(hash, "$")
		if len(f) != 6 || f[1] != "argon2id" {
			t.Fatalf("not an argon2id hash: %q", hash)
		}
		salt, err := base64.RawStdEncoding.DecodeString(f[4])
		if err != nil {
			t.Fatalf("salt of %q: %v", hash, err)
		}
		key, err := base64.RawStdEncoding.DecodeString(f[5])
		if err != nil {
			t.Fatalf("key of %q: %v", hash, err)
		}
		return f[2] + "$" + f[3], len(salt), len(key)
	}
	real, err := HashPassword("argon2id", "any-password-at-all")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	decoy := DecoyHash("argon2id")
	wantParams, wantSalt, wantKey := shape(real)
	gotParams, gotSalt, gotKey := shape(decoy)
	if gotParams != wantParams || gotSalt != wantSalt || gotKey != wantKey {
		t.Errorf("argon2id decoy %s with a %d-byte salt and %d-byte key, real hashes %s with %d and %d",
			gotParams, gotSalt, gotKey, wantParams, wantSalt, wantKey)
	}
	if DecoyHash("argon2id") != decoy {
		t.Error("the argon2id decoy changed between calls: it is built once")
	}

	for _, algo := range []string{"bcrypt", ""} {
		real, err := HashPassword(algo, "any-password-at-all")
		if err != nil {
			t.Fatalf("HashPassword(%q): %v", algo, err)
		}
		realCost, err := bcrypt.Cost([]byte(real))
		if err != nil {
			t.Fatalf("cost of a real %q hash: %v", algo, err)
		}
		cost, err := bcrypt.Cost([]byte(DecoyHash(algo)))
		if err != nil || cost != realCost {
			t.Errorf("algo %q: decoy cost %d (%v), real hashes cost %d", algo, cost, err, realCost)
		}
	}
}
