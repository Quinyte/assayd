// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Command operator runs the assayd agent-operator.
//
// The wiring here is deliberately small and deliberately unforgiving: every
// dependency the reconciler needs is constructed explicitly and every failure to
// construct one is fatal. An earlier design let the EvalSuite check arrive as an
// optional struct field, which meant this file decided ADR-0006's fate by
// whether its author remembered to set it. It is now discovered from the
// cluster, and NewAgentReconciler refuses to build without it.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"

	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

var scheme = runtime.NewScheme()

// gracefulShutdownTimeout is the manager's GracefulShutdownTimeout (design 16
// §1.1, A7). A claim, a case and its record take at most 5 s + 10 s + 5 s =
// 20 s, so 30 s lets the case in flight at a graceful stop finish and record.
const gracefulShutdownTimeout = 30 * time.Second

func init() {
	utilruntimeMust(clientgoscheme.AddToScheme(scheme))
	utilruntimeMust(assaydv1alpha1.AddToScheme(scheme))
	// Registered unconditionally, even where gateway.enabled is false: a scheme
	// entry starts no informer and reads no CRD, and a scheme that depended on a
	// flag would make "the type is unknown" a second, later way for the disabled
	// tier to fail.
	utilruntimeMust(gatewayv1.Install(scheme))
	// The gate branch reads the agents.assayd.dev CRD, uncached by a get, to
	// check that it keeps status.eval's record (design 16 §1.1 step 11).
	// Without the types in the scheme that read fails on every gated Agent,
	// which then holds under EvalRecordUnverifiable for a cause that is not
	// the cluster's.
	utilruntimeMust(apiextensionsv1.AddToScheme(scheme))
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "operator: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		gatewayURL        string
		metricsAddr       string
		probeAddr         string
		leaderElect       bool
		gateCheckTTL      time.Duration
		drainDeadline     time.Duration
		operatorNamespace string
		gateway           controller.GatewayConfig
		ingressPolicy     controller.IngressPolicyConfig
		gatewayPodLabels  string
		operatorPodLabels string
	)
	// The namespace the operator runs in: where the run-namespace binding
	// records live (design 02 A60). Defaults to the ServiceAccount namespace
	// file every Pod mounts; fatal if neither is set, because there is no safe
	// default for where security state goes.
	flag.StringVar(&operatorNamespace, "operator-namespace", saNamespace(),
		"the namespace this operator runs in; run-namespace binding records are kept there "+
			"(design 02 A60). Defaults to the mounted ServiceAccount namespace")
	flag.StringVar(&gatewayURL, "gateway-url", "",
		"base URL of the agentgateway that agent egress traverses, injected into every agent "+
			"workload as ASSAYD_GATEWAY_URL (design 02 §11). Empty — the default — injects nothing, "+
			"because the chart ships no gateway subchart yet and a placeholder address would look "+
			"like an outage rather than an absent tier")
	// Design 03 §3.1: whether anything is emitted at the gateway is DECLARED,
	// never discovered, so that `true` with the CRDs absent can only mean a
	// broken install. P1 ships `false` and these three then decide nothing.
	flag.BoolVar(&gateway.Enabled, "gateway-enabled", false,
		"emit each Agent's serving HTTPRoute into its run namespace, attached to the Gateway named "+
			"by --gateway-name/--gateway-namespace. False — the default and what P1 ships — emits "+
			"NOTHING and puts GovernanceSkipped=GatewayDisabled on every Agent (design 03 §3.1). "+
			"True emits the route and, for API-key Agents, the <agent>-auth policy with a 401 probe "+
			"(auth:none Agents start serving with no policy and no probe). STILL enforces no budget, "+
			"rate limit or tool allowlist")
	flag.StringVar(&gateway.Name, "gateway-name", "",
		"the Gateway an emitted route's parentRef names. Required when --gateway-enabled is set; "+
			"design 07 A5.9's admission policy reserves route authorship by comparing this name")
	flag.StringVar(&gateway.Namespace, "gateway-namespace", "",
		"the namespace the Gateway lives in. This is NOT the namespace the operator runs in — "+
			"design 07 A6.2 measured the route reservation failing open, silently and in the "+
			"permissive direction, when the two were conflated. Required when --gateway-enabled is set")
	flag.StringVar(&gateway.HostnameSuffix, "gateway-hostname-suffix", controller.DefaultGatewayHostnameSuffix,
		"appended to <agent>.<agent-namespace> to form the hostname an emitted route matches. No "+
			"design settles this, so it is assayd's choice and configurable. It is a ROUTING KEY "+
			"matched against the Host header, not an address: nothing here creates DNS for it. It must be a "+
			"lowercase DNS name, because every route's hostname ends in it and the HTTPRoute CRD refuses "+
			"any other; the operator refuses one at startup")
	flag.StringVar(&gateway.ServingURL, "gateway-serving-url", "",
		"base URL of the Gateway's SERVING listener, the one each Agent's <agent>-serving route "+
			"attaches to -- not --gateway-url, which names the egress listener. Design 03 §3.3.3 "+
			"sends the policy compiler's anonymous 401 probe here for API-key Agents. Required when "+
			"--gateway-enabled is set; without it the probe cannot run and no new API-key Agent "+
			"could be published (auth:none Agents need no probe). An Agent with spec.agents is given "+
			"it as ASSAYD_AGENT_GATEWAY_URL, so Agent Pods must reach it too, and changing it restarts "+
			"the Pods of every such Agent. When set it must be an absolute "+
			"http(s) URL naming a host (with an optional port) and nothing else, or the operator "+
			"refuses to start")
	// Design 07 A10: opt-in ingress-only NetworkPolicy.
	flag.BoolVar(&ingressPolicy.Enabled, "ingress-policy-enabled", false,
		"create an ingress-only NetworkPolicy in each run namespace (design 07 A10). Requires "+
			"--gateway-enabled=true and explicit --gateway-pod-labels. When enabled, the policy "+
			"allows ingress only from the Gateway dataplane pods and the operator pods")
	flag.StringVar(&gatewayPodLabels, "gateway-pod-labels", "",
		`non-empty JSON string map of labels selecting the Gateway's serving dataplane Pods (required with --ingress-policy-enabled)`)
	flag.StringVar(&operatorPodLabels, "operator-pod-labels", "",
		`non-empty JSON string map of labels selecting the operator Pods (required with --ingress-policy-enabled)`)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "address the metric endpoint binds to")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "address the probe endpoint binds to")
	flag.BoolVar(&leaderElect, "leader-elect", true,
		"run leader election so only one operator reconciles at a time")
	flag.DurationVar(&gateCheckTTL, "eval-suite-check-interval", 30*time.Second,
		"how long a cached answer to 'is the EvalSuite CRD installed?' may persist "+
			"before the next reconcile re-checks it. This bounds the CACHE, not the "+
			"agent: an Agent nobody touches is not re-reconciled when the answer flips, "+
			"so use `kubectl annotate` or wait for the resync period to pick it up.")

	flag.DurationVar(&drainDeadline, "drain-deadline", controller.DefaultDrainDeadline,
		"how long teardown waits for a deleted Agent's served revisions to drain after the Gateway "+
			"confirms its route withdrawn (design 02 §3.7), from 0 to 1h; 0 turns the wait off. Agent "+
			"Pods get this plus 30 seconds of termination grace")

	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	if err := controller.ValidateDrainDeadline(drainDeadline); err != nil {
		return err
	}
	if operatorNamespace == "" {
		return fmt.Errorf("--operator-namespace is unset and no ServiceAccount namespace file is mounted; " +
			"the run-namespace binding records (design 02 A60) need a home and there is no safe default")
	}

	// Design 07 A10: validate and parse ingress policy configuration.
	if ingressPolicy.Enabled {
		if !gateway.Enabled {
			return fmt.Errorf("--ingress-policy-enabled=true requires --gateway-enabled=true")
		}
		var err error
		ingressPolicy.GatewayPodLabels, err = parseLabels(gatewayPodLabels)
		if err != nil {
			return fmt.Errorf("--gateway-pod-labels: %w", err)
		}
		ingressPolicy.OperatorPodLabels, err = parseLabels(operatorPodLabels)
		if err != nil {
			return fmt.Errorf("--operator-pod-labels: %w", err)
		}
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}

	mgr, err := ctrl.NewManager(cfg, managerOptions(metricsAddr, probeAddr, leaderElect))
	if err != nil {
		return fmt.Errorf("build manager: %w", err)
	}

	// Discovered, not configured. A cached answer expires, and a discovery
	// failure resolves to "installed" so gated agents hold rather than promoting
	// ungated — see EvalSuiteDetector.
	// Bound how long a reconcile can block on discovery. The client default is
	// 32s, which a single-worker controller would wear on every cache miss.
	discoveryCfg := rest.CopyConfig(cfg)
	discoveryCfg.Timeout = 5 * time.Second
	detector, err := controller.NewEvalSuiteDetector(discoveryCfg, gateCheckTTL)
	if err != nil {
		return fmt.Errorf("build eval-suite detector: %w", err)
	}

	// SetupSignalHandler panics if called twice, so it is called once here and
	// the context is shared by the detector and the manager.
	ctx := ctrl.SetupSignalHandler()

	// The uncached reader is what the run-namespace teardown protocol lists
	// with (design 02 A60): a cached list is exactly what it exists to avoid.
	// The label-authority check reads the admission policies uncached too, so
	// no cluster-wide informer on ValidatingAdmissionPolicy is started.
	labelAuthority := controller.LabelAuthorityPresent(mgr.GetAPIReader())
	agents, err := controller.NewAgentReconciler(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetScheme(),
		operatorNamespace, func() bool { return detector.Installed() }, labelAuthority,
		controller.InjectedEnvConfig{GatewayURL: gatewayURL}, gateway)
	if err != nil {
		return fmt.Errorf("build agent reconciler: %w", err)
	}
	// Design 07 A10: wire ingress policy configuration.
	agents.IngressPolicy = ingressPolicy
	agents.DrainDeadline = drainDeadline
	agents.Recorder = mgr.GetEventRecorder("assayd-operator")
	// The startup half of "at startup and before every run-namespace creation"
	// (design 07 A5.9). Not fatal: the policies can arrive after the operator,
	// and every reconcile re-checks; but a fleet that cannot place a single
	// workload should say so in the first log line, not in N conditions.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		ok, err := labelAuthority(ctx)
		switch {
		case err != nil:
			ctrl.Log.Error(err, "could not check the label-reserving admission policies (design 07 A5.9)")
		case !ok:
			ctrl.Log.Info("the label-reserving admission policies are not installed; no run namespace "+
				"will be created and every Agent will report RunNamespaceUnavailable=LabelAuthorityAbsent "+
				"until they are", "policies", []string{controller.NamespaceLabelPolicyName, controller.GatewayRoutePolicyName})
		}
		return nil
	})); err != nil {
		return fmt.Errorf("add startup check: %w", err)
	}
	// Design 32: the cluster's token issuer and public keys. Set before
	// SetupWithManager, which subscribes the Agents to their changes.
	if gateway.Enabled {
		keys, err := newToolCallerKeyReader(cfg)
		if err != nil {
			return err
		}
		if err := mgr.Add(keys); err != nil {
			return fmt.Errorf("register tool caller key reader: %w", err)
		}
		agents.ToolCallerKeys = keys
	}
	if err := agents.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("register agent reconciler: %w", err)
	}
	// The eval controller (design 16 §1.1): a second controller in this
	// manager, with its own work queue and two workers, so that a slow
	// candidate delays only other evals and never another Agent's reconcile.
	// It shares the Agent reconciler's EvalSuite detector and Gateway, and
	// reads the Agent live through the manager's uncached reader.
	if err := registerEvalController(mgr, func() bool { return detector.Installed() }, gateway); err != nil {
		return err
	}

	// Design 30: tool attestation runnable (only when gateway is enabled).
	// Wire the same instance to the agent reconciler, so they share attestation state.
	if gateway.Enabled {
		attest, err := registerToolAttestationRunnable(mgr, operatorNamespace, gateway)
		if err != nil {
			return err
		}
		agents.ToolAttestation = attest
	}

	// Liveness is "the process is alive"; readiness must mean "this process is
	// actually reconciling". healthz.Ping for readiness returns nil
	// unconditionally, so an operator that cannot acquire its lease — or whose
	// cache never syncs — would report Ready and reconcile nothing forever, which
	// is precisely the silence NFR-8 forbids.
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("reconciling", func(_ *http.Request) error {
		select {
		case <-mgr.Elected():
			return nil
		default:
			return fmt.Errorf("not reconciling: leader election has not completed. " +
				"If this persists, check that the operator's ClusterRole grants " +
				"coordination.k8s.io/leases — a forbidden lease is retried forever rather " +
				"than reported")
		}
	}); err != nil {
		return fmt.Errorf("add ready check: %w", err)
	}

	ctrl.Log.Info("starting agent-operator",
		"leaderElection", leaderElect, "evalSuiteCheckInterval", gateCheckTTL, "drainDeadline", drainDeadline,
		"gatewayEnabled", gateway.Enabled, "gateway", gateway.Namespace+"/"+gateway.Name)
	if err := mgr.Start(ctx); err != nil {
		return fmt.Errorf("manager exited: %w", err)
	}
	return nil
}

