package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const engineModule = "github.com/lyeve-labs/lyeve-core"

// tokenSigners are the functions that sign a token, by import path, with the
// name each package goes by when an import gives it none.
var tokenSigners = map[string]struct {
	name  string
	funcs []string
}{
	engineModule + "/internal/auth": {"auth", []string{"Sign", "SignMember", "signClaims"}},
	engineModule + "/pkg/security":  {"security", []string{"SignJWT", "SignMap"}},
	"github.com/golang-jwt/jwt/v5":  {"jwt", []string{"New", "NewWithClaims"}},
}

// knownSigners counts the token signers each function names, with why an
// account holding only the site member role gets no engine session from it. A
// new line goes here only once that holds for it too.
var knownSigners = map[string]int{
	// The two that sign an engine session refuse such a list themselves.
	"internal/auth/jwt.go Sign":   1,
	"pkg/security/jwt.go SignJWT": 2,
	// A challenge is no session, and completing one judges the live account.
	"internal/auth/jwt.go SignChallenge":          1,
	"pkg/security/jwt_challenge.go SignChallenge": 2,
	// A member token is no session: only the member routes accept it.
	"internal/auth/member_token.go SignMember": 1,
	// A member's challenge is no session, and only the member door completes it.
	"internal/auth/member_token.go SignMemberChallenge": 1,
	// Signs a member token alone, for an account the member door let in.
	"internal/api/member_sessions.go sign": 1,
	// Signs what the three in its package hand it.
	"internal/auth/jwt.go signClaims": 2,
	// Signs the claims it is given, and nothing in the engine calls it.
	"pkg/security/jwt_challenge.go SignMap": 1,
	// The first super admin.
	"internal/api/auth_handlers.go Setup": 1,
	// These resolve the roles through resolveSessionTenant first.
	"internal/api/auth_handlers.go Login":                           1,
	"internal/api/auth_handlers.go MFAVerify":                       1,
	"internal/api/auth_session.go Token":                            1,
	"internal/api/auth_session.go Refresh":                          1,
	"internal/api/mfa_challenge_completion.go CompleteMFAChallenge": 1,
	// Admits admins alone.
	"internal/api/device_login.go exchange": 1,
	// Hands on the refusal of auth.Sign.
	"pkg/core/enginehost/host_providers.go SignSessionToken": 1,
}

// Every use of a token signer outside a test is on the list above, so a new
// way to get a session is a line somebody reviews.
func TestSessionSigners_AreAllKnown(t *testing.T) {
	const root = "../.."
	found := map[string]int{}
	err := filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); file != root && (strings.HasPrefix(name, ".") || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			return nil
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, decl := range parsed.Decls {
			if n := signerUses(parsed, engineModule+"/"+path.Dir(rel), decl); n > 0 {
				found[rel+" "+declName(decl)] += n
			}
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, knownSigners, found)
}

// signerUses counts the token signers decl names, called or passed on as a
// value. A package's own signers and those of a dot import are named with no
// qualifier.
func signerUses(file *ast.File, pkg string, decl ast.Decl) int {
	signers := map[string]bool{} // "Sign", or "auth.Sign" under the import's name in this file
	add := func(prefix, importPath string) {
		for _, fn := range tokenSigners[importPath].funcs {
			signers[prefix+fn] = true
		}
	}
	add("", pkg)
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		switch {
		case imp.Name == nil:
			add(tokenSigners[importPath].name+".", importPath)
		case imp.Name.Name == ".":
			add("", importPath)
		default:
			add(imp.Name.Name+".", importPath)
		}
	}

	uses := 0
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			// The function's own name is not a use of it.
			if n.Body != nil {
				ast.Inspect(n.Body, visit)
			}
			return false
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok {
				if signers[x.Name+"."+n.Sel.Name] {
					uses++
				}
				return false
			}
			// The selected name belongs to a value, so only what it is
			// selected from is read.
			ast.Inspect(n.X, visit)
			return false
		case *ast.Ident:
			if signers[n.Name] {
				uses++
			}
		}
		return true
	}
	ast.Inspect(decl, visit)
	return uses
}

// declName is a function's name, or "a package variable" for any other
// declaration.
func declName(decl ast.Decl) string {
	if fn, ok := decl.(*ast.FuncDecl); ok {
		return fn.Name.Name
	}
	return "a package variable"
}
