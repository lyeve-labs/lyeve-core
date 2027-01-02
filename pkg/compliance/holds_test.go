package compliance_test

import (
	"context"
	"errors"
	"testing"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/lyeve-labs/lyeve-core/pkg/compliance"
	"github.com/lyeve-labs/lyeve-core/pkg/core"
	"github.com/lyeve-labs/lyeve-core/pkg/sqlx"
)

// fakeHoldChecker answers a fixed verdict and records that it was consulted.
type fakeHoldChecker struct {
	holds  []compliance.HoldRef
	err    error
	called int
}

func (f *fakeHoldChecker) SubjectHolds(context.Context, string) ([]compliance.HoldRef, error) {
	f.called++
	return f.holds, f.err
}

// countingEraser records every subject it was asked to erase, so a test can
// assert the fan-out did not run rather than only that it reported no rows.
type countingEraser struct {
	calls int
	rows  int64
}

func (c *countingEraser) EraseSubject(context.Context, string) (int64, error) {
	c.calls++
	return c.rows, nil
}

func TestSubjectErasure_HeldSubjectIsNotErased(t *testing.T) {
	t.Cleanup(func() {
		compliance.ResetHoldChecker()
		compliance.ResetSubjectErasers()
	})

	tests := []struct {
		name        string
		checker     *fakeHoldChecker
		proceedEnv  string
		wantRows    int64
		wantHolds   int
		wantErasure bool
		wantErr     error
	}{
		{
			name:        "no checker registered erases, because no hold can exist",
			checker:     nil,
			wantRows:    3,
			wantErasure: true,
		},
		{
			name:        "no holds erases",
			checker:     &fakeHoldChecker{},
			wantRows:    3,
			wantErasure: true,
		},
		{
			name:        "an active hold skips the fan-out and names the hold",
			checker:     &fakeHoldChecker{holds: []compliance.HoldRef{{ID: "h-1", Reason: "litigation"}}},
			wantRows:    0,
			wantHolds:   1,
			wantErasure: false,
		},
		{
			name:        "a checker that cannot answer refuses rather than guess",
			checker:     &fakeHoldChecker{err: errors.New("retention store is down")},
			wantRows:    0,
			wantErasure: false,
			wantErr:     compliance.ErrHoldCheckUnavailable,
		},
		{
			name:        "an install that opted out erases through a failed check",
			checker:     &fakeHoldChecker{err: errors.New("retention store is down")},
			proceedEnv:  "proceed",
			wantRows:    3,
			wantErasure: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			compliance.ResetHoldChecker()
			compliance.ResetSubjectErasers()
			if tc.checker != nil {
				compliance.RegisterHoldChecker(tc.checker)
			}
			if tc.proceedEnv != "" {
				t.Setenv("LYEVE_GDPR_HOLD_CHECK", tc.proceedEnv)
			}

			eraser := &countingEraser{rows: 3}
			compliance.RegisterSubjectEraser(eraser)

			res, err := compliance.RunSubjectErasureWithHolds(context.Background(), "subject@example.com")

			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if res.Rows != tc.wantRows {
				t.Errorf("rows = %d, want %d", res.Rows, tc.wantRows)
			}
			if len(res.Holds) != tc.wantHolds {
				t.Errorf("holds = %d, want %d", len(res.Holds), tc.wantHolds)
			}
			// The row count alone cannot tell a skipped fan-out from erasers
			// that matched nothing, and those are the two outcomes this whole
			// feature exists to keep apart.
			if ran := eraser.calls > 0; ran != tc.wantErasure {
				t.Errorf("erasers ran = %v, want %v", ran, tc.wantErasure)
			}
			if tc.checker != nil && tc.checker.called != 1 {
				t.Errorf("checker consulted %d times, want exactly 1", tc.checker.called)
			}
		})
	}
}

// RunSubjectErasure honors holds as RunSubjectErasureWithHolds does. Callers
// use both entry points, so a hold check that reached only the other one would
// miss every caller of this.
func TestRunSubjectErasure_HonorsHolds(t *testing.T) {
	t.Cleanup(func() {
		compliance.ResetHoldChecker()
		compliance.ResetSubjectErasers()
	})
	compliance.ResetSubjectErasers()
	compliance.RegisterHoldChecker(&fakeHoldChecker{holds: []compliance.HoldRef{{ID: "h-2"}}})
	eraser := &countingEraser{rows: 5}
	compliance.RegisterSubjectEraser(eraser)

	rows, err := compliance.RunSubjectErasure(context.Background(), "subject@example.com")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rows != 0 {
		t.Errorf("rows = %d, want 0 for a held subject", rows)
	}
	if eraser.calls != 0 {
		t.Errorf("erasers ran %d times on a held subject, want 0", eraser.calls)
	}
}