// registerEvalController builds and registers the eval controller on the
// manager (design 16 §1.1). A binary that built only the Agent reconciler
// would hold every gated candidate at EvalRunning with nothing running.
func registerEvalController(mgr ctrl.Manager, evalSuiteInstalled func() bool, gateway controller.GatewayConfig) error {
	evals, err := controller.NewEvalReconciler(mgr.GetClient(), mgr.GetAPIReader(),
		evalSuiteInstalled, gateway)
	if err != nil {
		return fmt.Errorf("build eval controller: %w", err)
	}
	if err := evals.SetupWithManager(mgr); err != nil {
		return fmt.Errorf("register eval controller: %w", err)
	}
	return nil
}

// managerOptions is the manager's configuration, split out of run so a unit
// test can read what the binary actually passes (design 16 §1.1 T39).
func managerOptions(metricsAddr, probeAddr string, leaderElect bool) ctrl.Options {
	shutdown := gracefulShutdownTimeout
	return ctrl.Options{
		// ConfigMaps and Secrets are read UNCACHED, and the reason is not performance.
		//
		// A cached client LISTs and WATCHes every object of a type it serves, cluster
		// wide, the first time one is read — so resolving one Agent's env source
		// would put a plaintext copy of every Secret in the cluster into this
		// process's memory. For a feature whose whole argument is that a leaked copy
		// of a Secret's bytes is a cost worth bounding, caching all of them is the
		// larger version of the same mistake, and an OOM risk besides.
		//
		// It also removes a correctness trap: finalize lists material and releases
		// the finalizer when it sees none. A cache that has not yet observed a copy
		// created moments earlier makes that sweep a no-op, the Agent disappears, and
		// nothing collects the copy afterwards because every remaining path keys on
		// the UID of an Agent that no longer exists.
		// Namespaces are uncached too: the run-namespace protocol compares a
		// namespace's UID against its binding record on every reconcile, and a
		// comparison against a cached object that a recreate has already replaced
		// is no proof at all (design 02 A60/A61).
		Client: client.Options{Cache: &client.CacheOptions{
			DisableFor: []client.Object{&corev1.ConfigMap{}, &corev1.Secret{}, &corev1.Namespace{}},
		}},
		// Pods are cached, and only those of revision Deployments, stripped to
		// what the status can name (design 02 A94).
		Cache:                  cache.Options{ByObject: map[client.Object]cache.ByObject{&corev1.Pod{}: controller.PodCache()}},
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "agent-operator.assayd.dev",
		// Release the lease on graceful shutdown so a rolling update does not wait
		// out the full lease duration before the new pod can reconcile.
		LeaderElectionReleaseOnCancel: true,
		// How long the manager waits, after cancelling the reconcile context,
		// for reconciles in flight. Set explicitly although it equals
		// controller-runtime's default: design 16 A7 bounds an eval case in
		// flight at 20 s and needs that bound to rest on this line, not on a
		// library default that could move unnoticed. The kubelet's bound on
		// the same wait is the chart's terminationGracePeriodSeconds, which
		// test/chart holds at 25 s or more (T38).
		GracefulShutdownTimeout: &shutdown,
	}
}

