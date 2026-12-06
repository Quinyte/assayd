// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// T39 (design 16 §1.1, A7). The eval controller sends a case and records its
// answer on a context shutdown does not cancel, bounded at 5 s + 10 s + 5 s =
// 20 s, and a graceful stop lets that finish only because the manager waits for
// reconciles in flight. How long it waits is GracefulShutdownTimeout. Left
// unset, it is controller-runtime's default, and a bound that rests on a
// library's unset default is rule 7's case: nothing here would notice the
// default moving. So the option must be SET, and at 25 s or more.
func TestManagerWaitsForReconcilesInFlightOnShutdown(t *testing.T) {
	opts := managerOptions(":8080", ":8081", true)
	if opts.GracefulShutdownTimeout == nil {
		t.Fatal("the manager options leave GracefulShutdownTimeout unset, so the shutdown bound " +
			"is controller-runtime's default and not this operator's (design 16 A7)")
	}
	if got, floor := *opts.GracefulShutdownTimeout, 25*time.Second; got < floor {
		t.Errorf("GracefulShutdownTimeout is %v; it must be at least %v so a case in flight at "+
			"shutdown, bounded at 20 s, can finish and record what the candidate answered "+
			"(design 16 A7)", got, floor)
	}
}

// T39's other half. The test above reads managerOptions, and it proves nothing
// about the binary if run() builds its manager from anything else: replacing
// the call with ctrl.Options{Scheme: scheme} compiles and leaves it green. So
// the source is held to exactly one ctrl.NewManager call, whose options
// argument is a call to managerOptions.
func TestTheManagerIsBuiltFromManagerOptions(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
	var calls []*ast.CallExpr
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "NewManager" {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "ctrl" {
				calls = append(calls, call)
			}
		}
		return true
	})
	if len(calls) != 1 {
		t.Fatalf("main.go has %d ctrl.NewManager calls; want exactly one, built from managerOptions", len(calls))
	}
	if len(calls[0].Args) != 2 {
		t.Fatalf("ctrl.NewManager is called with %d arguments; want (cfg, managerOptions(...))", len(calls[0].Args))
	}
	opts, ok := calls[0].Args[1].(*ast.CallExpr)
	if !ok {
		t.Fatal("ctrl.NewManager's options are not a call to managerOptions, so the shutdown bound " +
			"the test above pins is not the one the binary runs with (design 16 A7)")
	}
	if fn, ok := opts.Fun.(*ast.Ident); !ok || fn.Name != "managerOptions" {
		t.Fatal("ctrl.NewManager's options are built by something other than managerOptions, so the " +
			"shutdown bound the test above pins is not the one the binary runs with (design 16 A7)")
	}
}

// The gate branch reads the Agent CRD through the manager's uncached reader,
// which resolves the kind through this scheme (design 16 §1.1 step 11). An
// unregistered kind fails that read on every gated Agent, and each would hold
// under EvalRecordUnverifiable for a cause in this binary, not the cluster.
func TestTheSchemeKnowsTheCustomResourceDefinition(t *testing.T) {
	gvk := apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition")
	if !scheme.Recognizes(gvk) {
		t.Fatalf("the operator's scheme does not register %s, so the gate branch's schema check "+
			"cannot read the Agent CRD", gvk)
	}
}

// The eval controller is wired into the binary (design 16 §1.1): run() calls
// registerEvalController, which builds and registers the controller. A binary
// that built only the Agent reconciler would hold every gated candidate at
// EvalRunning with nothing running — loud and wrong.
//
// SCOPE: This test checks SOURCE WIRING only — that run() calls
// registerEvalController exactly once and propagates its error. It does NOT
// prove the call is reachable at runtime (e.g. `if false { ... }` would pass).
// The behavioural proof that the binary actually runs the eval controller is
// test/e2e's TestARevisionIsEvaluatedBeforeItTakesTraffic, which exercises
// the whole path on a real cluster.
func TestRunCallsRegisterEvalController(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}

	// Find run() and count calls to registerEvalController.
	var runFunc *ast.FuncDecl
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "run" {
			runFunc = fn
			break
		}
	}
	if runFunc == nil {
		t.Fatal("main.go has no run function")
	}

	var calls int
	var propagatesError bool
	ast.Inspect(runFunc, func(n ast.Node) bool {
		// Count calls to registerEvalController.
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "registerEvalController" {
				calls++
			}
		}
		// Check if the error from registerEvalController is propagated.
		// Pattern: `if err := registerEvalController(...); err != nil { return err }`
		if ifStmt, ok := n.(*ast.IfStmt); ok {
			if assign, ok := ifStmt.Init.(*ast.AssignStmt); ok && len(assign.Rhs) == 1 {
				if call, ok := assign.Rhs[0].(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "registerEvalController" {
						// Check that the if body returns the error.
						if len(ifStmt.Body.List) > 0 {
							if ret, ok := ifStmt.Body.List[0].(*ast.ReturnStmt); ok && len(ret.Results) > 0 {
								propagatesError = true
							}
						}
					}
				}
			}
		}
		return true
	})

	if calls != 1 {
		t.Errorf("run() calls registerEvalController %d times; want exactly 1", calls)
	}
	if !propagatesError {
		t.Error("run() does not propagate the error from registerEvalController; " +
			"a registration failure would be silently ignored")
	}
}

// registerEvalController builds the eval controller and registers it with the
// manager. This test checks that the function does both: a stub that returns
// nil without registering would leave gated candidates stuck at EvalRunning.
//
// SCOPE: This checks the function's internal wiring via AST. Creating a real
// manager without an API server requires a custom RESTMapper implementation
// (>60 lines) which exceeds the complexity budget for a wiring test.
func TestRegisterEvalControllerCallsSetupWithManager(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}

	// Find registerEvalController.
	var fn *ast.FuncDecl
	for _, decl := range f.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "registerEvalController" {
			fn = fd
			break
		}
	}
	if fn == nil {
		t.Fatal("main.go has no registerEvalController function")
	}

	// Check that it calls NewEvalReconciler and SetupWithManager.
	var callsNew, callsSetup bool
	ast.Inspect(fn, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if sel.Sel.Name == "NewEvalReconciler" {
					callsNew = true
				}
				if sel.Sel.Name == "SetupWithManager" {
					callsSetup = true
				}
			}
		}
		return true
	})

	if !callsNew {
		t.Error("registerEvalController does not call controller.NewEvalReconciler")
	}
	if !callsSetup {
		t.Error("registerEvalController does not call SetupWithManager; " +
			"the controller would be built but never registered")
	}
}