// A plugin's own erasure route asks through CheckSubjectHolds, so it answers a
// checker that cannot answer as the engine's route does, under either setting.
func TestCheckSubjectHolds_FailedCheckFollowsTheSetting(t *testing.T) {
	t.Cleanup(compliance.ResetHoldChecker)
	down := errors.New("retention store is down")
	for _, tc := range []struct {
		name, setting string
		wantErr       error
	}{
		{"unset refuses", "", compliance.ErrHoldCheckUnavailable},
		{"refuse refuses", "refuse", compliance.ErrHoldCheckUnavailable},
		{"proceed reports no holds", "proceed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compliance.ResetHoldChecker()
			compliance.RegisterHoldChecker(&fakeHoldChecker{err: down})
			t.Setenv("LYEVE_GDPR_HOLD_CHECK", tc.setting)

			holds, err := compliance.CheckSubjectHolds(context.Background(), "subject@example.com")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(holds) != 0 {
				t.Fatalf("holds = %v, want none", holds)
			}
		})
	}

	compliance.ResetHoldChecker()
	held := []compliance.HoldRef{{ID: "h-3", Reason: "litigation"}}
	compliance.RegisterHoldChecker(&fakeHoldChecker{holds: held})
	holds, err := compliance.CheckSubjectHolds(context.Background(), "subject@example.com")
	if err != nil || len(holds) != 1 || holds[0].ID != "h-3" {
		t.Fatalf("holds = %v, err = %v, want the checker's hold", holds, err)
	}
}

// unreadableAccounts cannot name the subject's accounts.
type unreadableAccounts struct{ countingEraser }

func (*unreadableAccounts) SubjectAccounts(context.Context, string) ([]compliance.SubjectAccount, error) {
	return nil, errors.New("connection refused")
}

// oneAccount names the subject's account.
type oneAccount struct{ countingEraser }

func (*oneAccount) SubjectAccounts(context.Context, string) ([]compliance.SubjectAccount, error) {
	return []compliance.SubjectAccount{{ID: heldAccount, Tenant: "acme", Addresses: []string{"subject@example.com"}}}, nil
}

const heldAccount = "6f1c2a0e-4b7d-4c1e-9a3f-2d5e8b7c1a90"

// answersFor holds one name and fails on another.
type answersFor struct{ held, fails string }

func (a answersFor) SubjectHolds(_ context.Context, identifier string) ([]compliance.HoldRef, error) {
	switch identifier {
	case a.held:
		return []compliance.HoldRef{{ID: "h-4"}}, nil
	case a.fails:
		return nil, errors.New("retention store is down")
	}
	return nil, nil
}

// A check that answered for some of the subject's names and not for others is
// a failed check: it refuses. An install that set proceed still keeps what
// the part that answered holds.
func TestCheckSubjectHolds_CheckThatFailedInPart(t *testing.T) {
	t.Cleanup(func() {
		compliance.ResetHoldChecker()
		compliance.ResetSubjectErasers()
	})
	const subject = "subject@example.com"
	for _, tc := range []struct {
		name, setting string
		accounts      compliance.SubjectEraser
		checker       compliance.HoldChecker
		wantHolds     int
		wantErr       error
	}{
		{"accounts unreadable refuses", "", &unreadableAccounts{}, answersFor{}, 0, compliance.ErrHoldCheckUnavailable},
		{"accounts unreadable, proceed keeps the hold on the name given", "proceed", &unreadableAccounts{}, answersFor{held: subject}, 1, nil},
		{"accounts unreadable, proceed with no hold", "proceed", &unreadableAccounts{}, answersFor{}, 0, nil},
		{"one name unanswered refuses", "", &oneAccount{}, answersFor{fails: heldAccount}, 0, compliance.ErrHoldCheckUnavailable},
		{"one name unanswered, proceed keeps the other's hold", "proceed", &oneAccount{}, answersFor{held: heldAccount, fails: subject}, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compliance.ResetSubjectErasers()
			compliance.RegisterSubjectEraser(tc.accounts)
			compliance.RegisterHoldChecker(tc.checker)
			t.Setenv("LYEVE_GDPR_HOLD_CHECK", tc.setting)

			holds, err := compliance.CheckSubjectHolds(context.Background(), subject)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(holds) != tc.wantHolds {
				t.Fatalf("holds = %v, want %d", holds, tc.wantHolds)
			}
		})
	}
}

// releasedHold holds one name for retention only, as a hold released within
// the grace window does.
type releasedHold struct{ name string }

func (releasedHold) SubjectHolds(context.Context, string) ([]compliance.HoldRef, error) {
	return nil, nil
}

func (r releasedHold) RetentionSubjectHolds(ctx context.Context, identifier string) ([]compliance.HoldRef, error) {
	return answersFor{held: r.name}.SubjectHolds(ctx, identifier)
}

