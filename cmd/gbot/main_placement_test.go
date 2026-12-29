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
// printHelp joins the pure-read interception block (no tty, no console
// requirement), and the UnknownFlag gate must sit after printHelp (a --help
// answer outranks a flag complaint) and before ParseFlags (the scan is what
// turns silent flag skips into a rejection). A structural scan is the same
// device test/weak_test.go uses for start.go wiring.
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
			case "RunShellLaunchHelper", "attachParentConsole", "printVersion", "printHelp", "UnknownFlag", "ParseFlags":
				lineOf[name] = fset.Position(call.Pos()).Line
			}
			return true
		})
	}
	for _, name := range []string{"RunShellLaunchHelper", "attachParentConsole", "printVersion", "printHelp", "UnknownFlag", "ParseFlags"} {
		if lineOf[name] == 0 {
			t.Fatalf("main() no longer calls %s — the attach/help/flag wiring was removed or renamed", name)
		}
	}
	if lineOf["attachParentConsole"] < lineOf["RunShellLaunchHelper"] {
		t.Errorf("attachParentConsole (line %d) moved above RunShellLaunchHelper (line %d) — the shell-launch helper needs a pristine fresh process", lineOf["attachParentConsole"], lineOf["RunShellLaunchHelper"])
	}
	if lineOf["attachParentConsole"] > lineOf["printVersion"] {
		t.Errorf("attachParentConsole (line %d) moved below printVersion (line %d) — version output benefits from a console", lineOf["attachParentConsole"], lineOf["printVersion"])
	}
	if lineOf["printHelp"] < lineOf["printVersion"] {
		t.Errorf("printHelp (line %d) moved above printVersion (line %d) — the pure reads stay grouped after the console attach", lineOf["printHelp"], lineOf["printVersion"])
	}
	if lineOf["printHelp"] > lineOf["UnknownFlag"] {
		t.Errorf("printHelp (line %d) moved below UnknownFlag (line %d) — a --help answer must outrank a flag complaint", lineOf["printHelp"], lineOf["UnknownFlag"])
	}
	if lineOf["UnknownFlag"] > lineOf["ParseFlags"] {
		t.Errorf("UnknownFlag (line %d) moved below ParseFlags (line %d) — the scan must reject before ParseFlags silently skips the token", lineOf["UnknownFlag"], lineOf["ParseFlags"])
	}
}

// The help/unknown gates are os.Exit glue no in-process test can reach
// (running main() would exit the test binary), so their SHAPE is pinned
// structurally: which call guards the block, on which argv slice, whether
// the condition is negated, what goes to stderr, and which exit code each
// block carries. Like TestMain_AttachConsolePlacement this parses the
// ON-DISK main.go, so it pins edits to the file but is blind to `make
// mutate`'s -overlay mutants (which never touch the disk) — those gates are
// the mutesting.yaml class-5 equivalence class, verified by running the real
// binary (`gbot --help`, `gbot --hepl`). Every one of those details escaped
// make mutate at least once, which is why each is spelled out here.
func TestMain_HelpGateShape(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var mainFn *ast.FuncDecl
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "main" {
			mainFn = fn
			break
		}
	}
	if mainFn == nil {
		t.Fatal("main() not found in main.go")
	}

	// sliceLowOne reports whether expr is `os.Args[1:]`: full argv minus the
	// program name, the slice every gate must scan.
	sliceLowOne := func(expr ast.Expr) bool {
		slice, ok := expr.(*ast.SliceExpr)
		if !ok {
			return false
		}
		if sel, ok := slice.X.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Args" {
			return false
		}
		lit, ok := slice.Low.(*ast.BasicLit)
		return ok && lit.Value == "1"
	}
	// findCall walks tree and returns the first call to name.
	findCall := func(tree ast.Node, name string) *ast.CallExpr {
		var found *ast.CallExpr
		ast.Inspect(tree, func(n ast.Node) bool {
			if found != nil {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn2 := call.Fun.(type) {
			case *ast.Ident:
				if fn2.Name == name {
					found = call
				}
			case *ast.SelectorExpr:
				if fn2.Sel.Name == name {
					found = call
				}
			}
			return true
		})
		return found
	}
	// exitLiteral asserts the block carries os.Exit with the exact code
	// literal: mutants that bump, negate or drop the exit code must fail.
	exitLiteral := func(block *ast.IfStmt, code, gate string) {
		exit := findCall(block.Body, "Exit")
		if exit == nil {
			t.Errorf("%s gate no longer calls os.Exit", gate)
			return
		}
		lit, ok := exit.Args[0].(*ast.BasicLit)
		if !ok || lit.Value != code {
			t.Errorf("%s gate exits with %v, want the literal %s", gate, exit.Args[0], code)
		}
	}

	var helpBlock, unknownBlock *ast.IfStmt
	ast.Inspect(mainFn, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		if call, ok := ifs.Cond.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "printHelp" {
				helpBlock = ifs
			}
		}
		if ifs.Init != nil {
			if findCall(ifs.Init, "UnknownFlag") != nil {
				unknownBlock = ifs
			}
		}
		return true
	})
	if helpBlock == nil {
		t.Fatal("no `if printHelp(...)` gate found in main()")
	}
	if unknownBlock == nil {
		t.Fatal("no `if flag, bad := app.UnknownFlag(...)` gate found in main()")
	}

	// printHelp gate: bare (not negated) call on os.Args[1:], writing to
	// stdout, exiting 0.
	if helpCond, ok := helpBlock.Cond.(*ast.CallExpr); !ok {
		t.Errorf("printHelp gate condition = %T, want the bare printHelp call", helpBlock.Cond)
	} else if !sliceLowOne(helpCond.Args[0]) {
		t.Errorf("printHelp gate must scan os.Args[1:], got %v", helpCond.Args[0])
	} else if sel, ok := helpCond.Args[1].(*ast.SelectorExpr); !ok || sel.Sel.Name != "Stdout" {
		t.Errorf("printHelp must write to stdout, got %v", helpCond.Args[1])
	}
	exitLiteral(helpBlock, "0", "printHelp")

	// UnknownFlag gate: comma-ok `bad` (not negated), os.Args[1:], the
	// message to stderr, exit 2.
	if id, ok := unknownBlock.Cond.(*ast.Ident); !ok || id.Name != "bad" {
		t.Errorf("UnknownFlag gate condition = %v, want the bare comma-ok `bad`", unknownBlock.Cond)
	}
	if call := findCall(unknownBlock.Init, "UnknownFlag"); !sliceLowOne(call.Args[0]) {
		t.Errorf("UnknownFlag gate must scan os.Args[1:], got %v", call.Args[0])
	}
	fprint := findCall(unknownBlock.Body, "Fprint")
	if fprint == nil {
		t.Error("UnknownFlag gate no longer prints the unknown-flag message")
	} else {
		if sel, ok := fprint.Args[0].(*ast.SelectorExpr); !ok || sel.Sel.Name != "Stderr" {
			t.Errorf("UnknownFlag message must go to stderr, got %v", fprint.Args[0])
		}
	}
	exitLiteral(unknownBlock, "2", "UnknownFlag")
}
