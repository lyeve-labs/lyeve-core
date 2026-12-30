package compliance

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type warningEraser struct {
	warnings []string
	err      error
}

func (e *warningEraser) EraseSubject(ctx context.Context, _ string) (int64, error) {
	for _, w := range e.warnings {
		WarnErasure(ctx, w)
	}
	return 1, e.err
}

func TestRunSubjectErasure_CarriesTheWarningsOfItsErasers(t *testing.T) {
	failed := errors.New("no database")
	for _, tc := range []struct {
		name    string
		erasers []SubjectEraser
		want    []string
		err     error
	}{
		{"none", []SubjectEraser{&warningEraser{}}, nil, nil},
		{"in fan-out order, each once", []SubjectEraser{
			&warningEraser{warnings: []string{"a", "a"}}, &warningEraser{warnings: []string{"b", "a"}},
		}, []string{"a", "b"}, nil},
		{"beside a failed eraser", []SubjectEraser{
			&warningEraser{warnings: []string{"a"}}, &warningEraser{err: failed},
		}, []string{"a"}, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := &SubjectEraserRegistry{}
			for _, e := range tc.erasers {
				reg.Register(e)
			}
			res, err := runSubjectErasureOn(context.Background(), reg, "someone@example.test")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !slices.Equal(res.Warnings, tc.want) {
				t.Errorf("warnings = %q, want %q", res.Warnings, tc.want)
			}
		})
	}
}

// A run that is abandoned partway still says what the erasers before it left.
func TestRunSubjectErasure_KeepsWarningsWhenAbandoned(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &SubjectEraserRegistry{}
	reg.Register(&warningEraser{warnings: []string{"a"}})
	reg.Register(&namedEraser{name: "content", cancel: cancel})
	reg.Register(&warningEraser{warnings: []string{"never ran"}})
	res, err := runSubjectErasureOn(ctx, reg, "someone@example.test")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want a canceled run", err)
	}
	if !slices.Equal(res.Warnings, []string{"a"}) {
		t.Errorf("warnings = %q, want the one of the eraser that ran", res.Warnings)
	}
}

// lyeve:no-assert fails by panicking. An exporter or a test calls it with no run on the context
func TestWarnErasure_OutsideARunDoesNothing(t *testing.T) {
	WarnErasure(context.Background(), "nobody reads this")
}