// A delete of what an account wrote names the account by id, and a hold can
// name the person by address. The erasure's proceed setting is not the
// delete's, so a check that fails refuses under it too.
func TestCheckDeleteHolds_AsksForEveryName(t *testing.T) {
	t.Cleanup(func() {
		compliance.ResetHoldChecker()
		compliance.ResetSubjectErasers()
	})
	const address = "subject@example.com"
	type check = func(context.Context, string) ([]compliance.HoldRef, error)
	byDelete := map[string]check{"delete": compliance.CheckDeleteHolds}
	byRetention := map[string]check{"retention": compliance.CheckRetentionHolds}
	both := map[string]check{"delete": compliance.CheckDeleteHolds, "retention": compliance.CheckRetentionHolds}
	for _, tc := range []struct {
		name      string
		checks    map[string]check
		accounts  compliance.SubjectEraser
		checker   compliance.HoldChecker
		wantHolds int
		wantErr   error
	}{
		{"no checker holds nothing", both, &unreadableAccounts{}, nil, 0, nil},
		{"a hold on the id", both, &oneAccount{}, answersFor{held: heldAccount}, 1, nil},
		{"a hold on the address", both, &oneAccount{}, answersFor{held: address}, 1, nil},
		{"a hold on somebody else", both, &oneAccount{}, answersFor{held: "other@example.com"}, 0, nil},
		{"accounts unreadable", both, &unreadableAccounts{}, answersFor{}, 0, compliance.ErrHoldCheckUnavailable},
		{"one name unanswered", both, &oneAccount{}, answersFor{fails: address}, 0, compliance.ErrHoldCheckUnavailable},
		{"a hold just released is over for a delete", byDelete, &oneAccount{}, releasedHold{address}, 0, nil},
		{"a hold just released still counts for retention", byRetention, &oneAccount{}, releasedHold{address}, 1, nil},
	} {
		for kind, ask := range tc.checks {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				compliance.ResetSubjectErasers()
				compliance.RegisterSubjectEraser(tc.accounts)
				compliance.ResetHoldChecker()
				if tc.checker != nil {
					compliance.RegisterHoldChecker(tc.checker)
				}
				t.Setenv("LYEVE_GDPR_HOLD_CHECK", "proceed")

				holds, err := ask(context.Background(), heldAccount)
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if len(holds) != tc.wantHolds {
					t.Fatalf("holds = %v, want %d", holds, tc.wantHolds)
				}
			})
		}
	}
}

// endedTx answers the first statement with a lost deadlock and every later one
// as SQL Server's driver does on the transaction that deadlock ended.
type endedTx struct{ asked int }

func (d *endedTx) fail() error {
	if d.asked++; d.asked == 1 {
		return mssql.Error{Number: 1205, Message: "deadlock victim"}
	}
	return mssql.Error{Number: 0, Message: "server does not have an active transaction"}
}

type endedQuerier struct {
	core.Querier
	tx *endedTx
}

func (q endedQuerier) Query(context.Context, string, ...any) (core.Rows, error) {
	return nil, q.tx.fail()
}

func (q endedQuerier) QueryRow(context.Context, string, ...any) (core.Row, error) {
	err := q.tx.fail()
	return core.ErrorRow(err), err
}

type endedHost struct {
	core.Host
	tx *endedTx
}

func (h endedHost) Dialect() string                      { return "mssql" }
func (h endedHost) Querier(context.Context) core.Querier { return endedQuerier{tx: h.tx} }

type endedChecker struct{ tx *endedTx }

func (c endedChecker) SubjectHolds(context.Context, string) ([]compliance.HoldRef, error) {
	return nil, c.tx.fail()
}

// A delete asks inside its own transaction and starts over when that lost a
// deadlock. It has to see the deadlock, whether a name's tables were being read
// or the hold itself, and whether or not the context says a transaction runs.
func TestCheckDeleteHolds_ALostDeadlockReachesTheCaller(t *testing.T) {
	t.Cleanup(func() {
		compliance.ResetHoldChecker()
		compliance.ResetSubjectErasers()
	})
	for name, ctx := range map[string]context.Context{
		"serialized write": core.WithinTransaction(context.Background()),
		"plain begin":      context.Background(),
	} {
		for _, where := range []string{"a name", "a hold"} {
			t.Run(name+"/"+where, func(t *testing.T) {
				tx := &endedTx{}
				compliance.ResetSubjectErasers()
				compliance.RegisterSubjectEraser(&oneAccount{})
				if where == "a name" {
					compliance.RegisterSubjectEraser(compliance.NewDeclaredEraser("links", endedHost{tx: tx}, compliance.SubjectErasure{
						Tables:    []string{"sys_account_links"},
						Erase:     func(context.Context, core.Host, string) (int64, error) { return 0, nil },
						Addresses: func(context.Context, core.Host, string) ([]string, error) { return nil, nil },
					}))
				}
				compliance.RegisterHoldChecker(endedChecker{tx})

				_, err := compliance.CheckDeleteHolds(ctx, heldAccount)
				if !errors.Is(err, compliance.ErrHoldCheckUnavailable) || !sqlx.IsRetryableTxError(err) {
					t.Fatalf("err = %v, want an unanswered check the caller can retry", err)
				}
				if name == "serialized write" && tx.asked != 1 {
					t.Fatalf("%d statements went to a transaction that had ended, want none after the first", tx.asked-1)
				}
			})
		}
	}
}
