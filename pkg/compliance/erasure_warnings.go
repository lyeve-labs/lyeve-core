package compliance

import (
	"context"
	"slices"
	"sync"
)

type erasureWarningsKey struct{}

type erasureWarnings struct {
	mu   sync.Mutex
	list []string
}

// WarnErasure adds a warning to the answer of the erasure that runs on ctx,
// the context EraseSubject or EndSessions was given. It is for an eraser that finished and
// left something only a person can judge, such as a row whose owner cannot be
// read. An eraser that did not finish returns an error instead, because a
// repeated request can finish it.
//
// The caller of the erase route reads the text, so it names no person and no
// other account. An eraser logs the detail as well, because the answer can be
// lost and an erasure a person starts for themselves does not show warnings.
// Outside an erasure it does nothing.
func WarnErasure(ctx context.Context, warning string) {
	w, ok := ctx.Value(erasureWarningsKey{}).(*erasureWarnings)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Contains(w.list, warning) {
		w.list = append(w.list, warning)
	}
}

func (w *erasureWarnings) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.list)
}
