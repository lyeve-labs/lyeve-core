package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBulkStatementRows_PowerOfTwoWithinTheBudget(t *testing.T) {
	cases := []struct {
		name         string
		engine       string
		n, perRow    int
		wantRowCount int
	}{
		{"a batch under the row cap", "postgres", 500, 8, 256},
		{"the row cap", "mysql", 1000, 2, 512},
		{"SQL Server's parameter budget", "mssql", 500, 8, 64},
		{"a remainder", "mssql", 3, 8, 2},
		{"one row", "postgres", 1, 8, 1},
		{"a row wider than the budget", "mssql", 5, 600, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantRowCount, bulkStatementRows(tc.engine, tc.n, tc.perRow))
		})
	}
}
