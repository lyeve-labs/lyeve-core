package runtime

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lyeve-labs/lyeve-core/pkg/core"
)

// memberReader is the reader a tenancy plugin supplies.
type memberReader struct {
	rows map[uuid.UUID][]*core.Membership
	err  error
}

func (m memberReader) Get(context.Context, uuid.UUID, string) (*core.Membership, error) {
	return nil, core.ErrNotFound
}

func (m memberReader) ListForUser(_ context.Context, id uuid.UUID) ([]*core.Membership, error) {
	return m.rows[id], m.err
}

func TestSysUserEraser_NamesTheTenantsAnAccountIsAMemberOf(t *testing.T) {
	ctx := context.Background()
	id := uuid.New()
	eraser := newSysUserEraser(nil)

	got, err := eraser.SubjectMemberships(ctx, id.String())
	require.NoError(t, err, "before the plugins have started")
	assert.Empty(t, got)

	eraser.setMembers(nil)
	got, err = eraser.SubjectMemberships(ctx, id.String())
	require.NoError(t, err, "an install with no memberships")
	assert.Empty(t, got)

	eraser.setMembers(memberReader{rows: map[uuid.UUID][]*core.Membership{
		id: {{UserID: id, TenantID: "globex"}, {UserID: id, TenantID: "initech"}},
	}})
	got, err = eraser.SubjectMemberships(ctx, id.String())
	require.NoError(t, err)
	assert.Equal(t, []string{"globex", "initech"}, got)

	down := errors.New("store is down")
	eraser.setMembers(memberReader{err: down})
	_, err = eraser.SubjectMemberships(ctx, id.String())
	require.ErrorIs(t, err, down)
}

// The eraser is registered before the plugins start, so an engine that never
// hands it their reader compiles and names no membership on any install.
func TestRuntime_HandsTheMembershipReaderToTheAccountEraser(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "runtime.go", nil, 0)
	require.NoError(t, err)
	var read, handed token.Pos
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if to, ok := n.Lhs[0].(*ast.Ident); ok && to.Name == "memberships" {
				read = n.Pos()
			}
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "setMembers" || len(n.Args) != 1 {
				return true
			}
			if arg, ok := n.Args[0].(*ast.Ident); ok && arg.Name == "memberships" {
				handed = n.Pos()
			}
		}
		return true
	})
	require.True(t, read.IsValid(), "the boot reads the membership reader from the plugins")
	require.True(t, handed.IsValid(), "the boot must hand the membership reader to the account eraser")
	assert.Greater(t, handed, read, "handed over before it is read, the reader is always nil")
}
