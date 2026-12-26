package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sessionSigners are the functions that name a session signer, and how each
// keeps an account holding only the site member role from getting a session.
// A new one goes here only once it refuses that account too.
var sessionSigners = map[string]string{
	"internal/api/auth_handlers.go Setup":                           "the first super admin",
	"internal/api/auth_handlers.go Login":                           "resolveSignInTenant",
	"internal/api/auth_handlers.go MFAVerify":                       "resolveSessionTenant",
	"internal/api/auth_session.go Token":                            "resolveSignInTenant",
	"internal/api/auth_session.go Refresh":                          "resolveSessionTenant",
	"internal/api/device_login.go exchange":                         "admits admins alone",
	"internal/api/mfa_challenge_completion.go CompleteMFAChallenge": "resolveSessionTenant",
	"pkg/core/enginehost/host_providers.go SignSessionToken":        "core.MemberOnly",
}

// signerFuncs are the functions that sign a session, by import path.
var signerFuncs = map[string]string{
	"github.com/lyeve-labs/lyeve-core/internal/auth": "Sign",
	"github.com/lyeve-labs/lyeve-core/pkg/security":  "SignJWT",
}

// Every use of a session signer outside a test is on the list above, so a new
// way to get a session is a line somebody reviews.
func TestSessionSigners_AreAllKnown(t *testing.T) {
	const root = "../.."
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			if usesSessionSigner(file, decl) {
				found[filepath.ToSlash(rel)+" "+declName(decl)] = true
			}
		}
		return nil
	})
	require.NoError(t, err)

	known := map[string]bool{}
	for name := range sessionSigners {
		known[name] = true
	}
	assert.Equal(t, known, found)
}

// usesSessionSigner reports whether decl names a session signer of an
// imported package, called or passed on as a value.
func usesSessionSigner(file *ast.File, decl ast.Decl) bool {
	signers := map[string]string{} // the package's name in this file, to its signer
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || signerFuncs[path] == "" {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		signers[name] = signerFuncs[path]
	}
	used := false
	ast.Inspect(decl, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if pkg, ok := sel.X.(*ast.Ident); ok && signers[pkg.Name] != "" && signers[pkg.Name] == sel.Sel.Name {
				used = true
			}
		}
		return true
	})
	return used
}

// declName is a function's name, or "a package variable" for any other
// declaration.
func declName(decl ast.Decl) string {
	if fn, ok := decl.(*ast.FuncDecl); ok {
		return fn.Name.Name
	}
	return "a package variable"
}
