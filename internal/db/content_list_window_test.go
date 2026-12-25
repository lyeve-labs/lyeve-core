//go:build !mutest

package db

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/internal/db/dialect"
	"github.com/lyeve-labs/lyeve-core/internal/domain"
)

// A sorted page reads its rows with a value and then its rows without one in
// two statements, so a write between them can empty the sort field of a row
// the first one read, and the second one then reads that row again. The page
// serves it once, where it came first.
func TestListSortPage_ServesEachRowOnce(t *testing.T) {
	a, b, c := &domain.Content{ID: uuid.New()}, &domain.Content{ID: uuid.New()}, &domain.Content{ID: uuid.New()}
	cases := []struct {
		name          string
		values, nulls []*domain.Content
		want          []*domain.Content
	}{
		{"no write between the reads", []*domain.Content{a}, []*domain.Content{b, c}, []*domain.Content{a, b, c}},
		{"a row emptied between the reads", []*domain.Content{a, b}, []*domain.Content{b, c}, []*domain.Content{a, b, c}},
		{"every row emptied between the reads", []*domain.Content{a, b}, []*domain.Content{a, b}, []*domain.Content{a, b}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			read := func(where, _ string, _, _ int) ([]*domain.Content, error) {
				if strings.HasSuffix(where, "IS NOT NULL") {
					return tc.values, nil
				}
				return tc.nulls, nil
			}
			got, err := ListSort{Column: "score"}.page(dialect.Must("postgres"), "WHERE r.tenant_id = $1", read, nil, 4, 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
