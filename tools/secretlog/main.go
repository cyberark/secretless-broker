// Command secretlog reports secret values passed to log.* or fmt.* calls, or
// used as a CredentialFetchError Message.
//
// A secret value is the []byte first result of RetrieveSecret, Authenticate
// (the Conjur access token) or GetGenericPassword, a ProviderResponse.Value,
// or a variable assigned from one of these earlier in the same file. Values
// passed through other functions are not followed. Test files are not checked.
//
//	go build -buildvcs=false -o /tmp/secretlog ./tools/secretlog
//	go vet -vettool=/tmp/secretlog ./internal/providers/conjur/... ./internal/providers/keychain/...
package main

import (
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"
	"golang.org/x/tools/go/types/typeutil"
)

const module = "github.com/cyberark/secretless-broker"

var analyzer = &analysis.Analyzer{
	Name: "secretlog",
	Doc:  "reports secret values passed to log.* or fmt.* calls",
	Run:  run,
}

func main() {
	unitchecker.Main(analyzer)
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		if strings.HasSuffix(pass.Fset.File(file.Pos()).Name(), "_test.go") {
			continue
		}
		secrets := map[types.Object]bool{}

		isSecret := func(expr ast.Expr) bool {
			found := false
			ast.Inspect(expr, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.Ident:
					found = found || secrets[pass.TypesInfo.ObjectOf(n)]
				case *ast.SelectorExpr:
					found = found || isProviderResponseValue(pass, n)
				case *ast.CallExpr:
					found = found || isSource(pass, n)
				}
				return !found
			})
			return found
		}
		markSecret := func(expr ast.Expr) {
			if id, ok := expr.(*ast.Ident); ok {
				if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
					secrets[obj] = true
				}
			}
		}

		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				if len(n.Lhs) == len(n.Rhs) {
					for i, rhs := range n.Rhs {
						if isSecret(rhs) {
							markSecret(n.Lhs[i])
						}
					}
				} else if call, ok := n.Rhs[0].(*ast.CallExpr); ok && isSource(pass, call) {
					markSecret(n.Lhs[0])
				}
			case *ast.CallExpr:
				if fn := callee(pass, n); fn != nil && fn.Pkg() != nil &&
					(fn.Pkg().Path() == "log" || fn.Pkg().Path() == "fmt") {
					for _, arg := range n.Args {
						if isSecret(arg) {
							pass.Reportf(arg.Pos(), "secret value passed to %s.%s", fn.Pkg().Name(), fn.Name())
						}
					}
				}
			case *ast.CompositeLit:
				if isNamed(pass.TypesInfo.TypeOf(n), module+"/internal/providers/errors", "CredentialFetchError") {
					for _, elt := range n.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok && isIdent(kv.Key, "Message") && isSecret(kv.Value) {
							pass.Reportf(kv.Value.Pos(), "secret value used as CredentialFetchError Message")
						}
					}
				}
			}
			return true
		})
	}
	return nil, nil
}

func callee(pass *analysis.Pass, call *ast.CallExpr) *types.Func {
	fn, _ := typeutil.Callee(pass.TypesInfo, call).(*types.Func)
	return fn
}

func isSource(pass *analysis.Pass, call *ast.CallExpr) bool {
	fn := callee(pass, call)
	if fn == nil {
		return false
	}
	switch fn.Name() {
	case "RetrieveSecret", "Authenticate", "GetGenericPassword":
		results := fn.Type().(*types.Signature).Results()
		return results.Len() > 0 && types.Identical(results.At(0).Type(), types.NewSlice(types.Typ[types.Byte]))
	}
	return false
}

func isProviderResponseValue(pass *analysis.Pass, sel *ast.SelectorExpr) bool {
	s, ok := pass.TypesInfo.Selections[sel]
	return ok && s.Obj().Name() == "Value" && isNamed(s.Recv(), module+"/internal/plugin/v1", "ProviderResponse")
}

func isNamed(t types.Type, pkgPath, name string) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkgPath && n.Obj().Name() == name
}

func isIdent(expr ast.Expr, name string) bool {
	id, ok := expr.(*ast.Ident)
	return ok && id.Name == name
}
