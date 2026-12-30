// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/config"
	runtimecontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/Quinyte/assayd/internal/controller"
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
// registerEvalController exactly once. The behavioural proof is
// test/e2e's TestARevisionIsEvaluatedBeforeItTakesTraffic.
func TestRunCallsRegisterEvalController(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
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
	ast.Inspect(runFunc, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "registerEvalController" {
				calls++
			}
		}
		return true
	})
	if calls != 1 {
		t.Errorf("run() calls registerEvalController %d times; want exactly 1", calls)
	}
}

// capturingManager wraps a Manager to capture added runnables, so a test can
// verify that registerEvalController actually registers a controller (not just
// any Runnable).
type capturingManager struct {
	manager.Manager
	added []manager.Runnable
}

func (m *capturingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)
	return m.Manager.Add(r)
}

// registerEvalController builds the eval controller and registers it with the
// manager. This test exercises the function with a real (unstarted) manager
// and verifies a controller was added (not just any Runnable).
//
// The behavioural proof is test/e2e's TestARevisionIsEvaluatedBeforeItTakesTraffic.
func TestRegisterEvalControllerRegistersAController(t *testing.T) {
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// SkipNameValidation: controller-runtime's process-global name registry
		// rejects duplicate controller names. With -count=2 the same test runs
		// twice in the same process, registering "agent-eval" twice.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatalf("build manager: %v", err)
	}
	wrapper := &capturingManager{Manager: mgr}
	err = registerEvalController(wrapper, func() bool { return true }, controller.GatewayConfig{})
	if err != nil {
		t.Fatalf("registerEvalController failed: %v", err)
	}
	if len(wrapper.added) == 0 {
		t.Fatal("registerEvalController returned nil but added no runnable; " +
			"SetupWithManager was not called")
	}
	// At least one of the added runnables must be a Controller, not just any
	// Runnable. A no-op RunnableFunc would fail here.
	var foundController bool
	for _, r := range wrapper.added {
		if _, ok := r.(runtimecontroller.Controller); ok {
			foundController = true
			break
		}
	}
	if !foundController {
		t.Error("registerEvalController added runnables but none is a controller.Controller; " +
			"SetupWithManager may not be wiring a real controller")
	}
}

// The eval controller must read the Agent uncached before every write (design
// 16 §1.1 step 10), so registerEvalController must pass mgr.GetAPIReader() as
// the reader argument to NewEvalReconciler, not mgr.GetClient().
func TestRegisterEvalControllerUsesUncachedReader(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parse main.go: %v", err)
	}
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
	// Find the NewEvalReconciler call and check its second argument.
	var usesAPIReader bool
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "NewEvalReconciler" {
			return true
		}
		if len(call.Args) >= 2 {
			if arg, ok := call.Args[1].(*ast.CallExpr); ok {
				if argSel, ok := arg.Fun.(*ast.SelectorExpr); ok {
					if argSel.Sel.Name == "GetAPIReader" {
						usesAPIReader = true
					}
				}
			}
		}
		return true
	})
	if !usesAPIReader {
		t.Error("NewEvalReconciler's reader argument is not mgr.GetAPIReader(); " +
			"the eval controller must read the Agent uncached before every write (design 16 §1.1 step 10)")
	}
}

// Design 02 A94: the binary's own Pod informer carries the selector and the
// stripping. RBAC gives the operator every Pod in the cluster, so an option
// lost here would put all of them, environment values included, in its memory.
func TestTheManagerCachesOnlyRevisionPodsAndStripsThem(t *testing.T) {
	var pods cache.ByObject
	found := 0
	for obj, by := range managerOptions(":8080", ":8081", true).Cache.ByObject {
		if _, ok := obj.(*corev1.Pod); ok {
			pods, found = by, found+1
		}
	}
	if found != 1 {
		t.Fatalf("the manager options configure the Pod cache %d times, want once", found)
	}
	if pods.Label == nil || pods.Label.Matches(labels.Set{"app": "someone-elses"}) ||
		!pods.Label.Matches(labels.Set{controller.LabelAgentUID: "a-uid"}) {
		t.Errorf("the Pod cache selects %v, want only Pods with %s", pods.Label, controller.LabelAgentUID)
	}
	if pods.Transform == nil {
		t.Fatal("the Pod cache keeps whole Pods, with their environment and raw error texts")
	}
	got, err := pods.Transform(&corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "agent",
		Env: []corev1.EnvVar{{Name: "TOKEN", Value: "a-token"}}}}}, Status: corev1.PodStatus{Message: "a raw error"}})
	if err != nil {
		t.Fatal(err)
	}
	if kept := fmt.Sprintf("%+v", got); strings.Contains(kept, "a-token") || strings.Contains(kept, "a raw error") {
		t.Errorf("the Pod cache keeps an environment value or an error text: %s", kept)
	}
}
