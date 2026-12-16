package i18n

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The ContentRules doc tells an engine author which failure codes the kernel
// renders in the caller's locale. A schema validation code added to the
// catalog and left out of that list sends an author to write a sentence the
// kernel then replaces.
func TestContentRulesDoc_NamesEverySchemaValidationCode(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../../pkg/core/schema_engine.go", nil, parser.ParseComments)
	require.NoError(t, err)

	var doc string
	ast.Inspect(file, func(n ast.Node) bool {
		gen, ok := n.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			return true
		}
		for _, spec := range gen.Specs {
			if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name.Name == "ContentRules" {
				doc = gen.Doc.Text()
			}
		}
		return false
	})
	require.NotEmpty(t, doc, "ContentRules has a doc comment")

	named := map[string]bool{}
	for _, word := range regexp.MustCompile(`[A-Z][A-Z_]+[A-Z]`).FindAllString(doc, -1) {
		named[word] = true
	}
	const prefix = "SCHEMA_VALIDATION_"
	for code := range translations {
		c := string(code)
		if !strings.HasPrefix(c, prefix) {
			continue
		}
		if !named[c] && !named[strings.TrimPrefix(c, prefix)] {
			t.Errorf("the ContentRules doc does not name %s", c)
		}
	}
}
