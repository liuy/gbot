package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// main() itself has no in-process test (os.Exit glue), so the attach call's
// PRESENCE and PLACEMENT are pinned structurally: after the shell-launch
// dispatch (that helper needs a pristine process — attach must not precede
// it) and before printVersion (version output benefits from a console).
// A structural scan is the same device test/weak_test.go uses for start.go
// wiring.
func TestMain_AttachConsolePlacement(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	lineOf := map[string]int{}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "main" {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := ""
			switch fn2 := call.Fun.(type) {
			case *ast.Ident:
				name = fn2.Name
			case *ast.SelectorExpr:
				name = fn2.Sel.Name
			}
			switch name {
			case "RunShellLaunchHelper", "attachParentConsole", "printVersion":
				lineOf[name] = fset.Position(call.Pos()).Line
			}
			return true
		})
	}
	for _, name := range []string{"RunShellLaunchHelper", "attachParentConsole", "printVersion"} {
		if lineOf[name] == 0 {
			t.Fatalf("main() no longer calls %s — the attach wiring was removed or renamed", name)
		}
	}
	if lineOf["attachParentConsole"] < lineOf["RunShellLaunchHelper"] {
		t.Errorf("attachParentConsole (line %d) moved above RunShellLaunchHelper (line %d) — the shell-launch helper needs a pristine fresh process", lineOf["attachParentConsole"], lineOf["RunShellLaunchHelper"])
	}
	if lineOf["attachParentConsole"] > lineOf["printVersion"] {
		t.Errorf("attachParentConsole (line %d) moved below printVersion (line %d) — version output benefits from a console", lineOf["attachParentConsole"], lineOf["printVersion"])
	}
}