// saNamespace reads the namespace the kubelet projects for every Pod, or "".
func saNamespace() string {
	b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func utilruntimeMust(err error) {
	if err != nil {
		panic(fmt.Sprintf("operator: register scheme: %v", err))
	}
}

// registerToolAttestationRunnable builds and registers the tool attestation
// runnable on the manager (design 30). The runnable verifies the tool admission
// policies and manages the attestation token. Returns the runnable so the caller
// can wire it to the AgentReconciler.
func registerToolAttestationRunnable(mgr ctrl.Manager, operatorNamespace string,
	gateway controller.GatewayConfig) (*controller.ToolAttestationRunnable, error) {
	verifier := controller.NewToolAuthorityVerifier(mgr.GetAPIReader(), gateway, operatorNamespace)
	attest := controller.NewManagedToolAttestationRunnable(
		mgr.GetClient(), mgr.GetAPIReader(), operatorNamespace, gateway, verifier)
	if err := mgr.Add(attest); err != nil {
		return nil, fmt.Errorf("register tool attestation runnable: %w", err)
	}
	return attest, nil
}

// newToolCallerKeyReader reads the cluster's token issuer and public keys from
// the API server the operator already talks to (design 32).
func newToolCallerKeyReader(cfg *rest.Config) (*controller.ToolCallerKeyReader, error) {
	clients, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("build client for the cluster's token keys: %w", err)
	}
	return controller.NewToolCallerKeyReader(func(ctx context.Context, path string) ([]byte, error) {
		return clients.RESTClient().Get().AbsPath(path).DoRaw(ctx)
	}), nil
}

// parseLabels validates a non-empty JSON label map without interpreting label
// keys or values as selector syntax. An empty selector would allow every Pod.
func parseLabels(s string) (map[string]string, error) {
	var raw map[string]*string
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("expected a non-empty JSON string map: %w", err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("expected a non-empty JSON string map")
	}
	result := make(map[string]string, len(raw))
	for key, value := range raw {
		if value == nil {
			return nil, fmt.Errorf("label %q has a null value; expected a string", key)
		}
		result[key] = *value
	}
	if _, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{MatchLabels: result}); err != nil {
		return nil, err
	}
	return result, nil
}
