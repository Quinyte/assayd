// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package controller holds the agent-operator's reconcilers.
//
// Design 02 §4 states the loop; this file implements the slice that needs no
// other assayd component: observe → compute the desired revision → materialize
// its workload → track rollout state → report conditions and phase.
//
// Deliberately absent, because the components do not exist yet: card fetch and
// directory registration (§3.4), identity wiring (§3.5), the gateway handoff
// (§3.6), and gate-controller signals (§3.3 step 3). Each is a named seam here
// rather than a silent gap — see the Held phase and GatesSkipped below.
package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/revision"
)

const (
	// LabelAgent and LabelRevision let the operator find the workloads it owns
	// without trusting names, and let a human find them with kubectl.
	LabelAgent    = compiler.LabelAgent
	LabelRevision = "assayd.dev/revision"

	// Finalizer gates the ordered teardown of §3.7. The teardown steps that need
	// the gateway and directory are not implemented; the finalizer is installed
	// now so that agents created today do not need a migration to acquire it.
	Finalizer = "assayd.dev/agent-teardown"

	// CondReasonActiveServiceUnaddressable reports a present Service at the
	// active revision without a usable ClusterIP. The operator converges only
	// the desired revision, so it reports but does not repair this Service
	// while the desired revision differs (design 02 §5, A77 and A86).
	CondReasonActiveServiceUnaddressable = "ActiveRevisionServiceUnaddressable"

	// CondReasonServiceReplaceFailed names a replace that did not complete: the
	// operator could not repair its revision Service in place and could not put
	// a replacement in its stead (design 02 §3.2, A77).
	//
	// It is its own reason because the state is worse than the one it came
	// from. The serving route's backendRef names the Service by NAME, so the
	// window between the delete and the create is a window in which somebody
	// else can take that name — and the pass that says nothing here is the one
	// that leaves a published route pointing at a stranger's object while the
	// Agent reads Ready=True.
	CondReasonServiceReplaceFailed = "RevisionServiceReplaceFailed"

	// CondReasonServiceReplaceHeld names an Agent whose revision Service this
	// operator could not repair in place, already replaced once, and will not
	// replace again inside ServiceReplaceCooldown (design 02 §3.2, A77).
	//
	// It names the HOLD, not the shape, because the shape alone no longer
	// stops anything: an unrepairable Service is deleted and recreated. What an
	// operator needs to know when they see this is that the repair already ran
	// and did not stick. An earlier cut refused four shapes under
	// "RevisionServiceNotRendered"; three of those are converged and the fourth
	// is replaced, so a reason covering the class would name a rule that no
	// longer exists. Rule 8 is about naming the real cause.
	CondReasonServiceReplaceHeld = "RevisionServiceReplaceHeld"

	// CondReasonServiceNotRecorded names a revision Service that cannot be
	// repaired in place and whose UID is not the one status.revisionServices
	// records for its revision, so this operator cannot establish that it
	// created it and will not delete it (design 02 §3.2, A77).
	CondReasonServiceNotRecorded = "RevisionServiceNotRecorded"

	// CondReasonServiceUnreadable names a revision Service this operator could
	// not read, for a reason that is not "it does not exist" and not one a
	// retry fixes — most often its own RBAC. Nothing is written and the Service
	// is not at fault (design 02 §3.2, A77).
	CondReasonServiceUnreadable = "RevisionServiceUnreadable"

	// CondReasonServiceRecordNotKept names a revision Service that cannot be
	// repaired in place, has no record, and never will: the installed Agent
	// CRD predates status.revisionServices and prunes it without an error, so
	// the operator can neither record a Service nor, therefore, replace one
	// (design 02 §3.2, A77).
	CondReasonServiceRecordNotKept = "RevisionServiceRecordNotKept"

	// CondReasonToolCallerAccountNotOwned names a ServiceAccount under the name
	// an Agent with callerAuth or spec.agents runs as, that the operator did not
	// create for it. The revision's Pods are not created: they would act as
	// somebody else's identity (designs 32 and 37).
	CondReasonToolCallerAccountNotOwned = "ToolCallerServiceAccountNotOwned"

	// DefaultRevisionHistoryLimit is the number of revisions retained IN ADDITION
	// TO the active one and any in-flight candidate (design 02 §3.3). Counting
	// them inside the limit would let a rollout garbage-collect its own rollback
	// target, destroying the instant-rollback property ADR-0019 exists for.
	DefaultRevisionHistoryLimit = 2

	// maxSupersededCandidates matches the CRD's MaxItems on the same field. The
	// API server would reject a longer list, so the operator must trim rather than
	// discover the cap at write time.
	maxSupersededCandidates = 10
)

// AgentReconciler reconciles an Agent toward its desired revision.
type AgentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// EvalSuiteInstalled reports whether the EvalSuite CRD is present. Design 02
	// §3.3 makes gating conditional on it: on a core-only install rollouts
	// proceed with a loud GatesSkipped rather than blocking forever on a
	// controller that was never installed.
	//
	// UNSET MEANS "ASSUME INSTALLED", which holds. The previous default returned
	// false, so an unwired reconciler promoted everything through declared gates
	// while asserting a CRD check it never performed. A default on a safety hook
	// must fail in the recoverable direction: holding is recoverable, ungated
	// promotion is not. Prefer NewAgentReconciler, which refuses to construct one
	// without the hook.
	EvalSuiteInstalled func() bool

	// OperatorNamespace is where the binding records live (design 02 A60) and
	// whose UID is the install identity stamped on run namespaces. Required.
	OperatorNamespace string
	// Reader is the UNCACHED reader the run-namespace protocol's live lists
	// use. In envtest the client itself is uncached and this may be nil.
	Reader client.Reader
	// LabelAuthorityPresent reports whether design 07 A5.9's admission
	// policies exist. The operator fail-closes without them. Required; see
	// LabelAuthorityPresent for the production adapter.
	LabelAuthorityPresent func(context.Context) (bool, error)
	// CardFetchTimeout bounds one card fetch. Zero means
	// DefaultCardFetchTimeout, which is sized for a cold in-cluster lookup;
	// envtest sets it short because there is no cluster network there to wait for.
	CardFetchTimeout time.Duration
	// CardClient fetches the agent card (§3.4). Injected so a test can supply a
	// transport; nil means cardHTTPClient, which follows no redirect and takes
	// no proxy from the environment.
	CardClient interface {
		Do(*http.Request) (*http.Response, error)
	}
	// InjectedEnv is what the operator knows and an Agent does not: the cluster's
	// gateway address, and in time the KG and task-store coordinates. Operator
	// configuration, so one cluster has one answer (A65).
	InjectedEnv InjectedEnvConfig
	// Gateway is `gateway.enabled` and the Gateway a serving route attaches to
	// (design 03 §3.1: declared, never discovered). Zero value — disabled — is
	// what P1 ships, and NewAgentReconciler refuses an enabled one that names no
	// Gateway.
	Gateway GatewayConfig
	// IngressPolicy is the design 07 A10 opt-in ingress-only NetworkPolicy
	// configuration. Zero value — disabled — is the default, and enabling
	// requires gateway.enabled=true and explicit non-empty GatewayPodLabels.
	IngressPolicy IngressPolicyConfig
	// AuthProbe sends `Create`'s anonymous probe (design 03 §3.3.3). Nil means
	// the HTTP probe to Gateway.ServingURL; envtest injects §8.1's oracle.
	AuthProbe AuthProber
	// ToolAttestation is the tool attestation interface (design 30). It verifies
	// the admission authority and provides the attestation token. Production wires
	// the ToolAttestationRunnable; tests inject a fake with controllable state.
	// Nil means tool attestation is disabled (no token check, Backend labels not verified).
	ToolAttestation ToolAttester
	// ToolCallerKeys serves the cluster's token issuer and public keys (design
	// 32). Nil means none can be read, so an Agent whose tool binding sets
	// callerAuth gets no tool route.
	ToolCallerKeys ToolCallerKeys
	// AuthDeadline is the `-auth` transaction's deadline. Zero means
	// AuthTransactionDeadline, the design's constant; only tests set it.
	AuthDeadline time.Duration
	// NackPageSize and NackMaxPages bound the NACK Events one pass reads.
	// Zero means nackPageSize and maxNackPages; envtest sets them small so the
	// page loop and the cap can be pinned.
	NackPageSize int
	NackMaxPages int
	// EvalRecordCheckTTL is how long the gate branch reuses its check that the
	// installed Agent CRD keeps the eval record. Zero means
	// DefaultEvalRecordCheckTTL.
	EvalRecordCheckTTL time.Duration
	// DrainDeadline bounds how long teardown waits for a served revision's
	// Pods to exit after the Gateway confirms the route withdrawn (design 02
	// §3.7, A88). The pod template's grace is this plus 30 seconds. Zero turns
	// the wait off; the operator binary sets `--drain-deadline`, whose default
	// is DefaultDrainDeadline.
	DrainDeadline time.Duration
	// Recorder emits teardown's Warning Events DrainDeadlineExceeded and
	// FinalizationStalled, and ToolNameCollision where an Agent lets go of a
	// tool route's name that someone else's object holds. Nil emits none.
	Recorder events.EventRecorder
	// DrainClock is teardown's clock for the drain deadline and the stall
	// bound. Nil is time.Now; a test sets it to move past either without
	// waiting, since the API server stamps the timestamps both are measured
	// from.
	DrainClock func() time.Time

	installMu  sync.Mutex
	installUID string
	// runNamespaceLocks serializes the writers of one binding record within
	// this process; see lockRunNamespace.
	runNamespaceLocks sync.Map
	// keySourcePruneLogged holds the keys of Agents whose pruned
	// status.auth.keySourceEmpty this process has already logged at the
	// default level, so that an old CRD logs once per Agent and not on every
	// pass (design 03 A87). An entry lives only while its Agent's claim does:
	// writeStatus deletes it on any write whose status does not claim an empty
	// key source, and Reconcile deletes it when the Agent is gone, so the map
	// is bounded by the Agents currently claiming one, and an Agent whose keys
	// are restored and then lost again logs again.
	keySourcePruneLogged sync.Map
	// evalRecord caches the schema check's last answer (design 16 §1.1 step 11).
	evalRecord evalRecordCheck
	// drainEvents holds the Events this process has emitted, so each is emitted
	// once per change of reason (design 02 §3.7 and A89).
	drainEvents sync.Map
	// noLeftAgentsRoute holds the Agents for which no agents route of an earlier
	// Agent of the same name was found, so that each is looked for once.
	noLeftAgentsRoute sync.Map
}

// NewAgentReconciler builds a reconciler with its dependencies stated, so that
// wiring a manager cannot silently decide ADR-0006's fate by omission.
func NewAgentReconciler(c client.Client, reader client.Reader, scheme *runtime.Scheme,
	operatorNamespace string, evalSuiteInstalled func() bool,
	labelAuthority func(context.Context) (bool, error), injected InjectedEnvConfig,
	gateway GatewayConfig) (*AgentReconciler, error) {
	switch {
	case c == nil:
		return nil, fmt.Errorf("agent reconciler: client is required")
	case reader == nil:
		return nil, fmt.Errorf("agent reconciler: an uncached reader is required — the run-namespace " +
			"teardown protocol (design 02 A60) lists live, and a cached list is what it exists to avoid")
	case scheme == nil:
		return nil, fmt.Errorf("agent reconciler: scheme is required")
	case operatorNamespace == "":
		return nil, fmt.Errorf("agent reconciler: operatorNamespace is required — the run-namespace " +
			"binding records live there (design 02 A60) and there is no safe default")
	case evalSuiteInstalled == nil:
		return nil, fmt.Errorf("agent reconciler: evalSuiteInstalled is required — " +
			"whether the EvalSuite CRD is present decides whether rollouts are eval-gated " +
			"(ADR-0006), and it must be an explicit decision rather than a zero value")
	case labelAuthority == nil:
		return nil, fmt.Errorf("agent reconciler: labelAuthority is required — without design 07 A5.9's " +
			"admission policies the assayd.dev namespace labels are forgeable, and whether they are " +
			"installed must be checked rather than assumed")
	case gateway.Enabled && gateway.Name == "":
		return nil, fmt.Errorf("agent reconciler: --gateway-enabled is set and --gateway-name is empty; " +
			"a route's parentRef must name the Gateway it attaches to, and design 07 A5.9's admission " +
			"policy reserves authorship by comparing that very name")
	case gateway.Enabled && gateway.Namespace == "":
		return nil, fmt.Errorf("agent reconciler: --gateway-enabled is set and --gateway-namespace is " +
			"empty. It is NOT the operator's namespace: design 07 A6.2 measured the route reservation " +
			"failing open — silently, in the permissive direction — when the two were conflated, so " +
			"there is no safe default to infer here")
	case gateway.Enabled && gateway.HostnameSuffix == "":
		return nil, fmt.Errorf("agent reconciler: --gateway-enabled is set and --gateway-hostname-suffix " +
			"is empty; a route with no hostname matches every request on the listener, so every Agent " +
			"would answer for every other")
	case gateway.Enabled && len(utilvalidation.IsDNS1123Subdomain(gateway.HostnameSuffix)) > 0:
		return nil, fmt.Errorf("agent reconciler: --gateway-hostname-suffix %q is not a lowercase DNS "+
			"subdomain (%s). Every emitted route's hostname ends in it, and the HTTPRoute CRD refuses a "+
			"hostname that is not lowercase, so every route write would fail while the operator reported "+
			"itself started. Use lowercase letters, digits, '-' and '.', such as %q",
			gateway.HostnameSuffix, strings.Join(utilvalidation.IsDNS1123Subdomain(gateway.HostnameSuffix), "; "),
			suffixHint(gateway.HostnameSuffix))
	}
	// Required whenever the compiler runs (design 03 §3.3.3), and it runs
	// whenever the gateway is enabled: every new Agent's route is published only
	// after a probe sent here gets 401, so an unset flag would hold every new
	// Agent unpublished. The form is checked whenever it is set.
	if gateway.Enabled && gateway.ServingURL == "" {
		return nil, fmt.Errorf("agent reconciler: --gateway-enabled is set and --gateway-serving-url " +
			"is empty. The policy compiler runs whenever the gateway is enabled, and it publishes a " +
			"new Agent's route only after an anonymous request to the Gateway's serving listener " +
			"gets 401 (design 03 §3.3.3), so without the listener's address no new Agent could " +
			"ever be published")
	}
	if gateway.ServingURL != "" {
		if err := ValidateGatewayServingURL(gateway.ServingURL); err != nil {
			return nil, fmt.Errorf("agent reconciler: --gateway-serving-url: %w", err)
		}
	}
	return &AgentReconciler{Client: c, Reader: reader, Scheme: scheme, OperatorNamespace: operatorNamespace,
		EvalSuiteInstalled: evalSuiteInstalled, LabelAuthorityPresent: labelAuthority,
		InjectedEnv: injected, Gateway: gateway}, nil
}

// installIdentity is the operator namespace's UID, stamped on run namespaces
// as assayd.dev/owned-by. Observability only, never evidence.
func (r *AgentReconciler) installIdentity(ctx context.Context) (string, error) {
	r.installMu.Lock()
	defer r.installMu.Unlock()
	if r.installUID != "" {
		return r.installUID, nil
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: r.OperatorNamespace}, &ns); err != nil {
		return "", fmt.Errorf("read the operator's namespace %s: %w", r.OperatorNamespace, err)
	}
	r.installUID = string(ns.UID)
	return r.installUID, nil
}

// +kubebuilder:rbac:groups=assayd.dev,resources=agents,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=assayd.dev,resources=agents/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=assayd.dev,resources=agents/finalizers,verbs=update
// The gate branch reads a gated Agent's EvalSuite uncached, one get by name
// (design 16 §1.1); it never lists or watches suites, and never writes one.
// +kubebuilder:rbac:groups=assayd.dev,resources=evalsuites,verbs=get
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// Teardown judges each served revision by the shortest grace among the
// ReplicaSets its Deployment owns (design 02 §3.7, A88): read-only, live.
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list
// HTTPRoutes, in the run namespace, attaching to the assayd Gateway.
//
// Design 07 A5.7's RBAC table lists none of the gateway kinds and says so —
// "the ClusterRole today grants none of these. They land with the A42
// implementation" — and A42 has landed. Measured on a live cluster before this
// marker existed: the admission policy correctly PERMITTED the operator to
// author a route (design 07 A5.9 names its ServiceAccount) and the API server
// then refused it for want of RBAC. The two halves of the design had never both
// been implemented, so neither half was wrong and the path did not work.
//
// Only `httproutes`, and only the verbs the emitter calls: get, list and watch
// through the cache, create, update, delete. A verb granted ahead of the code
// that calls it is standing privilege with no consumer, and the same rule
// removed `patch` and `httproutes/status: get` here (design 07 A6.11), which
// were granted with A6 and never called. The operator now reads route status
// while a `Create` or `Lock` is in flight (routeConverged, in authtxn.go), but
// status comes back on the route's own `get`, so the /status subresource still
// needs no grant.
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch;create;update;delete
// The per-Agent `<agent>-auth` AgentgatewayPolicy (design 03 §1.1), by the same
// rule: listed and watched through the cache, read live by the transaction,
// the finalizer and the NACK mapping (`get`: the client does not cache
// unstructured objects), written by the `Create` transaction (`create`,
// `update`), and deleted by the finalizer after the route. Never `patch`: the
// compiler writes by create/update over owned fields, not server-side apply
// (design 03 §3.2). No AgentgatewayBackend grant at all: nothing reads or
// writes one.
//
// The NACK Events' `list` and `watch` are NOT a marker. A marker grants them in
// every namespace, and the watch is in the Gateway's alone, so the chart
// renders them as a Role there (charts/assayd/templates/rbac.yaml).
// +kubebuilder:rbac:groups=agentgateway.dev,resources=agentgatewaypolicies,verbs=get;list;watch;create;update;delete

// Services are per revision and share the workload's name shape; the operator
// creates one with each revision and collects it when that revision leaves the
// retained set, so it needs delete as well as create.
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// Designs 32 and 37: an Agent whose tool binding sets callerAuth, or that sets
// spec.agents, runs as a ServiceAccount of its own in its run namespace. RBAC
// cannot bound a dynamic name, so the verbs are cluster-wide; the code creates
// only assayd-agent-<name> and deletes only one that carries the Agent's UID.
// Never `update`, and never `serviceaccounts/token`: the operator does not hold
// an Agent's token.
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;create;delete
// The cluster's token issuer and public keys, for the policy that checks those
// tokens (design 32).
// +kubebuilder:rbac:urls=/.well-known/openid-configuration;/openid/v1/jwks,verbs=get
// Leader election. Without these the elector retries a forbidden lease forever:
// the pod runs, reports Ready, and reconciles nothing — the silence NFR-8 forbids.
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch
// Events are the durable record design 02 §3.3 promises for a superseded
// candidate; status is the convenience and is capped.
// A20: the revision identity covers the resolved CONTENT of every referenced
// env source, so the operator must read them. `get` only — it never writes a
// user's ConfigMap or Secret, and the copies A35 will create live under names
// this operator owns.
// `create` and `delete` are for A35's revision-scoped copies and A56's sweep,
// NOT for the user's objects — the operator never writes a source. The marker
// cannot express that distinction, so §6 states it and the material code is the
// only caller: everything it creates or deletes is named
// `<agent>-<revision>-env-<n>`, or as ToolMaterialName names a tool intent, and
// verified before deletion (A57).
// `update` is for the binding record's compare-and-swap (A60) and for A57's
// metadata repair, which called Update without the grant — Forbidden on a real
// cluster, green in envtest, which runs as admin (design 07 A5.7).
// +kubebuilder:rbac:groups="",resources=configmaps;secrets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// Why a revision's Pods do not start (A94). list and watch are all the informer
// needs. RBAC cannot select by label, so this covers every Pod in the cluster;
// PodCache is what narrows it.
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// A42/A60: the operator creates, labels and — when the last Agent of a source
// namespace goes — deletes run namespaces. RBAC cannot bound a dynamic name, so
// every write verb here is cluster-wide; the code writes only to a namespace
// whose name has the assayd-run- shape AND whose UID the binding record
// vouches for (design 07 A5.7). A real escalation, named rather than buried.
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;delete
// ResourceQuota and LimitRange are mirrored from the source namespace into the
// run namespace (A60); mirrors are named assayd-mirror-<name> and only those are
// ever written or deleted.
// +kubebuilder:rbac:groups="",resources=resourcequotas;limitranges,verbs=get;list;watch;create;update;delete
// The operator checks that design 07 A5.9's label-reserving policies exist
// before creating a run namespace, and fail-closes if they do not.
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get
// Discovery of whether the EvalSuite CRD is installed decides whether rollouts
// are eval-gated (ADR-0006), so the operator must be able to see CRDs. The gate
// branch's schema check also gets the agents.assayd.dev CRD by name, uncached,
// to confirm it keeps status.eval's record (design 16 §1.1 step 11).
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch

func (r *AgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	logger := log.FromContext(ctx)
	var toolRetry bool
	var intentRecheck time.Duration
	defer func() {
		// Bound a tool-only retry without replacing a shorter A2A requeue or
		// interfering with controller-runtime's normal A2A error backoff.
		if toolRetry && reconcileErr == nil {
			result.RequeueAfter = earliest(result.RequeueAfter, 5*time.Second)
		}
		if reconcileErr == nil {
			result.RequeueAfter = earliest(result.RequeueAfter, intentRecheck)
		}
	}()

	var agent assaydv1alpha1.Agent
	if err := r.Get(ctx, req.NamespacedName, &agent); err != nil {
		if apierrors.IsNotFound(err) {
			r.keySourcePruneLogged.Delete(req.NamespacedName)
		}
		// A deleted Agent is not an error. Its workloads and material do NOT go
		// with it by ownerReference — they live in the run namespace (A42) and a
		// cross-namespace owner is treated as absent — so the finalizer below is
		// the only thing that collects them, and it has run by the time the
		// object is gone.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !agent.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &agent)
	}

	if !containsString(agent.Finalizers, Finalizer) {
		// A merge patch on metadata.finalizers, never a typed Update. A typed
		// round-trip adds `card: {}` and `runtime.resources: {}` to a spec written
		// without them, so spec changes, CRD validation ratcheting stops exempting
		// it, and a rule the stored object predates refuses the write: an Agent
		// stored with spec.budget before ADR-0034 B2 could never get its
		// finalizer (design 03 §3.1). The optimistic lock keeps the conflict
		// check Update had, so replacing the list cannot drop another writer's
		// finalizer.
		base := agent.DeepCopy()
		agent.Finalizers = append(agent.Finalizers, Finalizer)
		if err := r.Patch(ctx, &agent, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer to %s: %w", req.NamespacedName, err)
		}
		// Requeue explicitly rather than relying on our own write producing a watch
		// event: finalizers are metadata and do not bump metadata.generation, so
		// adding a GenerationChangedPredicate later would strand every new Agent here.
		return ctrl.Result{Requeue: true}, nil
	}

	status := agent.Status.DeepCopy()
	conds := newConditionSet(agent.Generation)

	// Design 02 A86: seed a stored Progressing=True/CandidateMaterialUnavailable
	// as False/CandidateMaterialHoldNotReasserted IMMEDIATELY after newConditionSet.
	// This must run before any early exit (external, unresolved sources, etc.) so
	// that a revert or spec change that takes a different path clears the stale hold.
	// A fresh hold or rollout report overrides this default.
	seedCandidateMaterialHold(&agent, conds)
	// Design 38: likewise a stored Progressing that names a refused pin.
	seedRefusedPinProgressing(&agent, conds)
	// A94: and a sentence saying why Pods do not start, which the rollout step
	// writes again while it is true.
	seedStartCause(&agent, conds)

	// Withdraw using the recorded publication before trying to resolve the
	// next revision's material. That revision may never become materializable.
	tools := newToolPass(&agent)
	toolRetry = tools.revoke(ctx, r, status, conds)
	// The agents route likewise: a caller removed from the list is refused even
	// while the rest of the spec cannot be resolved (design 37).
	toolRetry = r.checkAgentCallers(ctx, &agent, status, conds) || toolRetry

	// An external agent runs elsewhere: there is no workload to materialize. The
	// rest of its lifecycle (OAuth client, card fetch, gateway route) belongs to
	// components that do not exist yet, so it is held rather than pretended Ready.
	if agent.Spec.External != nil {
		return r.reconcileExternal(ctx, &agent, status, conds)
	}

	if agent.Spec.Runtime == nil {
		// Admission requires exactly one of runtime/external, and spec is now
		// required — but an operator must not panic on an object it was handed,
		// whatever admission did or did not run when it was created.
		return ctrl.Result{}, r.reportUnreconcilable(ctx, &agent, status, conds)
	}

	desired, desiredDigest, specDigest, buffers, res, stop, err := r.phaseRevisionDigest(ctx, &agent, status, conds)
	if stop {
		return res, err
	}
	logger = logger.WithValues("revision", desired)

	// The assessors run BEFORE anything can return early. A pass that exits
	// without them merges a condition set that never saw them, and because owned
	// conditions are non-sticky, merge() then CLEARS every one — so entering the
	// terminal collision state below used to retract SandboxDowngraded,
	// GatesSkipped and SandboxDowngraded on an agent that is more
	// degraded, not less.
	gating := r.gateModeOf(&agent)
	r.assessGates(&agent, gating, conds, desired, desiredDigest)
	r.assessSandbox(&agent, conds)
	r.assessTaskState(&agent, status, conds)
	r.assessGovernance(conds, status)
	assessImageSignature(&agent, conds)
	// Design 03 A75: the last pass's hold and W1, which only the -auth step
	// derives, so that a pass returning before it does not clear them.
	r.seedStoredAbove(&agent, status, conds)

	runNS, res, stop, err := r.phaseRunNamespace(ctx, &agent, status, conds)
	if stop {
		return res, err
	}

	// Design 30 Hook B: reconcile tool routes after ensureRunNamespace succeeds.
	// It stages the route PREPARED, writes the policy, and adds backendRefs when
	// status tuples pass, attestation is effective, the Backend verifies, and no
	// conflict blocks it.
	if r.Gateway.Enabled {
		toolRetry = tools.publish(ctx, r, runNS, gating == gateEnforced, status, conds) || toolRetry
	}

	owned, err := r.ownedWorkloads(ctx, &agent, runNS)
	if err != nil {
		return ctrl.Result{}, err
	}

	pin, pinWhy, res, stop, err := r.phaseReleasePin(ctx, &agent, status, conds, runNS, gating, specDigest)
	if stop {
		return res, err
	}
	if pin != nil {
		// The pinned revision's material was written when it was minted and is
		// immutable, so nothing is re-resolved here. That is the property under
		// source drift: re-resolving would read the CHANGED ConfigMap and either
		// collide with the immutable copy or serve bytes the revision was never
		// evaluated with.
		desired, desiredDigest = pin.Revision, pin.Digest
		logger = logger.WithValues("revision", desired, "pinned", true)
	}

	// STATUS is the authority on which revision a name belongs to, and it is
	// checked before the workload is touched.
	//
	// The first version of this guard read a assayd.dev/revision-digest annotation
	// off the Deployment. That closed the collision against an agents/update
	// principal and left it wide open to a WEAKER one: anyone with
	// deployments/patch could set the annotation to the digest of the spec they
	// were about to write — a pure function of that spec, no secret — or simply
	// delete it, which the adoption rule blessed. Either way the operator itself
	// installed the attacker's image on the gated revision, and unlike a raw
	// image patch it survived drift correction. The guard was defeatable by the
	// same principal the drift-correction block exists to defeat.
	//
	// status.activeRevisionDigest is on the status subresource, under separate
	// RBAC, and is written only here. The annotation is kept as corroboration.
	if c := collisionAgainstStatus(status, desired, desiredDigest); c != nil {
		return ctrl.Result{}, r.reportCollision(ctx, &agent, status, conds, c)
	}

	// A new generation supersedes an in-flight candidate (§3.3). At most one
	// candidate is ever in flight; the abandoned one is recorded so the
	// transition is auditable rather than silent.
	if status.CandidateRevision != "" && status.CandidateRevisionDigest != desiredDigest {
		status.SupersededCandidates = appendSuperseded(status.SupersededCandidates,
			status.CandidateRevision+"@"+status.CandidateRevisionDigest)
		logger.Info("superseding in-flight candidate",
			"superseded", status.CandidateRevision, "candidate", desired)
		status.CandidateRevision, status.CandidateRevisionDigest = "", ""
	}

	material, res, stop, err := r.phaseMaterial(ctx, &agent, status, conds, runNS, pin,
		desired, desiredDigest, buffers)
	if stop {
		return res, err
	}

	// A PINNED revision's workload and Service are not re-rendered. This is the
	// difference between selecting a release and recomputing one, and getting it
	// wrong was a BLOCKER (reviews/02-step2-fable-review.md T7): both renderers
	// read agent.Spec, so a pin only redirected which NAME was written while
	// the pod template still came from the current spec. Measured: pin R1
	// after an image change and R1's Deployment ran R2's image, stamped with R1's
	// digest — the annotation that exists to prove which projection a workload
	// came from certifying the opposite, and the collision guard defending it on
	// the next pass.
	//
	// The retained objects already hold that revision's rendering, and the pin
	// resolved against that very Deployment, so they exist by construction.
	// Leaving them alone IS the rollback.
	//
	// The cost is stated rather than hidden, and is in §5: while pinned, this
	// revision's workload is NOT drift-corrected. The operator cannot converge
	// what it has no record of — rebuilding R1's pod template needs R1's spec,
	// and status.revisions[] is not on the CRD. Correcting it from the current
	// spec is exactly the defect above.
	windowRefused := make(windowRefusals)
	res, stop, err = r.phaseWorkload(ctx, &agent, status, conds, runNS, pin, desired, desiredDigest, material, windowRefused)
	if stop {
		return res, err
	}
	intentRecheck = res.RequeueAfter

	res, stop, err = r.phaseService(ctx, &agent, status, conds, runNS, pin, desired, desiredDigest)
	if stop {
		return res, err
	}

	ready, err := r.workloadAvailable(ctx, &agent, runNS, desired, desiredDigest)
	if err != nil {
		return ctrl.Result{}, err
	}
	if ready && status.ActiveRevisionDigest != desiredDigest {
		// A count from before the last write to the Deployment does not
		// promote: ensureMinReady may just have set the window (A94).
		if ready, err = r.workloadSettled(ctx, &agent, runNS, desired, desiredDigest, windowRefused); err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			// The live read and cached availability disagree. An admission
			// mutation may have erased the window without any watch event.
			intentRecheck = earliest(intentRecheck, 5*time.Second)
		}
	}

	// What the current spec's -auth compiles to (design 03 §3.3.1). It decides
	// the promotion hold below and the -auth step after the switch.
	desire := desiredAuth(&agent, runNS)
	authHold := r.authHoldsPromotion(status, desire, pin)

	cardRequeue, err := r.phaseCard(ctx, logger, &agent, status, conds, runNS, desired, desiredDigest, ready)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The gate is decided for a candidate only: `gates` is policy surface, so
	// the revision already serving is never re-evaluated (design 16 §1.1,
	// "Promotion"). It is decided before the switch, from the status the card
	// step has just written, so a card a failed re-read cleared in this pass
	// already reads cleared to the fourth promotion condition.
	gate := gateDecision{satisfied: true}
	switch {
	case status.ActiveRevisionDigest == desiredDigest:
	case pin != nil && pinWhy != "":
		// A pinned rollback design 38 admitted is promoted, not evaluated again.
	case gating == gateUnwired:
		// assessGates said GateDetectionUnwired; hold, and say nothing more.
		gate = gateDecision{}
	case gating == gateEnforced:
		gate = r.gateFor(ctx, &agent, status, desired, desiredDigest, ready)
		gate.toolNotice = r.evalToolNotice(ctx, &agent, status)
	}

	r.phaseRollout(ctx, logger, &agent, status, conds, runNS, pin, pinWhy, gating,
		desired, desiredDigest, ready, authHold, gate)
	if err := r.withdrawSuperseded(ctx, &agent, status); err != nil {
		return ctrl.Result{}, err
	}
	r.phaseServingReport(&agent, status, conds, pin, pinWhy, gating)

	// The ACTIVE revision's Service is READ here — never converged, never
	// deleted — and an unusable one is reported. Shared with the hold path.
	//
	// ensureService converges only the DESIRED revision, which is the property
	// design 16's A10 and A11 critiques rest on, and this does not change it:
	// nothing is written, nothing is re-created. What it closes is the
	// measured escape. An owner whose Service was broken edits the spec to
	// recover; the edit mints a new desired revision; the pass that would have
	// repaired the old one never looks at it again — and the Agent read
	// `Ready=True/Available` while the revision its serving route names had no
	// address at all. Repairing it is a separate change with its own review
	// (design 02 §5); saying so is not.
	//
	// A MISSING Service is deliberately not reported: that is design 16's own
	// fixture, which deletes a retired revision's Service and expects no fuss.
	// Only one that EXISTS and cannot carry traffic raises anything.
	r.foldActiveServiceUnavailable(ctx, &agent, runNS, status, conds, desired)

	return r.phaseGatewayStatusGC(ctx, &agent, status, conds, runNS, owned, desire, cardRequeue)
}

// phaseRevisionDigest resolves env sources and computes the revision digest.
func (r *AgentReconciler) phaseRevisionDigest(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet,
) (desired, desiredDigest, specDigest string, buffers map[revision.SourceRef]*sourceBuffer, _ ctrl.Result, stop bool, _ error) {
	// A20: resolve every referenced env source BEFORE computing an identity. The
	// content is part of the identity, so a spec alone cannot produce one — which
	// is the point: an editor changing a referenced ConfigMap must mint a
	// candidate, not serve new behaviour under the old revision's gate result.
	resolved, buffers, unresolved, err := r.resolveEnvSources(ctx, agent)
	if err != nil {
		return "", "", "", nil, ctrl.Result{}, true, errors.Join(err, r.convergeIngressPolicyOnly(ctx, agent))
	}

	// `desired` NAMES the revision; `desiredDigest` IDENTIFIES it. Every equality
	// test below is on the digest, because the name is 40 bits and a chosen
	// collision against it takes about a second (A37).
	desiredDigest, err = revision.Digest(agent.Spec, resolved)
	if err != nil {
		// No revision is minted and no workload is created. A missing referent is
		// UNRESOLVED, never a zero digest: a zero would let deleting an object
		// mint the same hash as never having referenced it.
		//
		// Nothing watches env sources, so while a referenced one is unresolved
		// the pass requeues at CardDriftInterval: a source created or made
		// readable is found within it with no Agent event (design 02 A80). A
		// hash or digest error with every source resolved keeps no requeue,
		// since only a spec write ends it.
		after := time.Duration(0)
		if len(unresolved) > 0 {
			after = CardDriftInterval
		}
		ingressRetry, writeErr := r.reportUnresolvedSources(ctx, agent, status, conds, unresolved, err)
		return "", "", "", nil, ctrl.Result{RequeueAfter: earliest(after, ingressRetry)}, true, writeErr
	}
	desired = desiredDigest[:revision.HashLength]
	// The digest the current spec mints, kept after a pin puts the pinned
	// revision's digest in desiredDigest: a pin refusal's message judges the
	// pinned-rollback hold against it (design 16 A26.3).
	specDigest = desiredDigest
	return desired, desiredDigest, specDigest, buffers, ctrl.Result{}, false, nil
}

// phaseRunNamespace ensures the run namespace exists and is usable.
// A42/A60: the operator must be able to prove it created that namespace
// before it writes a single copy into it.
func (r *AgentReconciler) phaseRunNamespace(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet,
) (runNS string, _ ctrl.Result, stop bool, _ error) {
	runNS, err := r.ensureRunNamespace(ctx, agent)
	if err != nil {
		rerr := (*runNamespaceError)(nil)
		if !errors.As(err, &rerr) {
			return "", ctrl.Result{}, true, err
		}
		conds.set(assaydv1alpha1.CondRunNamespaceUnavailable, metav1.ConditionTrue, rerr.reason, rerr.message)
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "RunNamespaceUnavailable", rerr.message)
		if rerr.terminal {
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "RunNamespaceUnavailable", rerr.message)
			status.Phase = assaydv1alpha1.PhaseDegraded
		} else {
			status.Phase = assaydv1alpha1.PhasePending
		}
		status.Conditions = conds.merge(agent.Status.Conditions)
		status.ObservedGeneration = agent.Generation
		if werr := r.writeStatus(ctx, agent, status); werr != nil {
			return "", ctrl.Result{}, true, werr
		}
		if rerr.terminal {
			// A human must act, and nothing watches what they repair, so the
			// repair is found within CardDriftInterval with no Agent event
			// (design 02 A80 (R)).
			return "", ctrl.Result{RequeueAfter: CardDriftInterval}, true, nil
		}
		// Terminating clears by itself; nothing watches the binding record, so
		// poll rather than wait for an event that never comes.
		return "", ctrl.Result{RequeueAfter: 5 * time.Second}, true, nil
	}
	return runNS, ctrl.Result{}, false, nil
}

// phaseReleasePin resolves a rollback pin and judges it (design 38). A refusal
// finishes the pass for the revision that serves, and stops it here.
func (r *AgentReconciler) phaseReleasePin(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	gating gateMode, specDigest string,
) (pin *releasePin, pinWhy string, _ ctrl.Result, stop bool, _ error) {
	// A rollback request overrides which revision serves, and it does so by
	// SELECTING a retained one rather than recomputing from spec (ADR-0031).
	// Placed after the run namespace exists — the retained workloads live there —
	// and before the collision guard, so the pinned revision is what everything
	// downstream is checked against. All of it comes before the supersession
	// below moves the candidate, so a refusal leaves the rollout as it found it.
	pin, pinWhy, err := r.judgeReleasePin(ctx, agent, status, runNS, gating, specDigest)
	if u := (*unresolvablePinError)(nil); errors.As(err, &u) {
		res, ferr := r.finishRefusedPin(ctx, agent, status, conds, runNS, u, gating, specDigest)
		return nil, "", res, true, ferr
	}
	if err != nil {
		return nil, "", ctrl.Result{}, true, err
	}
	if pinWhy != "" {
		// Asserted at once, so that an exit between here and the switch —
		// the collision guard — still says the pin is admitted. The block
		// after the switch derives it again, serving or pending.
		conds.set(assaydv1alpha1.CondGatesBypassed, metav1.ConditionTrue, ReasonPinnedRollback,
			pendingPinBypass(pin, pinWhy))
	}
	return pin, pinWhy, ctrl.Result{}, false, nil
}

// judgeReleasePin answers whether the pinned revision may serve. It returns no
// pin when none is set, and an unresolvablePinError when the pin is refused.
// It is derived from the spec, status, the retained Deployment, its copies and
// the live Secrets on every pass, and reads no stored judgement. The order is
// design 38's:
//
//  1. the pin resolves, and the revision's copies are there, so a pin whose
//     material is gone is refused for that and is never told to edit a suite;
//  2. no Secret value the revision reads has changed (pinnedSecrets);
//  3. where the gate is enforced, the revision has a recorded pass and is
//     neither the current candidate nor failed against the suite in force
//     (pinRule), and pinWhy says why it is admitted.
//
// The last two skip a pin that names the revision serving: refusing it would
// roll nothing back. So pinWhy stays "" on every pass on which the pin already
// serves, and the serving form of GatesBypassed is one text in steady state. A
// pin admitted and not yet serving is judged again on each pass. An unwired
// reconciler applies no pass rule: its gate holds every candidate.
func (r *AgentReconciler) judgeReleasePin(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, runNS string, gating gateMode, specDigest string,
) (*releasePin, string, error) {
	pin, err := r.resolveReleasePin(ctx, agent, runNS)
	if err != nil || pin == nil {
		return nil, "", err
	}
	if pin.Digest == status.ActiveRevisionDigest {
		if _, lost := pinnedCopies(ctx, r, runNS, pin, readsOf(pin.podSpec)); lost != nil {
			return nil, "", lost
		}
		return pin, "", nil
	}
	if refused := r.pinnedSecrets(ctx, agent, runNS, pin); refused != nil {
		return nil, "", refused
	}
	if gating != gateEnforced {
		return pin, "", nil
	}
	refused, why := r.pinRule(ctx, agent, status, pin, specDigest)
	if refused != nil {
		return nil, "", refused
	}
	return pin, why, nil
}

// phaseMaterial creates the revision's immutable env copies BEFORE the workload
// and returns the name mappings that point to them (design 02 A35). Order
// matters — publishing a workload that reads the user's object, even briefly,
// is the window this closes. A pinned revision's material is RESOLVED, never rewritten:
// ensureRevisionMaterial writes the buffers read from the user's current objects,
// which after a drift are not the bytes this revision was evaluated with, and
// the immutable copy correctly refuses them (ADR-0031).
func (r *AgentReconciler) phaseMaterial(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	pin *releasePin, desired, desiredDigest string,
	buffers map[revision.SourceRef]*sourceBuffer,
) (material map[revision.SourceRef]string, _ ctrl.Result, stop bool, _ error) {
	var merr error
	switch {
	case pin != nil:
		// Verified in phaseReleasePin, not rewritten and not re-pointed: the
		// pinned Deployment already references its own copies and is not
		// re-rendered.
	default:
		material, merr = r.ensureRevisionMaterial(ctx, agent, runNS, desired, desiredDigest, buffers)
	}
	if merr != nil {
		// EVERY error here reaches the object, not only the typed one. The
		// earlier version returned a bare error for a Forbidden create, an
		// unavailable API server or ordinary cache lag — so an operator missing
		// RBAC to create material produced an Agent with no phase, no conditions
		// and a silent backoff loop. That is the NFR-8 failure this same file
		// fixes for IsInvalid, and it is what made a completely broken feature
		// undiagnosable.
		if isNamespaceTerminating(merr) {
			// The run namespace went Terminating between ensureRunNamespace and
			// this create. That is a wait, not an error to retry against: the next
			// pass meets check 12 and the handler takes over.
			msg := fmt.Sprintf("run namespace %s is being deleted; waiting for it to be gone: %v", runNS, merr)
			conds.set(assaydv1alpha1.CondRunNamespaceUnavailable, metav1.ConditionTrue, ReasonTerminating, msg)
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "RunNamespaceUnavailable", msg)
			status.Phase = assaydv1alpha1.PhasePending
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			if werr := r.writeStatus(ctx, agent, status); werr != nil {
				return nil, ctrl.Result{}, true, werr
			}
			return nil, ctrl.Result{RequeueAfter: 5 * time.Second}, true, nil
		}
		reason := "MaterialUnavailable"
		isTypedError := false
		if me := (*materialError)(nil); errors.As(merr, &me) {
			reason = "MaterialInvalid"
			isTypedError = true
		}
		conds.set(assaydv1alpha1.CondRevisionMaterialUnavailable, metav1.ConditionTrue, reason, merr.Error())

		// Design 02 A86: a failed candidate must not stand in for the
		// readiness of a distinct, available active revision.
		if pin == nil && status.ActiveRevision != "" && status.ActiveRevisionDigest != desiredDigest &&
			r.revisionAvailable(ctx, agent, runNS, status.ActiveRevision, status.ActiveRevisionDigest) {
			res, err := r.candidateMaterialHold(ctx, agent, status, conds, runNS, desired, merr, isTypedError)
			return nil, res, true, err
		}

		// This exit is BEFORE the -auth step, so carry any standing gateway report.
		r.carryGatewayReport(conds, agent)

		// A material error degrades the Agent. A candidate-only hold that keeps
		// Ready from the active revision is #245, and needs the active Service and
		// gateway checks this early exit skips.
		status.Phase = assaydv1alpha1.PhaseDegraded
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "RevisionMaterialUnavailable", merr.Error())
		status.Conditions = conds.merge(agent.Status.Conditions)
		status.ObservedGeneration = agent.Generation
		if werr := r.writeStatus(ctx, agent, status); werr != nil {
			return nil, ctrl.Result{}, true, werr
		}
		// A typed materialError is terminal until a human acts; anything else is
		// transient and must retry with backoff.
		if isTypedError {
			return nil, ctrl.Result{}, true, nil
		}
		return nil, ctrl.Result{}, true, merr
	}
	return material, ctrl.Result{}, false, nil
}

const (
	// ReasonCandidateMaterialUnavailable reports unavailable revision material
	// holding promotion. The active Deployment has available replicas; Service
	// and Gateway checks still apply. Design 02 A86, #245.
	ReasonCandidateMaterialUnavailable = "CandidateMaterialUnavailable"

	// ReasonCandidateMaterialHoldNotReasserted is seeded for a stored
	// Progressing=True/CandidateMaterialUnavailable: this pass did not reassert
	// the hold (spec reverted, material recovered, or a different exit). It says
	// only that the pass did not reassert it, not that no other rollout is in
	// progress. Design 02 A86.
	ReasonCandidateMaterialHoldNotReasserted = "CandidateMaterialHoldNotReasserted"
)

// candidateMaterialHold reports the blocked candidate and checks the active
// Service and Gateway before publishing Ready (design 02 A86). It does not
// record a candidate or sweep revision material.
func (r *AgentReconciler) candidateMaterialHold(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	desired string, merr error, isTypedError bool,
) (ctrl.Result, error) {
	status.Phase = assaydv1alpha1.PhaseHeld
	conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionTrue, ReasonCandidateMaterialUnavailable,
		fmt.Sprintf("revision %s material is unavailable; revision %s remains selected",
			desired, status.ActiveRevision))
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
		fmt.Sprintf("active revision %s remains selected and has available replicas", status.ActiveRevision)+
			r.partCause(ctx, agent, runNS, status.ActiveRevision))

	r.foldActiveServiceUnavailable(ctx, agent, runNS, status, conds, desired)
	// Don't carry old gateway reports: the normal -auth phase re-derives them.
	gw, err := r.phaseGatewayStatus(ctx, agent, status, conds, runNS, desiredAuth(agent, runNS))
	if err != nil {
		return ctrl.Result{}, err
	}
	if isTypedError {
		// Material copies are not watched; poll for an administrator's repair.
		return ctrl.Result{RequeueAfter: earliest(CardDriftInterval, gw.requeue)}, nil
	}
	return ctrl.Result{}, merr
}

// foldActiveServiceUnavailable checks if the active revision's Service is
// unaddressable and sets conditions accordingly. Shared between the hold path
// and the main path. Design 02 A77, A86.
func (r *AgentReconciler) foldActiveServiceUnavailable(ctx context.Context,
	agent *assaydv1alpha1.Agent, runNS string, status *assaydv1alpha1.AgentStatus,
	conds *conditionSet, desired string,
) {
	unusable := r.activeRevisionUnaddressable(ctx, agent, runNS, status, desired)
	if unusable == "" {
		return
	}
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse,
		CondReasonActiveServiceUnaddressable, unusable)
	conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue,
		CondReasonActiveServiceUnaddressable, unusable)
	status.Phase = assaydv1alpha1.PhaseDegraded
}

// phaseWorkload ensures the Deployment for the revision exists.
func (r *AgentReconciler) phaseWorkload(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	pin *releasePin, desired, desiredDigest string, material map[revision.SourceRef]string, windowRefused windowRefusals,
) (_ ctrl.Result, stop bool, _ error) {
	// Before the pin's return: a pinned Deployment is otherwise left alone, and
	// a rollback is held to the window as well (A94).
	if err := r.ensureMinReady(ctx, agent, runNS, windowRefused); err != nil {
		return ctrl.Result{}, true, err
	}
	if pin != nil {
		return ctrl.Result{}, false, nil
	}
	err := r.ensureToolCallerAccount(ctx, agent, runNS)
	if err == nil {
		err = r.ensureWorkload(ctx, agent, runNS, desired, desiredDigest, status, material, windowRefused)
	}
	if err != nil {
		if foreign := (*foreignServiceAccountError)(nil); errors.As(err, &foreign) {
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, CondReasonToolCallerAccountNotOwned, foreign.Error())
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, CondReasonToolCallerAccountNotOwned, foreign.Error())
			// Another exit before the -auth step: see carryGatewayReport.
			r.carryGatewayReport(conds, agent)
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			// Nothing watches ServiceAccounts, so its removal is polled for.
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck}, true, r.writeStatus(ctx, agent, status)
		}
		if collision := (*revisionCollisionError)(nil); errors.As(err, &collision) {
			return ctrl.Result{}, true, r.reportCollision(ctx, agent, status, conds, collision)
		}
		if refused := (*workloadWriteError)(nil); errors.As(err, &refused) && rejectedByAPIServer(refused.cause) {
			// A namespace that went Terminating between ensureRunNamespace and
			// this create is a wait, not a rejected render: the next pass meets
			// check 12 and the handler takes over. Kubernetes' NamespaceLifecycle
			// admission emits NamespaceTerminatingCause for CREATES only, with a
			// Forbidden status. The error's StatusCause alone is not proof: a
			// webhook can forge that cause with varying text, and trusting the
			// error drives a status-write loop. Confirm termination with an
			// uncached read of the namespace.
			if refused.verb == "create" && apierrors.IsForbidden(refused.cause) &&
				isNamespaceTerminating(refused.cause) && r.namespaceIsTerminating(ctx, runNS) {
				log.FromContext(ctx).Info("workload create refused because run namespace is terminating",
					"revision", desired, "namespace", runNS, "error", refused.cause.Error())
				msg := fmt.Sprintf("run namespace %s is being deleted; waiting for it to be gone", runNS)
				conds.set(assaydv1alpha1.CondRunNamespaceUnavailable, metav1.ConditionTrue, ReasonTerminating, msg)
				conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "RunNamespaceUnavailable", msg)
				// Carry standing gateway reports: this exit is before the -auth step.
				r.carryGatewayReport(conds, agent)
				status.Phase = assaydv1alpha1.PhasePending
				status.Conditions = conds.merge(agent.Status.Conditions)
				status.ObservedGeneration = agent.Generation
				if werr := r.writeStatus(ctx, agent, status); werr != nil {
					return ctrl.Result{}, true, werr
				}
				return ctrl.Result{RequeueAfter: 5 * time.Second}, true, nil
			}

			// The API server rejected the rendered workload. Returning a bare error
			// here retried forever and wrote NO status, so the Agent sat at an empty
			// phase with nothing said — the silent degraded path NFR-8 forbids, and
			// the one an operator is least able to diagnose because the reason lives
			// only in operator logs.
			//
			// NOT `IsInvalid` alone, which is what this branch read: a Forbidden
			// from an admission policy over deployments fell through to the bare
			// return (design 02 A78 recorded it). And only a refused WRITE: a
			// Deployment this operator could not READ is its own access, not the
			// render, and keeps the returned error (rule 8).
			//
			// The message names only the operation and the revision (design 03
			// A90, #155). It does not carry the raw error text, because
			// an admission webhook can put a request ID or timestamp in each
			// response: equalStatus compares messages and the Agent watch has no
			// predicate, so a varying message drives a status-write loop. The full
			// error is logged at Info.
			//
			// The message names the operation and revision only. Including the
			// error's class looked stable (Forbidden, Invalid, ...), but two
			// webhook replicas that deny the same write with different HTTP
			// codes, or alternate between Forbidden and Invalid, change the
			// message on every pass. `equalStatus` sees each change, and the
			// Agent watch requeues immediately — a status-write loop.
			//
			// Log the status reason and HTTP code at Info for diagnosis; keep the
			// message deterministic from the reconciler's own inputs.
			// rejectedByAPIServer only admits an error that carries an APIStatus,
			// so the status read here is always present.
			var st apierrors.APIStatus
			errors.As(refused.cause, &st)
			log.FromContext(ctx).Info("workload write refused by API server",
				"kind", refused.kind, "revision", desired, "verb", refused.verb,
				"reason", string(st.Status().Reason), "code", st.Status().Code,
				"error", refused.cause.Error())
			msg := fmt.Sprintf("the %s %s for revision %s was refused by the API server; "+
				"the operator logs carry the error with its reason and HTTP code",
				refused.kind, refused.verb, desired)
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadRejected", msg)
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "WorkloadRejected", msg)
			// Another exit before the -auth step: see carryGatewayReport.
			r.carryGatewayReport(conds, agent)
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			if apierrors.IsInvalid(refused.cause) {
				// An Invalid render changes only when the spec does, and that is
				// a watch event. A ValidatingAdmissionPolicy can also return
				// Invalid, in which case fixing the policy produces no event the
				// operator watches; that is stated in reasons.yaml.
				return ctrl.Result{}, true, r.writeStatus(ctx, agent, status)
			}
			// A policy or a role that refused the write is fixed somewhere this
			// operator does not watch, so the write is tried again.
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck},
				true, r.writeStatus(ctx, agent, status)
		}
		return ctrl.Result{}, true, err
	}
	if !r.snapshotToolIntent(ctx, agent, runNS, desired, desiredDigest, status, conds) {
		// Nothing watches these ConfigMaps, so the removal of a refused one is
		// polled for. The pass goes on: the Agent serves without its tools.
		return ctrl.Result{RequeueAfter: RefusedServiceRecheck}, false, nil
	}
	return ctrl.Result{}, false, nil
}

// phaseService ensures the Service for the revision exists. The Service is part
// of materializing a revision, not a later step: a Pod that reports Ready with
// no Service has no address, and design 03's route backendRef names this object.
// It is created with the workload and before readiness is judged, so a revision
// is never "available" without one.
func (r *AgentReconciler) phaseService(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	pin *releasePin, desired, desiredDigest string,
) (_ ctrl.Result, stop bool, _ error) {
	if pin != nil {
		return ctrl.Result{}, false, nil
	}
	if err := r.ensureService(ctx, agent, runNS, desired, desiredDigest, status); err != nil {
		if collision := (*revisionCollisionError)(nil); errors.As(err, &collision) {
			collision.servingNow = r.routeNames(status, desired)
			// Requeued, unlike the workload's identical exit, because the remedy
			// every one of these messages names — "delete that Service" — is an
			// event nothing here watches. SetupWithManager watches no
			// corev1.Service, and a refused object carries none of the labels
			// byAgentLabels reads even if it did, so without this the Agent sat
			// Degraded until the manager's ~10h resync and the message promised a
			// recovery that did not arrive. The workload's exit has the same
			// defect and design 02 §5 now says so.
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck},
				true, r.reportCollision(ctx, agent, status, conds, collision)
		}
		// A replace that did not complete. Reported FIRST, because it is the
		// only one of these exits that can leave no object at all under a
		// name the serving route still points at.
		if failed := (*serviceReplaceError)(nil); errors.As(err, &failed) {
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, CondReasonServiceReplaceFailed, failed.Error())
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, CondReasonServiceReplaceFailed, failed.Error())
			r.carryGatewayReport(conds, agent)
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck}, true, r.writeStatus(ctx, agent, status)
		}
		// The one shape fault convergence cannot repair, when the replace was
		// held or the object is not one this operator has a record of
		// creating. Reported under its own reason rather than folded into
		// RevisionHashCollision: nothing collided, and a condition that names
		// a cause nobody checked is the loud-and-wrong half of rule 8.
		// Returning here is what keeps the revision unpromoted and
		// reconcileGateway unreached, so no route is ever emitted naming the
		// object this refuses.
		if shape := (*serviceShapeError)(nil); errors.As(err, &shape) {
			msg := shape.Error()
			if r.routeNames(status, desired) {
				// shape.Error() says what is wrong with the object and why it is
				// left alone, and nothing about traffic. For a revision that is
				// already serving that silence reads as "nothing is flowing": the
				// route names this object now, and this refusal does not withdraw
				// it. The missing-policy Lock says "The route is not withdrawn."
				// in the same words for the same reason (authtxn.go).
				msg += servedRouteNote
			}
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, shape.reason(), msg)
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, shape.reason(), msg)
			// This exit returns BEFORE the -auth step, and design 03's two
			// conditions are owned and not sticky, so merge would CLEAR them —
			// retracting A81's announced fail-open on an Agent whose route is
			// still published and still serving. That is A47's defect, and this
			// pass has checked nothing that would justify withdrawing either
			// report.
			r.carryGatewayReport(conds, agent)
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck}, true, r.writeStatus(ctx, agent, status)
		}
		// The operator could not READ its revision Service. Its own fault,
		// not the object's, so it is not ServiceRejected — whose update-arm
		// remedy, "delete that Service", would send a reader to destroy an
		// object to fix a permission. A transient read error is left to the
		// queue's backoff, as every other transient error here is.
		if unread := (*serviceReadError)(nil); errors.As(err, &unread) && rejectedByAPIServer(unread.cause) {
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, CondReasonServiceUnreadable, unread.Error())
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, CondReasonServiceUnreadable, unread.Error())
			r.carryGatewayReport(conds, agent)
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck}, true, r.writeStatus(ctx, agent, status)
		}
		if rejectedByAPIServer(err) && !errors.As(err, new(*serviceReadError)) {
			created := errors.Is(err, errServiceCreate)
			// A77's convergence made this exit reachable from a Service the
			// operator OWNS, and by more than one route: it asserts an
			// enumerated set of shape fields, so a field Kubernetes couples to
			// the type being left can make the repair itself invalid — and an
			// ordinary ValidatingAdmissionPolicy or webhook over `services`
			// ("every Service must carry a cost-centre label") refuses the
			// repair outright, which is far likelier.
			//
			// NOT `IsInvalid` alone, which is what this branch read. A VAP's
			// DEFAULT reason, and what a webhook returns, is `Forbidden` — and
			// a Forbidden repair fell through to a bare error, wrote NO
			// status, requeued at zero and left the Agent reading
			// `Ready=True/Available` with the off-gateway exposure standing.
			// NFR-8's silent degraded path, on the exit that exists to report.
			// The remedy depends on WHICH write was refused, and the message
			// said "delete that Service" for both — naming an object that,
			// on the create path, does not exist. Measured by the second
			// independent review; rule 8.
			msg := err.Error() + ". "
			if created {
				msg += "This operator could not CREATE this revision's Service, so there is " +
					"no such object to delete. Something is refusing the write — look for an " +
					"admission policy or webhook over services in this namespace — and until " +
					"it is fixed or exempted, this revision has no address and nothing reaches it."
			} else {
				msg += "This operator could not repair its own Service in place. To recover: " +
					"delete that Service and let the operator recreate it — and if an " +
					"admission policy refused the repair, that policy will refuse the " +
					"re-creation too, so fix or exempt it first."
			}
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "ServiceRejected", msg)
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "ServiceRejected", msg)
			// And another, eight lines from the one above: see carryGatewayReport.
			r.carryGatewayReport(conds, agent)
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.Conditions = conds.merge(agent.Status.Conditions)
			status.ObservedGeneration = agent.Generation
			return ctrl.Result{RequeueAfter: RefusedServiceRecheck}, true, r.writeStatus(ctx, agent, status)
		}
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, false, nil
}

// phaseCard fetches and validates the agent card for a ready revision.
// §3.4: the card is fetched AFTER the revision is available, because the
// container is the source of truth (ADR-0019) and there is nothing to read
// until it is running. A failure here is a REGISTRATION failure, never a
// serving one — the design's remedy for an unregistrable card is the
// 30-minute deadline, which §5 records as uncounted, so withholding traffic
// here would invent an enforcement the design does not describe.
func (r *AgentReconciler) phaseCard(ctx context.Context, logger logr.Logger, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	desired, desiredDigest string, ready bool,
) (cardRequeue time.Duration, _ error) {
	if ready && cardFetchDue(status, desiredDigest, time.Now()) {
		card, cerr := r.fetchAndValidateCard(ctx, agent, runNS, desired)
		switch {
		case cerr != nil:
			ce := (*cardError)(nil)
			if !errors.As(cerr, &ce) {
				return 0, cerr
			}
			conds.set(assaydv1alpha1.CondRegistered, metav1.ConditionFalse, ce.reason, ce.Error())
			// Stamp the ATTEMPT, so the retry gate measures from something that
			// moves. Keying it on the condition's LastTransitionTime meant the gate
			// opened permanently after its first interval.
			recordCardAttempt(status, desired, desiredDigest, time.Now())
			// Retries live BETWEEN reconciles, not inside one: the work queue is
			// shared, so blocking here would let one unreachable agent delay every
			// other agent's reconcile.
		default:
			// Drift, §3.4: the same revision now serves different bytes. Say so
			// rather than replacing the digest in silence — "detectable" previously
			// meant a human diffing two status dumps, which is not a signal.
			prev := cardEntry(status, desiredDigest)
			drifted := prev != nil && prev.Digest != "" && prev.Digest != card.Digest
			status.Cards = upsertCard(status.Cards, *card, desiredDigest)
			switch {
			case drifted:
				logger.Info("agent card drifted", "revision", desired, "from", prev.Digest[:12], "to", card.Digest[:12])
				conds.set(assaydv1alpha1.CondRegistered, metav1.ConditionTrue, "CardDrifted",
					fmt.Sprintf("revision %s now serves a different card: digest %s, was %s. "+
						"The new card is valid and the revision keeps serving; a card change "+
						"without a spec change is the agent redescribing itself, which nothing "+
						"gates, and no Event is emitted for it (§5)",
						desired, card.Digest[:12], prev.Digest[:12]))
			default:
				conds.set(assaydv1alpha1.CondRegistered, metav1.ConditionTrue, "CardValidated",
					fmt.Sprintf("revision %s serves a valid A2A card (digest %s)", desired, card.Digest[:12]))
			}
			// Loud rather than silent, per design 09: nothing in this repository
			// signs a card, so every agent is the unsigned BYO case that rule was
			// written for. Clearing this would claim a verification that no code
			// performs.
			conds.set(assaydv1alpha1.CondCardUnsigned, metav1.ConditionTrue, "NoSigningConfigured",
				"the card is not signature-verified: design 09's Sigstore card signing is not "+
					"implemented, so no card in this cluster is signed or checked")
		}
	}
	// Keep coming back until this revision HAS a card, whether or not an attempt
	// was made just now.
	//
	// Setting the requeue only on a failed attempt was a real bug, found by
	// running it: reconcile 1 fails and schedules +15s, the status write it
	// performs immediately triggers reconcile 2, reconcile 2 skips because the
	// retry interval has not elapsed and returns RequeueAfter=0 — and the queue's
	// pending delayed add is consumed by that early run. Nothing ever came back,
	// so a card that was merely fetched a second too early stayed unfetched
	// forever. Forcing one reconcile by hand registered it instantly, which is
	// what showed the fetch had never been the problem.
	// Always come back while this revision is ready: on the retry interval until
	// it registers, and on the DRIFT interval once it has. Returning zero after a
	// successful registration is what made CardDriftInterval a bound nothing
	// enforced — no SyncPeriod is set, so a converged agent was not re-read for
	// the manager's ~10h default.
	if ready {
		cardRequeue = cardRequeueAfter(status, desiredDigest)
	}
	return cardRequeue, nil
}

// phaseRollout applies the rollout decision based on readiness, gates and auth holds.
func (r *AgentReconciler) phaseRollout(ctx context.Context, logger logr.Logger, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	pin *releasePin, pinWhy string, gating gateMode,
	desired, desiredDigest string, ready bool, authHold string, gate gateDecision,
) {
	switch {
	case !ready && status.ActiveRevision != "" && status.ActiveRevisionDigest != desiredDigest &&
		r.revisionAvailable(ctx, agent, runNS, status.ActiveRevision, status.ActiveRevisionDigest):
		// A genuine rollout: an earlier revision still holds all traffic and is
		// healthy while its successor comes up. Reporting Ready=False here would
		// trip every alert keyed on the canonical condition on any routine spec
		// edit; reporting Canary would claim a weighted shift that §3.3 defines
		// and that no gateway is performing yet (A13).
		status.CandidateRevision, status.CandidateRevisionDigest = desired, desiredDigest
		status.Phase = assaydv1alpha1.PhaseReady
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
			r.servingMessage(ctx, agent, runNS, status.ActiveRevision))
		// The guard on this case now CHECKS that. `ready` is computed for the
		// DESIRED revision only, so this branch used to report "revision X is
		// serving" from the mere presence of a name in status — true of an agent
		// whose active workload had been deleted, which then read as a healthy
		// rollout instead of an outage.
		conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "CandidateNotAvailable",
			fmt.Sprintf("revision %s is rolling out; %s continues to serve", desired, status.ActiveRevision)+
				r.startCause(ctx, agent, runNS, desired))
		gate.report(conds)

	case !ready:
		why := r.startCause(ctx, agent, runNS, desired)
		// Either nothing has ever served, or — the case the guard above exists for
		// — the ACTIVE revision itself has no available replicas. `ready` is
		// computed for the DESIRED revision, so without the active != desired test
		// an agent whose pods died would report "revision X is serving" about a
		// workload serving nothing, and Progressing about a revision rolling out
		// over itself.
		status.CandidateRevision, status.CandidateRevisionDigest = desired, desiredDigest
		conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionFalse, "NoRolloutInFlight", "no other revision is coming up")
		// EQUIVALENT to comparing names here, and the argument is worth writing
		// down because a mutation shows this line is unpinned. This branch is
		// reached only when the case above was false, which means either
		// ActiveRevision is empty or the digests already match — and in both
		// states the name test and the digest test agree. It is written on the
		// digest anyway, so that every revision comparison in this function reads
		// the same way and none has to be re-derived as safe. The premise is that
		// the name and the digest are always written together, which
		// TestNameAndDigestAreAlwaysWrittenTogether checks.
		if status.ActiveRevisionDigest == desiredDigest {
			// It was serving and is not any more. Say so; do not silently keep the
			// promotion from a healthier moment.
			status.Phase = assaydv1alpha1.PhaseDegraded
			status.CandidateRevision, status.CandidateRevisionDigest = "", ""
			// Assert Degraded, do not merely set the phase. CondDegraded is owned and
			// non-sticky, so a path that sets the phase without the condition actively
			// CLEARS it — and an alert keyed on the condition would miss the worst
			// case in this machine.
			conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "WorkloadUnavailable",
				fmt.Sprintf("revision %s is the active revision but has no available replicas", desired)+why)
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadUnavailable",
				fmt.Sprintf("revision %s is the active revision but has no available replicas", desired)+why)
			return
		}
		status.Phase = assaydv1alpha1.PhasePending
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "WorkloadNotAvailable",
			fmt.Sprintf("revision %s has no available replicas yet", desired)+why)
		gate.report(conds)

	case authHold != "" && status.ActiveRevision != "" && status.ActiveRevisionDigest != desiredDigest:
		// Design 03 §3.3.1, I1: "a revision whose projection carries an -auth
		// input this build cannot compile gains no weight while that is so".
		// The served route keeps its last good -auth and keeps naming the
		// revision it names; promoting would move the route onto a revision
		// minted by the very edit that does not compile.
		status.Phase = assaydv1alpha1.PhaseHeld
		status.CandidateRevision, status.CandidateRevisionDigest = desired, desiredDigest
		conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionTrue, "AuthInputUncompilable",
			fmt.Sprintf("revision %s is available and held at zero traffic: %s", desired, authHold))
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
			r.servingMessage(ctx, agent, runNS, status.ActiveRevision))
		// The I1 hold comes before the gate, so a gated candidate under it is
		// held here and no case is sent while it stands (design 16 §1.1).
		if gating == gateEnforced {
			conds.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, ReasonEvalHeldForAuth,
				fmt.Sprintf("revision %s is held by the -auth promotion hold, which comes before its "+
					"eval gate: %s. It is not promoted while the hold stands, and the edit that "+
					"fixes -auth mints a new revision, which is held for its own gate instead", desired, authHold))
		}

	case !gate.satisfied && status.ActiveRevisionDigest != desiredDigest:
		// Gates are required and have not passed: hold the candidate at zero
		// traffic (§3.3).
		//
		// The `ActiveRevision != desired` guard is load-bearing. `gates` is
		// policy-surface (A12), so adding one does not mint a revision — and
		// without the guard, adding a gate to a running agent held the revision
		// already serving 100% of traffic, listing it as its own candidate. A12
		// put gates on the policy surface with the reason that "a gate that
		// re-gated itself on edit could not converge"; this is that case.
		// Whether the AGENT is ready is a separate question from whether the
		// CANDIDATE may promote — if an active revision is still serving, saying
		// Ready=False would page the on-call for adding gates to a healthy agent,
		// which is the same defect A13 fixed in the branch above.
		status.Phase = assaydv1alpha1.PhaseHeld
		status.CandidateRevision, status.CandidateRevisionDigest = desired, desiredDigest
		// Progressing must be asserted here too: it is sticky, so a branch that
		// stays silent leaves the previous reason in place — and "CandidateNotAvailable"
		// is false once the candidate is available and merely held.
		conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionTrue, reasonAwaitingGates,
			fmt.Sprintf("revision %s is available and held at zero traffic pending its eval gates", desired))
		// An unwired reconciler's decision carries no reason, and
		// GateDetectionUnwired stands.
		gate.report(conds)
		if status.ActiveRevision != "" {
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
				r.servingMessage(ctx, agent, runNS, status.ActiveRevision))
		} else if gate.reason != "" {
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, gate.readyReason,
				fmt.Sprintf("no earlier revision is serving, and %s", gate.message))
		} else {
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, reasonAwaitingGates,
				fmt.Sprintf("revision %s is held at zero traffic pending its eval gates, "+
					"and no earlier revision is serving", desired))
		}

	default:
		// Promote. Without the gateway there are no weights to shift, so this
		// flips activeRevision only — the weight shift belongs to design 03.
		// LOG ONLY — the assignment below is unconditional, so this comparison
		// decides nothing and no test pins it. Said explicitly because every other
		// revision comparison in this function IS load-bearing and is pinned by a
		// collision test; a reader should not have to work out which this is.
		if status.ActiveRevisionDigest != desiredDigest {
			logger.Info("promoting revision", "from", status.ActiveRevision, "to", desired)
		}
		status.ActiveRevision, status.ActiveRevisionDigest = desired, desiredDigest
		status.CandidateRevision, status.CandidateRevisionDigest = "", ""
		// Rolling A -> B -> A leaves A in the superseded list, where a revision
		// that is currently serving reads as one that was abandoned.
		status.SupersededCandidates = removeString(status.SupersededCandidates, desired+"@"+desiredDigest)
		status.Phase = assaydv1alpha1.PhaseReady
		conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionFalse, "RolloutComplete",
			fmt.Sprintf("revision %s is the active revision", desired))
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
			r.servingMessage(ctx, agent, runNS, desired))
		switch {
		case gating == gateEnforced:
			assessPromotedGate(conds, status.Eval, desired, desiredDigest, specPinDigest(agent),
				r.passedToolNotice(agent))
		case gating == gateNone && findCondition(agent.Status.Conditions, string(assaydv1alpha1.CondGatesPassed)) != nil:
			// A removed gate's GatesPassed, naming the revision now active
			// (Q9, A5). On a pass that promotes, assessGates named
			// status.activeRevision as the pass found it, or none; on any
			// other, this writes its text again. status.activeRevisionDigest
			// was just set to desiredDigest, so the note's first clause, "is
			// the active revision", always wins here; the pin is passed only
			// so both callers take A27.1's arguments alike.
			conds.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, "NoGatesDeclared",
				removedGateMessage(desired, desiredDigest, removedGateNote(status.Eval, desired, desiredDigest,
					status.ActiveRevisionDigest, specPinDigest(agent))))
		}
	}
}

// phaseServingReport derives GatesBypassed and ActiveRevisionPassUnrecorded.
// GatesBypassed is derived from the spec and status on every pass that reaches
// here, and no stored condition is read: a pin admitted on this pass and not
// yet serving, or a pin naming the revision serving while status.eval's pair
// records no Passed verdict for it (servingPinBypass, which assessGates also
// derives, before anything can return early). It is owned and not sticky, so it
// is withdrawn on the first pass on which neither holds, and is not asserted on
// a pass that does not enforce the gate.
func (r *AgentReconciler) phaseServingReport(agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet,
	pin *releasePin, pinWhy string, gating gateMode,
) {
	if pin != nil && gating == gateEnforced {
		if msg := servingPinBypass(agent, status, pinWhy); msg != "" {
			conds.set(assaydv1alpha1.CondGatesBypassed, metav1.ConditionTrue, ReasonPinnedRollback, msg)
		} else if status.ActiveRevisionDigest != pin.Digest && pinWhy != "" {
			conds.set(assaydv1alpha1.CondGatesBypassed, metav1.ConditionTrue, ReasonPinnedRollback,
				pendingPinBypass(pin, pinWhy))
		} else {
			conds.unset(assaydv1alpha1.CondGatesBypassed)
		}
	}
	// The unpassed statement, derived again from the status this pass
	// leaves, so a promotion of a revision with a recorded Passed verdict
	// withdraws it on the pass that promotes (design 16 A25.1).
	if gating == gateEnforced {
		if msg := activeRevisionPassUnrecorded(agent, status); msg != "" {
			conds.set(assaydv1alpha1.CondActiveRevisionPassUnrecorded, metav1.ConditionTrue,
				ReasonNoPassedVerdictRecorded, msg)
		} else {
			conds.unset(assaydv1alpha1.CondActiveRevisionPassUnrecorded)
		}
	}
}

// phaseGatewayStatus reconciles the gateway route and writes status. This is
// the shared logic used by both the main path (phaseGatewayStatusGC) and the
// material hold path (candidateMaterialHold). Design 02 A86.
//
// On error, it writes status and returns the error (no RequeueAfter; controller-
// runtime uses its backoff). On success, it writes status and returns the
// gatewayOutcome for callers to use in requeue decisions.
func (r *AgentReconciler) phaseGatewayStatus(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	desire authDesire,
) (gatewayOutcome, error) {
	gw, rerr := r.convergeGateway(ctx, agent, status, conds, runNS, desire)
	status.Conditions = conds.merge(agent.Status.Conditions)
	status.ObservedGeneration = agent.Generation
	if werr := r.writeStatus(ctx, agent, status); werr != nil {
		return gatewayOutcome{}, werr
	}
	return gw, rerr
}

// convergeGateway converges the gateway for the active revision and sets the
// conditions and phase that follow. It does not write status: a refused pin
// (finishRefusedPin) has one more condition to settle after it.
//
// The route and its -auth are converged AFTER the rollout switch, from
// status.activeRevision — the revision that is SERVING, never the desired one.
// A candidate coming up must not take the hostname from the revision still
// answering on it, which is the whole reason design 02 gives a Service to every
// revision. With the gateway declared off this does nothing at all (design 03
// §3.1's table).
//
// An error returned here is one to retry with backoff, and its conditions are
// already set.
func (r *AgentReconciler) convergeGateway(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	desire authDesire,
) (gatewayOutcome, error) {
	gw, rerr := r.reconcileGateway(ctx, agent, runNS, status, conds, desire)
	if rerr != nil {
		// A route or a policy that could not be written means this agent is not
		// reachable through the Gateway as it should be, and on a
		// gateway-enabled install that is not Ready.
		//
		// A LOST RACE IS NOT A DEGRADATION. An AlreadyExists from a stale
		// informer cache, or a Conflict from a concurrent write, resolves on the
		// next pass; flipping Ready for it would page the on-call for cache lag.
		// Those return the error so the queue retries with backoff and change no
		// condition, which is the same treatment ensureService gives the same
		// races.
		if !transientRouteWrite(rerr) {
			msg := rerr.Error()
			reason := gatewayErrorReason(rerr)
			// COMPOSED, not set: a write error must not erase a report that is
			// still true. Design 03 A80 requires it for its own two reasons —
			// the Gateway's refusal of a served route survives a failed write —
			// and the reach is stated rather than discovered: every standing
			// reason in incompleteOrder now outranks an unranked write error,
			// so a missing-policy Lock's AuthPolicyMissing keeps the condition
			// where the write error used to replace it.
			raiseIncomplete(conds, reason, msg)
			// Design 34's report leads on all four conditions, or a lasting route
			// error would hide on Ready that the route may be open.
			if w := gw.withhold; w != nil && w.reason == ReasonAuthPolicyNotAsServed {
				reason, msg = w.reason, w.message+" | "+reason+": "+msg
			}
			conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, reason, msg)
			// Assert Degraded, do not merely set the phase. CondDegraded is owned
			// and non-sticky, so a path that sets the phase without the condition
			// actively CLEARS it — and design 10 alerts on the condition, so this
			// would page nobody while the agent was unreachable. The identical
			// defect is recorded in phaseRollout, on the WorkloadUnavailable
			// branch; it was reintroduced here and caught by the independent
			// review of A6.10.
			// An Agent a Create is still bringing up was never serving, so the
			// aggregation says Pending, not Degraded (design 03 §3.3.1).
			if status.Auth != nil && status.Auth.Mode == "" && status.Auth.Transaction != nil &&
				status.Auth.Transaction.Kind == TxCreate {
				status.Phase = assaydv1alpha1.PhasePending
			} else {
				conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reason, msg)
				status.Phase = assaydv1alpha1.PhaseDegraded
			}
		} else if tx, held := authTransaction(status), heldAbove(conds); tx != nil && (tx.Kind == TxCreate ||
			(tx.Kind == TxLock && (held || isReCreation(status.Auth) ||
				(tx.Deadline != nil && !time.Now().Before(tx.Deadline.Time))))) {
			// A J2 or K2 Lock withholds Ready only once its deadline has passed:
			// before that its route serves as it did before the edit (design 03
			// §3.3.3's deadline table).
			// A lost race changes no condition of its own, but it must not let
			// Ready claim what the transaction knows is false: a Lock's route
			// serves with no policy, and a Create short of Served has not got a
			// route it has proved and converged (design 03 §3.3.3). The rollout
			// switch above sets Ready=True on every pass, so leaving Ready alone
			// here would claim exactly that. What does not happen is a page on
			// cache lag: a never-served Agent is Pending, and only an Agent
			// that was serving is Degraded, as on every other pass of its
			// transaction.
			// A Gateway-level hold, which reconcileGateway put back from the last
			// pass (design 03 A75), keeps its reason and withholds Ready for a J2
			// or K2 Lock too, as a held pass does; a missing-policy Lock keeps
			// AuthPolicyMissing, which outranks it.
			reason := ReasonAuthEnforcementPending
			if tx.Kind == TxLock {
				reason = ReasonAuthPolicyMissing
				if !isReCreation(status.Auth) {
					reason = ReasonAuthLockUnverified
				}
			}
			if held && !(tx.Kind == TxLock && isReCreation(status.Auth)) {
				reason = ReasonGatewayAuthPolicy
			}
			withholdReady(status, conds, gatewayOutcome{served: status.Auth.Mode != "" || tx.Kind == TxLock,
				withhold: &failure{reason, fmt.Sprintf("the -auth %s is in stage %s, and this pass lost "+
					"a race and is retried: %v", tx.Kind, tx.Stage, rerr)}})
		} else if w := gw.withhold; w != nil && (w.reason == ReasonGatewayAuthPolicy ||
			w.reason == ReasonServingRouteNotAccepted || w.reason == ReasonAuthPolicyNotAttached ||
			w.reason == ReasonAPIKeySourceEmpty || leadsNotAsServed(conds)) {
			// W1 on a served Agent, which reconcileGateway re-derives on a lost
			// race too: Ready stays withheld for the pass (design 03 A75).
			// A80 widens this arm to its two reasons, which is the one change
			// it makes outside its own judgement: for a served Agent with an
			// empty slot or a refused Adopt none of the other two arms fires,
			// so a restored report would come back beside Ready=True — the
			// defect one path over. A86's key-source half holds its claim on
			// a lost race too, and is admitted for the same reason. Design 34's is
			// asked of the condition, because a compile failure beside it keeps the
			// withhold.
			withholdReady(status, conds, gw)
		}
		return gatewayOutcome{}, rerr
	}
	// Design 37: after the Agent's own route, and never a cause of Ready=False.
	if err := r.publishAgentCallers(ctx, agent, runNS, status, conds); err != nil {
		gw.callersFailed = true
		gw.requeue = earliest(gw.requeue, agentCallersRetry)
	}
	withholdReady(status, conds, gw)
	return gw, nil
}

// phaseGatewayStatusGC reconciles the gateway route, writes status and collects
// garbage. It calls phaseGatewayStatus for the shared gateway/status logic, then
// does GC only after success. Design 02 A86.
func (r *AgentReconciler) phaseGatewayStatusGC(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string,
	owned []appsv1.Deployment, desire authDesire, cardRequeue time.Duration,
) (ctrl.Result, error) {
	gw, rerr := r.phaseGatewayStatus(ctx, agent, status, conds, runNS, desire)
	if rerr != nil {
		// phaseGatewayStatus already wrote status; return the error for backoff.
		return ctrl.Result{}, rerr
	}
	// A card that could not be fetched is retried here rather than in a sleep
	// inside the fetch, so one unreachable agent cannot delay another's reconcile.
	res := ctrl.Result{RequeueAfter: earliest(cardRequeue, gw.requeue)}
	routed := ""
	if gw.callersFailed {
		var err error
		if routed, err = r.agentsRouteRevision(ctx, agent, runNS); err != nil {
			// Which revision other Agents still call is unknown, so none goes.
			log.FromContext(ctx).Error(err, "old revisions are not collected on this pass")
			return res, nil
		}
	}
	// Collect AFTER the status that authorizes it is durable: a destructive act
	// ordered ahead of its own record is backwards, even when it converges.
	if gerr := r.collectGarbage(ctx, agent, runNS, owned, status, routed); gerr != nil {
		return ctrl.Result{}, gerr
	}
	return res, nil
}

// earliest is the sooner of two requeues, where zero means none.
func earliest(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// authHoldsPromotion says why a new revision may not be promoted, or "": the
// shared send predicate i1Hold (sendpredicates.go), on this reconciler's
// Gateway and this pass's pin.
func (r *AgentReconciler) authHoldsPromotion(status *assaydv1alpha1.AgentStatus, d authDesire,
	pin *releasePin) string {
	return i1Hold(r.Gateway, status, d, pin != nil)
}

// withholdReady applies design 03 §3.3.1's aggregation for the -auth step: a
// failing serving route makes Ready False, reason by cause, and the phase
// Degraded for an Agent that was serving or Pending for one being created. It
// never overrides a Ready that is already False: that cause is as real, and
// the -auth conditions are set either way.
func withholdReady(status *assaydv1alpha1.AgentStatus, conds *conditionSet, gw gatewayOutcome) {
	w := gw.withhold
	if w == nil {
		return
	}
	message := w.message
	if ready, ok := conds.get(assaydv1alpha1.CondReady); ok {
		if ready.Status != metav1.ConditionTrue {
			return
		}
		// A94: the gateway's failure still leads, with its reason and
		// message intact. Keep a serving revision's freshly computed Pod
		// cause alongside it rather than losing that independent diagnosis.
		if _, cause, found := strings.Cut(ready.Message, startCauseSep); found {
			message += startCauseSep + cause
		}
	}
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, w.reason, message)
	if gw.served {
		conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, w.reason, w.message)
		status.Phase = assaydv1alpha1.PhaseDegraded
		return
	}
	status.Phase = assaydv1alpha1.PhasePending
}

// reportUnreconcilable records why an Agent cannot be acted on, rather than
// error-looping with an empty status that says nothing.
func (r *AgentReconciler) reportUnreconcilable(ctx context.Context, agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus, conds *conditionSet) error {
	status.Phase = assaydv1alpha1.PhaseDegraded
	// Design 03 §3.1 puts the tier condition on EVERY Agent, and an Agent that
	// cannot be reconciled is still one. Owned and asserted nowhere else on this
	// path, it would otherwise be CLEARED here — so an Agent that went degraded
	// would silently lose the record of which tier it runs in.
	r.assessGovernance(conds, status)
	assessImageSignature(agent, conds)
	conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "NoWorkloadSpecified",
		"neither spec.runtime nor spec.external is set, so there is nothing to reconcile; "+
			"set exactly one of them")
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "NoWorkloadSpecified",
		"the agent specifies no workload")
	status.Conditions = conds.merge(agent.Status.Conditions)
	status.ObservedGeneration = agent.Generation
	return r.writeStatus(ctx, agent, status)
}

// reconcileExternal handles an agent that runs outside this cluster.
func (r *AgentReconciler) reconcileExternal(ctx context.Context, agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus, conds *conditionSet) (ctrl.Result, error) {
	status.Phase = assaydv1alpha1.PhasePending
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "ExternalRegistrationUnimplemented",
		"external agents need OAuth client provisioning (design 06) and card fetch (§3.4), "+
			"neither of which is implemented; the agent is held rather than reported ready")
	// Design 03 §3.1 puts GovernanceSkipped on EVERY Agent, not on the ones that
	// happen to run here. An external agent is the case where an ungoverned tier
	// matters most: nothing about it is in this cluster except the record.
	r.assessGovernance(conds, status)
	// An Agent edited from runtime to external keeps the route it published, and
	// no later pass reads its policy.
	r.seedForeign(agent, status, conds)
	r.seedNotAsServed(agent, status, conds)
	assessImageSignature(agent, conds)
	status.Conditions = conds.merge(agent.Status.Conditions)
	status.ObservedGeneration = agent.Generation
	return ctrl.Result{}, r.writeStatus(ctx, agent, status)
}

// ensureWorkload creates or updates the Deployment for one revision.
// RevisionDigestAnnotation records which projection a workload was rendered
// from. The Deployment's NAME carries only 40 bits, so the name alone cannot
// answer "is this the same revision?" — this can.
const RevisionDigestAnnotation = "assayd.dev/revision-digest"

// revisionCollisionError reports two different projections claiming one
// workload name. It is terminal by design: see ensureWorkload.
type revisionCollisionError struct {
	name, existing, desired string
	// shape is set on the Service paths when the refused object is ALSO a shape
	// this operator never renders. It is detail, never the ground: provenance
	// decides, and a wrong shape on an object that passes provenance is
	// converged rather than refused. It is here because "a Service that is not
	// this Agent's" is true and says nothing about urgency, where "and it is of
	// type ExternalName, resolving to elsewhere.example.com" says what the
	// object was for.
	shape *serviceShapeError
	// ns is the run namespace, set on the Service paths. The remedy every
	// message ends with is "delete that Service", and the run namespace is a
	// truncate-and-hash of the source namespace — nothing a human types from
	// memory — so a message that names only the object names half the command.
	// The shape errors carry it; these did not.
	ns string
	// kind names the object when it is not a Deployment, so a Service collision
	// does not report itself as a workload one and send an operator to the wrong
	// object. Empty means workload.
	kind string
	// role is set when the collision was found in STATUS rather than on a
	// workload, so the message can say "the active revision …" instead of
	// rendering a role name into a "workload %s" slot.
	role string
	// servingNow says a serving route EXISTS and names this object, so the
	// message can use the present tense and say the refusal withdraws nothing.
	// It is two facts, not one: the object belongs to the ACTIVE revision AND
	// the gateway is declared on. Gated on the revision alone it asserted a
	// route on the chart's default tier, where gateway.enabled is false and
	// reconcileGateway emits nothing — sending a reader to look for traffic
	// that is not flowing, on an object whose own GovernanceSkipped says the
	// gateway is disabled.
	servingNow bool
}

// routeNames answers whether a serving route exists and names this revision's
// Service — the condition under which a refusal's consequence is present tense
// rather than hypothetical.
//
// THREE facts, and each was added because two were measured to be not enough.
//   - The gateway is declared on. On the chart's default tier it is not,
//     reconcileGateway emits no route at all, and a message asserting one sends
//     the reader to look for traffic that is not flowing.
//   - The object belongs to the ACTIVE revision. One that never promoted has no
//     route whatever the gateway is doing — the fixture this amendment is built
//     on.
//   - `judgesServed`: design 03 has actually PUBLISHED a route. Promotion
//     happens before the -auth step, so an Agent can be active with no route at
//     all — an `oauth` Agent that never compiles is promoted and routeless, and
//     its own PolicyCompileFailed says "No route is published for this Agent"
//     while this claimed one carried traffic; an API-key `Create` still probing
//     has a PREPARED route with no backendRefs, and A75's hold parks one there
//     indefinitely, which is exactly when someone reads this. `judgesServed` is
//     false for both and true for a served Agent and a refused `Adopt`.
//
// It still reads no route object, so it over-claims for a route a human
// deleted; this refusal returns before the step that would rebuild it, and
// design 02 §5 carries that residue rather than pretending otherwise.
func (r *AgentReconciler) routeNames(status *assaydv1alpha1.AgentStatus, rev string) bool {
	return r.Gateway.Enabled && status.ActiveRevision == rev && judgesServed(status)
}

// servedRouteNote is what both Service refusals append when the object they
// refused belongs to the active revision. The missing-policy Lock says the same
// thing in the same words (authtxn.go): a report that does not say what is
// still flowing leaves the reader to guess.
const servedRouteNote = " This revision is the ACTIVE one, so its serving route already names " +
	"this Service and carries traffic to whatever it resolves to. The route is not withdrawn."

func (e *revisionCollisionError) Error() string {
	if e.kind == "service" {
		remedy := "To recover: delete that Service and let the operator recreate it."
		if e.servingNow {
			remedy += servedRouteNote
		}
		// A77 gave the Service path the workload's other two refusals, so it needs
		// the workload's other two messages. Rendering the digest-mismatch prose
		// for all three would have told an operator that two projections collided
		// when what actually happened is that nothing vouches for the object.
		// Present tense ONLY when a route exists and names it. Both grounds
		// asserted it unconditionally, and the fixture this amendment is built
		// on — a Service planted at a revision that never promotes — proves the
		// claim false in the same pass that writes it: the test asserts
		// activeRevision is empty and that no route names the object.
		names := "converging it WOULD point the serving route's backendRef at this object"
		if e.servingNow {
			names = "the serving route's backendRef names this object"
		}
		at := e.name
		if e.ns != "" {
			at = e.ns + "/" + e.name
		}
		if e.shape != nil {
			remedy = e.shape.detail() + " " + remedy
		}
		switch e.existing {
		case "(another agent's)":
			return fmt.Sprintf("service %s exists in the run namespace and does not carry this "+
				"Agent's UID, so this operator did not create it for this Agent. Refusing to "+
				"converge, because %s. %s", at, names, remedy)
		case "(no stamp)":
			return fmt.Sprintf("service %s carries no assayd.dev/revision-digest and nothing in "+
				"status vouches for it, so this operator cannot establish that it created it. "+
				"Refusing to converge, because %s. %s", at, names, remedy)
		}
		return fmt.Sprintf("service %s carries revision digest %s and this revision is %s. Two "+
			"different projections claim one revision name, so converging it would point this "+
			"revision's route at another projection's Pods. Refusing. %s",
			at, e.existing, e.desired, remedy)
	}
	if e.existing == "(another agent's)" {
		return fmt.Sprintf("workload %s exists in the run namespace and does not carry this Agent's UID, "+
			"so this operator did not create it for this Agent. Refusing to converge. To recover: delete "+
			"that Deployment and let the operator recreate it.", e.name)
	}
	if e.existing == "(no stamp)" {
		return fmt.Sprintf("workload %s carries no assayd.dev/revision-digest and nothing in status "+
			"vouches for it, so this operator cannot establish that it created it. Refusing to "+
			"converge. To recover: delete that Deployment and let the operator recreate it.", e.name)
	}
	if e.role != "" {
		return fmt.Sprintf("the %s revision %s was gated with digest %s and this spec projects to %s: "+
			"two different projections share one 40-bit revision name. Refusing, because promoting "+
			"this spec would serve it under the gate result the other one earned. To recover: revert "+
			"the spec, or change it so it no longer projects to the same name.",
			e.role, e.name, e.existing, e.desired)
	}
	return fmt.Sprintf("workload %s was rendered from revision digest %s and this spec projects to %s: "+
		"two different projections share one 40-bit name. Refusing to converge, because rewriting it "+
		"would serve this spec under the gate result the other revision earned. To recover: delete "+
		"that Deployment and let the operator recreate it.", e.name, e.existing, e.desired)
}

// reason names which of the three grounds refused this object.
//
// A77: the reason is the field an alert or a dashboard keys on, and all three
// grounds used to report `DigestMismatch` — so an operator whose object was
// refused for carrying no stamp was told two projections had collided. That is
// the same defect as rendering one ground's message for another, one field
// over, and rule 8 is about the reason naming the real cause.
func (e *revisionCollisionError) reason() string {
	switch e.existing {
	case "(another agent's)":
		return "ForeignObject"
	case "(no stamp)":
		return "Unstamped"
	}
	return "DigestMismatch"
}

// collisionAgainstStatus reports a desired revision whose NAME matches a
// recorded one while its identity does not. Status is written only by this
// controller through the status subresource, so it is the non-forgeable side of
// the comparison.
func collisionAgainstStatus(st *assaydv1alpha1.AgentStatus, rev, digest string) *revisionCollisionError {
	for _, r := range []struct{ role, name, dig string }{
		{"active", st.ActiveRevision, st.ActiveRevisionDigest},
		{"candidate", st.CandidateRevision, st.CandidateRevisionDigest},
	} {
		if r.name == rev && r.dig != "" && r.dig != digest {
			return &revisionCollisionError{role: r.role, name: r.name, existing: r.dig, desired: digest}
		}
	}
	return nil
}

// rejectedByAPIServer answers whether an API-server rejection is the object's
// fault rather than the moment's — a spec it will not take, or a policy that
// refuses the write — as opposed to something a retry fixes.
//
// It is written as a list of TRANSIENT reasons with everything else reported,
// not the other way round, because the failure that matters is the one nobody
// enumerated: a rejection that falls through unlisted writes no status at all,
// which is what `IsInvalid` alone did to every `Forbidden` from an admission
// policy.
func rejectedByAPIServer(err error) bool {
	switch {
	case err == nil:
		return false
	case apierrors.IsConflict(err), apierrors.IsNotFound(err), apierrors.IsAlreadyExists(err),
		apierrors.IsServerTimeout(err), apierrors.IsTimeout(err), apierrors.IsTooManyRequests(err),
		apierrors.IsInternalError(err), apierrors.IsServiceUnavailable(err),
		apierrors.IsUnexpectedServerError(err):
		return false
	}
	// Anything the API server answered WITH A STATUS, that is not one of the
	// above, is the object's or the policy's fault and must be reported. A
	// transport failure carries no status and is left to the caller's retry.
	var status apierrors.APIStatus
	return errors.As(err, &status)
}

// namespaceIsTerminating confirms that the run namespace is actually
// terminating, with an uncached read. A webhook can forge
// NamespaceTerminatingCause with varying text; trusting the error alone
// drives a status-write loop.
func (r *AgentReconciler) namespaceIsTerminating(ctx context.Context, runNS string) bool {
	var ns corev1.Namespace
	if err := r.reader().Get(ctx, types.NamespacedName{Name: runNS}, &ns); err != nil {
		// A failed live read cannot confirm termination, so the refusal is
		// reported as the ordinary refusal it is. A NotFound is not proof
		// either: the name may never have been created by this operator.
		// Any other error is logged.
		if !apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("uncached namespace read failed during termination confirmation",
				"namespace", runNS, "error", err.Error())
		}
		return false
	}
	return !ns.DeletionTimestamp.IsZero() || ns.Status.Phase == corev1.NamespaceTerminating
}

// activeRevisionUnaddressable returns a message when the ACTIVE revision is not
// the desired one and its Service exists but can carry no traffic, and "" in
// every other case. It READS and reports; it writes nothing.
//
// Anything it cannot establish is not reported: a read error, a missing
// Service, or an active revision that is also the desired one — that last is
// ensureService's own business and has already been converged or refused on
// this pass.
func (r *AgentReconciler) activeRevisionUnaddressable(ctx context.Context,
	agent *assaydv1alpha1.Agent, runNS string, status *assaydv1alpha1.AgentStatus, desired string,
) string {
	active := status.ActiveRevision
	if active == "" || active == desired {
		return ""
	}
	name := WorkloadName(agent.Name, active)
	var svc corev1.Service
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, &svc); err != nil {
		return ""
	}
	if svc.Spec.ClusterIP != "" && svc.Spec.ClusterIP != corev1.ClusterIPNone {
		return ""
	}
	// The remedy NEVER says to remove the object. Following that advice was
	// measured by round three of A77's review: with the gateway on, the route
	// then named nothing and the Agent read Pending/RouteApplyFailed on every
	// pass; with it off, the Agent read Ready=True/Available with no Service
	// at all and nothing reporting it. Reverting the edit makes the broken
	// revision the desired one again, and the operator then replaces its own
	// Service itself (§3.2); promotion of the new revision moves the route off
	// it. Those are the two things a user can do.
	//
	// What this does NOT claim is that traffic stops. A headless Service with a
	// selector still has EndpointSlices, and a gateway that routes to endpoints
	// may reach the Pods through it; what is certain is that nothing addressing
	// the ClusterIP does, the operator's own card fetch included.
	return fmt.Sprintf("the ACTIVE revision %s remains selected, and its Service %s/%s has no "+
		"ClusterIP (spec.clusterIP %q), so nothing that addresses the revision by ClusterIP "+
		"reaches it, this operator's card fetch included; whether the gateway still delivers "+
		"to it through its endpoints is not checked. This operator converges only the DESIRED "+
		"revision (%s), so it will not repair this Service while %s is desired. To recover: "+
		"restore the inputs that produced %s, so it becomes desired and the operator can "+
		"replace its recorded Service, or resolve the candidate's blockers so a new revision "+
		"can promote. If a Gateway route still names this Service, leave it in place meanwhile.",
		active, runNS, name, svc.Spec.ClusterIP, desired, desired, active)
}

// RefusedServiceRecheck is how soon a revision Service the operator refused is
// looked at again.
//
// It exists because the remedy every refusal message names is a human deleting
// that Service, and nothing turns that deletion into a reconcile:
// SetupWithManager watches no corev1.Service, and a refused object carries none
// of the labels byAgentLabels maps on even if it did. Without a requeue the
// Agent stayed Degraded until the manager's default resync — a message
// promising a recovery that arrives hours later is the bound rule 7 forbids.
const RefusedServiceRecheck = time.Minute

// carryGatewayReport re-asserts design 03's two owned, non-sticky conditions
// from what an earlier pass stored.
//
// Both are asserted only by the -auth step. An exit that returns BEFORE it
// asserts neither, and merge then CLEARS an owned type this pass did not
// assert — so a refusal unrelated to the gateway silently retracted A81's
// announced fail-open (`PolicyApplyIncomplete=AuthPolicyNotAttached`) and
// `PolicyCompileFailed`, on an Agent whose route is still published and still
// carrying traffic. Measured on a served `auth: none` Agent whose own Service
// was patched to NodePort. That is the A47 defect (§11), and these exits have
// checked nothing that would justify withdrawing either report.
// GovernanceSkipped needs no carry: it is sticky.
//
// Marked `carried`, for the reason carriedNote gives: a pass that returns here
// re-read nothing, so what it re-asserts can outlive its cause.
//
// WHY THIS IS NOT FOLDED INTO seedStoredAbove, which is the obvious home and
// was proposed in review. That function runs on EVERY pass, including the ones
// that go on to the -auth step, and the step withdraws only the reasons
// carriedReason lists — a one-direction invariant `a80Carried` documents and
// TestSeedAndWithdrawAreTheSameSet pins. Seeding `PolicyCompileFailed` there
// would never be withdrawn at all (nothing before the step sets it and the step
// only ever sets it on a FAILING compile), so a stale True would survive the
// pass that should have cleared it and never clear again — exactly the silent
// failure that invariant exists to prevent. Broadening the seed to any reason
// means broadening the withdrawal, which is design 03's approved-slice
// machinery (A75, A80, A81). This helper is safe precisely because it is called
// only from exits that RETURN immediately, so nothing it asserts is ever seen
// by the -auth step in the same pass. The cost is that it covers the exits it
// is called from and no others; design 02 §5 names the ones still uncovered.
func (r *AgentReconciler) carryGatewayReport(conds *conditionSet, agent *assaydv1alpha1.Agent) {
	// Nothing to carry with the gateway off: neither condition is raised there,
	// and re-asserting a stale one from an install that was flipped off would
	// keep a report a normal pass clears. seedStoredAbove returns here too.
	if !r.Gateway.Enabled {
		return
	}
	for _, t := range []assaydv1alpha1.ConditionType{
		assaydv1alpha1.CondPolicyApplyIncomplete,
		assaydv1alpha1.CondPolicyCompileFailed,
	} {
		// Never over a value THIS pass derived, matching every carry in
		// seedStoredAbove. assessGovernance raises PolicyApplyIncomplete for a
		// Lock in flight before this runs, and carry() bypasses raiseIncomplete's
		// precedence order entirely, so an unguarded carry can demote a live
		// assertion to a stored one.
		if _, set := conds.get(t); set {
			continue
		}
		c := meta.FindStatusCondition(agent.Status.Conditions, string(t))
		if c == nil {
			continue
		}
		// Each half gets the note that is TRUE of it. carriedNote says the pass
		// re-read neither the Gateway nor the key source, which is the right
		// account of PolicyApplyIncomplete's reasons and the wrong one for a
		// compile: the compiler reads the spec and status.auth, not the Gateway.
		note := carriedNote
		if t == assaydv1alpha1.CondPolicyCompileFailed {
			note = compileCarriedNote
		}
		// ONCE. `c` is what the LAST refusing pass wrote, note included, and a
		// refusal requeues every minute while also re-enqueuing itself — the
		// status write is its own trigger, since SetupWithManager takes
		// For(&Agent{}) with no generation predicate. Appending unconditionally
		// grew the message by the note's length every pass until the backstop
		// truncated it: A81's own shipped bug, in new code, reproduced by the
		// fourth review at 142 copies of one sentence in a 32768-rune condition
		// whose real cause was its first thirty bytes. carried() guards the same
		// way twenty lines away, and this is why.
		held := *c
		if !strings.HasSuffix(held.Message, note) {
			held.Message += note
		}
		conds.carry(held)
	}
}

// compileCarriedNote is carryGatewayReport's note for PolicyCompileFailed.
//
// The compile is a pure function of the spec and status.auth, both available
// before the -auth step — so unlike PolicyApplyIncomplete this is not "the
// Gateway was not read again". It is that the step which compiles did not run,
// which has a consequence worth stating to whoever is looking: an owner who
// fixes the spec cannot clear this while the refusal stands, because the
// refusal returns before the compiler. Design 02 §5 carries it.
const compileCarriedNote = " | carried as the last pass that compiled the policy stored it; this " +
	"pass returned before the -auth step, so a spec fixed since then has not been compiled and " +
	"this will not clear until the refusal above is resolved (design 02 A77)"

// reportCollision is the single exit for every collision path, so none of them
// can drift into asserting a different set of conditions than the others.
func (r *AgentReconciler) reportCollision(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, c *revisionCollisionError) error {
	// Same reason as the shape refusal's: this exit precedes the -auth step.
	r.carryGatewayReport(conds, agent)
	conds.set(assaydv1alpha1.CondRevisionHashCollision, metav1.ConditionTrue, c.reason(), c.Error())
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "RevisionHashCollision", c.Error())
	// Degraded is asserted, not merely implied by the phase. CondDegraded is
	// owned and non-sticky, so a path that sets the phase and stays silent
	// actively CLEARS the condition — and a suspected chosen collision is the
	// worst state this machine has, which is exactly when an alert keyed on the
	// condition must not go quiet.
	conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "RevisionHashCollision", c.Error())
	status.Phase = assaydv1alpha1.PhaseDegraded
	status.Conditions = conds.merge(agent.Status.Conditions)
	status.ObservedGeneration = agent.Generation
	return r.writeStatus(ctx, agent, status)
}

// revisionAvailable answers whether a NAMED revision has available replicas,
// as opposed to workloadAvailable, which only ever answers for the desired one.
// An error is reported as unavailable: claiming a revision is serving because
// the API server did not answer is the loud-and-wrong of rule 8.
func (r *AgentReconciler) revisionAvailable(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev, digest string) bool {
	ok, err := r.workloadAvailable(ctx, agent, runNS, rev, digest)
	return err == nil && ok
}

// resolveEnvSources reads every ConfigMap and Secret the runtime references and
// returns their content digests. A source that does not exist, or that the
// operator may not read, is returned as unresolved rather than as an error: the
// two are the same fact to an Agent — its behaviour is not knowable — and both
// must stop the revision rather than produce a partial identity.
func (r *AgentReconciler) resolveEnvSources(ctx context.Context, agent *assaydv1alpha1.Agent) (
	revision.Resolved, map[revision.SourceRef]*sourceBuffer, []revision.SourceRef, error) {
	return resolveEnvSourcesFrom(ctx, r.Client, agent)
}

// resolveEnvSourcesFrom is resolveEnvSources through any reader, so the eval
// controller can compute the digest the current spec mints exactly as the
// Agent reconciler does (specDigestOf).
func resolveEnvSourcesFrom(ctx context.Context, reader client.Reader, agent *assaydv1alpha1.Agent) (
	revision.Resolved, map[revision.SourceRef]*sourceBuffer, []revision.SourceRef, error) {
	refs := revision.EnvSources(agent.Spec)
	if len(refs) == 0 {
		return nil, nil, nil, nil
	}
	out := revision.Resolved{}
	// ONE read fills both. A35's copies are created from these exact bytes, never
	// from a second read (A39).
	buffers := map[revision.SourceRef]*sourceBuffer{}
	var unresolved []revision.SourceRef
	for _, ref := range refs {
		key := types.NamespacedName{Namespace: agent.Namespace, Name: ref.Name}
		switch ref.Kind {
		case "ConfigMap":
			var cm corev1.ConfigMap
			if err := reader.Get(ctx, key, &cm); err != nil {
				if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
					unresolved = append(unresolved, ref)
					continue
				}
				return nil, nil, nil, fmt.Errorf("read %s for %s: %w", ref, agent.Name, err)
			}
			d := revision.ContentDigest(cm.Data, cm.BinaryData)
			out[ref] = d
			buffers[ref] = &sourceBuffer{data: cm.Data, binary: cm.BinaryData, digest: d}
		case "Secret":
			var sec corev1.Secret
			if err := reader.Get(ctx, key, &sec); err != nil {
				if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
					unresolved = append(unresolved, ref)
					continue
				}
				return nil, nil, nil, fmt.Errorf("read %s for %s: %w", ref, agent.Name, err)
			}
			// StringData is a write-only convenience the API server folds into
			// Data, so reading Data alone is complete.
			d := revision.ContentDigest(nil, sec.Data)
			out[ref] = d
			buffers[ref] = &sourceBuffer{binary: sec.Data, digest: d}
		}
	}
	return out, buffers, unresolved, nil
}

// reportUnresolvedSources is the A20 failure path: no new revision or workload,
// and a condition naming what could not be read.
func (r *AgentReconciler) reportUnresolvedSources(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, unresolved []revision.SourceRef, cause error) (time.Duration, error) {
	r.assessGates(agent, r.gateModeOf(agent), conds, "", "")
	r.assessSandbox(agent, conds)
	r.assessTaskState(agent, status, conds)
	r.assessGovernance(conds, status)
	// This path returns before seedStoredAbove, and an unresolved source can last
	// for as long as nobody creates it. Neither report of a policy that is not
	// this Agent's own as served may read as cleared for that long.
	r.seedForeign(agent, status, conds)
	r.seedNotAsServed(agent, status, conds)
	assessImageSignature(agent, conds)

	names := make([]string, 0, len(unresolved))
	for _, u := range unresolved {
		names = append(names, u.String())
	}
	msg := cause.Error()
	if len(names) > 0 {
		msg = fmt.Sprintf("%s: %s. Create them, or remove the reference from spec.runtime",
			strings.Join(names, ", "), cause)
	}
	conds.set(assaydv1alpha1.CondEnvSourceUnresolved, metav1.ConditionTrue, "Unresolved", msg)
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, "EnvSourceUnresolved", msg)
	status.Phase = assaydv1alpha1.PhasePending

	// Existing workloads still need ingress convergence (Design 07 A10).
	// Keep the material diagnosis; report and retry ingress independently.
	var retryAfter time.Duration
	if err := r.convergeIngressPolicyOnly(ctx, agent); err != nil {
		rerr := (*runNamespaceError)(nil)
		if errors.As(err, &rerr) {
			conds.set(assaydv1alpha1.CondRunNamespaceUnavailable, metav1.ConditionTrue, rerr.reason, rerr.message)
			retryAfter = 5 * time.Second
			if rerr.terminal {
				conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, "RunNamespaceUnavailable", rerr.message)
				status.Phase = assaydv1alpha1.PhaseDegraded
				retryAfter = CardDriftInterval
			}
		} else {
			return 0, err
		}
	}

	status.Conditions = conds.merge(agent.Status.Conditions)
	status.ObservedGeneration = agent.Generation
	return retryAfter, r.writeStatus(ctx, agent, status)
}

func (r *AgentReconciler) ensureWorkload(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev, digest string,
	status *assaydv1alpha1.AgentStatus, material map[revision.SourceRef]string, windowRefused windowRefusals) error {
	desired := r.deploymentFor(agent, runNS, rev, material)
	if desired.Annotations == nil {
		desired.Annotations = map[string]string{}
	}
	desired.Annotations[RevisionDigestAnnotation] = digest
	// No ownerReference: the Deployment is in the run namespace and the Agent is
	// not, and a cross-namespace owner reference is treated as absent (A44/A60).
	// Provenance is the name, the assayd.dev/agent-uid label and the
	// status-vouched digest; the finalizer collects it.

	var existing appsv1.Deployment
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), &existing)
	switch {
	case apierrors.IsNotFound(err):
		err := r.Create(ctx, desired)
		if apierrors.IsAlreadyExists(err) {
			// Return, do NOT recurse. The client reads Deployments from an informer
			// cache that does not reflect this Create for some milliseconds, so
			// Get→NotFound, Create→AlreadyExists is the routine read-after-write
			// case — and recursing there grew stack depth and API Creates 1:1 with
			// cache lag, measured at 1500 frames for 1500 stale Gets. A stalled
			// watch would turn that into a fatal stack overflow of the only control
			// plane, plus a Create storm on the way down. The reconciler is
			// level-triggered; controller-runtime requeues with backoff.
			return fmt.Errorf("workload %s appeared between the read and the create; "+
				"requeueing to validate it: %w", desired.Name, err)
		}

		if err != nil {
			return &workloadWriteError{kind: "Deployment", verb: "create", name: desired.Name, cause: err}
		}
		return nil
	case err != nil:
		return fmt.Errorf("get workload %s: %w", desired.Name, err)
	}

	// A workload that exists under this name but was rendered from a DIFFERENT
	// projection is a hash collision, not a drifted revision. Converging it is
	// the whole payload of a chosen 40-bit collision: the safe spec passes its
	// gate as revision H, the malicious spec computes the same H, and the block
	// below — which exists to correct out-of-band drift — rewrites H's pod
	// template to the malicious image while status still names the revision that
	// passed. Stop before that, and say why.
	//
	// An ABSENT annotation is not a mismatch: a workload created before this
	// field existed carries no digest, and treating unknown as collision would
	// wedge every upgraded cluster. It is adopted and stamped on the next
	// converge.
	// Corroboration — status was checked first, above. A workload carrying no
	// stamp is REFUSED, not adopted.
	//
	// An earlier version adopted it and stamped it from the current spec, on the
	// reasoning that a workload predating the field would otherwise wedge an
	// upgraded cluster. There is no such workload: assayd is unreleased, so the
	// migration had nothing to migrate and was purely an attack surface —
	// stripping the annotation made the operator rewrite the pod template from
	// whatever spec was current and stamp the result as legitimate. Legacy
	// identity must never be reconstructed from current spec; that is the
	// collision payload with an extra step.
	// Refuse when nothing NON-FORGEABLE vouches for this name/digest pair, and
	// not merely when the annotation is missing.
	//
	// The wider rule was a regression: a principal with only deployments/patch
	// could strip the stamp AND rewrite the image, and the workload then stayed
	// terminally refused with the attacker's pods running — where before it
	// self-healed, because the template rewrite below corrects out-of-band drift.
	// The sequence r8 BLOCKER 3 describes additionally needs agents/update to
	// write a colliding spec, and collisionAgainstStatus above already refuses
	// that before this code runs. So the wider rule protected nothing and traded
	// a self-correcting drift for a permanent one.
	//
	// status is written only by this controller through the status subresource,
	// so consulting it is not "reconstructing identity from current spec".
	// The digest comparison here is EQUIVALENT to comparing names alone, and that
	// is worth stating because a mutation shows it is unpinned. A name that
	// matches with a DIFFERENT digest was already refused by
	// collisionAgainstStatus at the top of Reconcile, so by the time this runs a
	// matching name implies a matching digest — unless status held a name with no
	// digest, which TestNameAndDigestAreAlwaysWrittenTogether rules out. It is
	// written on the digest anyway so that every provenance test in this file
	// reads the same way and none has to be re-derived as safe.
	vouched := (status.ActiveRevision == rev && status.ActiveRevisionDigest == digest) ||
		(status.CandidateRevision == rev && status.CandidateRevisionDigest == digest)
	existingDigest, stamped := existing.Annotations[RevisionDigestAnnotation]
	switch {
	case existing.Labels[LabelAgentUID] != string(agent.UID):
		// A60: AlreadyExists is never provenance. An object under this name that
		// does not carry this Agent's UID is someone else's, and is refused whole
		// rather than converged.
		return &revisionCollisionError{name: existing.Name, existing: "(another agent's)", desired: digest}
	case stamped && existingDigest != digest:
		return &revisionCollisionError{name: existing.Name, existing: existingDigest, desired: digest}
	case !stamped && !vouched:
		return &revisionCollisionError{name: existing.Name, existing: "(no stamp)", desired: digest}
	}

	// Reconcile the WHOLE template, not just replicas. Two reasons, and the
	// second is the important one:
	//
	//  1. A12's policy-surface fields (resources, port) are "applied in place",
	//     and they reach the pod template — syncing only replicas made raising
	//     memory to stop OOM kills a silent no-op on a green agent.
	//  2. Out-of-band drift must be corrected. Without this, anyone with
	//     deployments/update could rewrite the image of a gated revision: the gate
	//     passed on X, the pods run Y, and the CR asserts X. That bypasses
	//     ADR-0006 entirely and makes the hardening below a create-time decoration
	//     rather than an invariant.
	if !templateEquivalent(&existing, desired) || existing.Annotations[RevisionDigestAnnotation] != digest {
		if existing.Annotations == nil {
			existing.Annotations = map[string]string{}
		}
		existing.Annotations[RevisionDigestAnnotation] = digest
		existing.Spec.Replicas = desired.Spec.Replicas
		// ensureMinReady finds a Deployment by its labels, and this one was
		// found by its name, so its labels may be gone.
		existing.Spec.MinReadySeconds = desired.Spec.MinReadySeconds
		existing.Spec.Template = desired.Spec.Template
		// This write supersedes any earlier window-only refusal of this object.
		delete(windowRefused, existing.UID)
		if err := r.Update(ctx, &existing); err != nil {
			return &workloadWriteError{kind: "Deployment", verb: "converge", name: existing.Name, cause: err}
		}
		return nil
	}
	// A name-resolved Deployment that passed the provenance checks above
	// may be absent from the label-selected window sweep. Do not require
	// template or stamp drift to write its window. The window-only refusal
	// rule is the same as for a Deployment found by the sweep.
	if existing.Labels[LabelAgent] != agent.Name || !isRevisionWorkload(agent, &existing) {
		return r.ensureDeploymentMinReady(ctx, &existing, windowRefused)
	}
	return nil
}

// workloadWriteError is a failed create or update of a revision's Deployment,
// or of the ServiceAccount it runs as.
// It marks the WRITE apart from the read before it, so Reconcile can report a
// write the API server refused without calling a failed read a rejected render.
type workloadWriteError struct {
	kind, verb, name string
	cause            error
}

func (e *workloadWriteError) Error() string {
	return fmt.Sprintf("%s workload %s: %v", e.verb, e.name, e.cause)
}

func (e *workloadWriteError) Unwrap() error { return e.cause }

// templateEquivalent reports whether a workload already matches what this
// revision and its current policy fields ask for.
//
// Two comparisons, because neither alone is correct. The API server defaults
// many PodSpec fields on write (terminationGracePeriodSeconds, dnsPolicy,
// scheduler name…), so an exact comparison of the whole template would never
// converge and the operator would rewrite the Deployment forever. But a
// derivative comparison IGNORES fields that are empty in `desired`, so clearing
// a value is invisible to it — dropping one key from a resource map leaves the
// stale entry, because every key that remains still matches, and an operator
// removing a request would get a green agent and no change.
//
// So: the container is fully owned by this operator and is compared EXACTLY,
// which sees removals; the surrounding PodSpec is compared derivatively, which
// tolerates server defaulting.
func templateEquivalent(existing, desired *appsv1.Deployment) bool {
	if existing.Spec.Replicas == nil || desired.Spec.Replicas == nil ||
		*existing.Spec.Replicas != *desired.Spec.Replicas {
		return false
	}
	return podSpecEquivalent(existing.Spec.Template.Spec, desired.Spec.Template.Spec)
}

// podSpecEquivalent compares the WHOLE pod spec exactly.
//
// It used to compare containers exactly and the surrounding PodSpec
// derivatively — which skipped every field unset in desired, and deploymentFor
// set none of them. An injected initContainer with an escalated
// serviceAccountName therefore survived reconciliation forever: arbitrary code
// before the agent starts, holding a token the same edit could grant. That is a
// more complete bypass than the image swap this drift correction was built for,
// and it hid behind container-level tests that all passed.
//
// The lesson generalizes past this function: apimachinery's derivative
// comparison skips zero values for Slice, String, Map and Ptr kinds, so ANY
// object compared that way has a hole shaped like the fields its renderer does
// not set. The fix is always the same — own the fields, then compare exactly.
func podSpecEquivalent(existing, desired corev1.PodSpec) bool {
	e, d := *existing.DeepCopy(), *desired.DeepCopy()
	// DeprecatedServiceAccount is mirrored from ServiceAccountName by admission
	// and cannot be set independently, so comparing it would never converge.
	e.DeprecatedServiceAccount, d.DeprecatedServiceAccount = "", ""
	return equality.Semantic.DeepEqual(e, d)
}

// deploymentFor renders one revision's workload. Design 02 §6: non-root,
// read-only rootfs, seccomp — applied to every agent, not only sandboxed ones,
// since the sandbox fallback path must be no weaker than the default path.
func (r *AgentReconciler) deploymentFor(agent *assaydv1alpha1.Agent, runNS, rev string,
	material map[revision.SourceRef]string) *appsv1.Deployment {
	rt := agent.Spec.Runtime
	// The selector is {agent, revision}; the object and its Pods additionally
	// carry the Agent's UID (provenance, A60) and the Agent's OWN namespace —
	// the SVID path segment reads that label, so the move to the run namespace
	// is invisible to authorization (A59).
	selector := map[string]string{
		LabelAgent:    agent.Name,
		LabelRevision: rev,
	}
	labels := map[string]string{
		LabelAgent:          agent.Name,
		LabelRevision:       rev,
		LabelAgentUID:       string(agent.UID),
		LabelAgentNamespace: agent.Namespace,
	}
	replicas := rt.Replicas
	if replicas == 0 {
		replicas = 1
	}
	// A sandboxed agent is a stateful singleton; admission rejects replicas>1 with
	// a sandbox, and this is the belt to that braces.
	if rt.Sandbox != nil {
		replicas = 1
	}

	yes, no := ptr(true), ptr(false)
	injected := r.injectedEnvFor(agent)
	workload := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      WorkloadName(agent.Name, rev),
			Namespace: runNS,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas:        &replicas,
			MinReadySeconds: minReadySeconds,
			Selector:        &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   yes,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					// An agent has no reason to hold an API token, and turning this
					// off closes the exfil path an injected initContainer would use.
					AutomountServiceAccountToken: no,
					// Named explicitly so a tampered value is a difference rather than
					// a field the operator never had an opinion about. A real cluster's
					// ServiceAccount admission plugin defaults this to "default";
					// envtest does not, so leaving it unset would make the two
					// environments disagree about what "unchanged" means.
					ServiceAccountName: "default",
					// The four fields the API server defaults on a pod template. Set
					// here so read-back matches and the PodSpec can be compared
					// exactly; unset, each was a hole rather than a default.
					RestartPolicy:                 corev1.RestartPolicyAlways,
					TerminationGracePeriodSeconds: ptr(PodGraceSeconds(r.DrainDeadline)),
					DNSPolicy:                     corev1.DNSClusterFirst,
					SchedulerName:                 corev1.DefaultSchedulerName,
					Containers: []corev1.Container{{
						Name:      agentContainer,
						Image:     rt.Image,
						Resources: rt.Resources,
						Env:       withInjectedEnv(rewriteEnv(rt.Env, material), injected),
						EnvFrom:   rewriteEnvFrom(rt.EnvFrom, material),
						Ports: []corev1.ContainerPort{{
							Name:          "a2a",
							ContainerPort: port(rt),
							// Set explicitly rather than left to defaulting, so drift is visible.
							Protocol: corev1.ProtocolTCP,
						}},
						// These three were previously left unset and therefore exempted from
						// comparison, which made them unreverted drift rather than defaults.
						// The sharp one is the pull policy: `Never` tells the kubelet to use
						// whatever local image already carries this tag, so reverting the tag
						// corrects nothing, and nothing pulls so nothing is signature-checked
						// (ADR-0019). Always is deliberate — assayd permits tags, and a tag
						// does not identify content.
						ImagePullPolicy: corev1.PullAlways,
						// The kubelet reads up to 4KB from this path into pod status, which
						// anyone with pod-get can read.
						TerminationMessagePath:   corev1.TerminationMessagePathDefault,
						TerminationMessagePolicy: corev1.TerminationMessageReadFile,
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: no,
							ReadOnlyRootFilesystem:   yes,
							RunAsNonRoot:             yes,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}
	pod, account := &workload.Spec.Template.Spec, ToolCallerAccountName(agent.Name)
	withCallerTokens(pod, account, toolTokenVolume, toolTokenMountDir, injected.toolTokens())
	withCallerTokens(pod, account, agentTokenVolume, agentTokenMountDir, injected.agentTokens())
	return workload
}

// injectedEnvFor returns the per-Agent InjectedEnvConfig, with ToolHost set
// when the gateway is enabled and the tool binding is complete (design 30), and
// the Agents it calls when the gateway is enabled (design 37).
func (r *AgentReconciler) injectedEnvFor(agent *assaydv1alpha1.Agent) InjectedEnvConfig {
	cfg := r.InjectedEnv
	if r.Gateway.Enabled && len(agent.Spec.Agents) > 0 {
		cfg.AgentGatewayURL = r.Gateway.ServingURL
		for _, called := range agent.Spec.Agents {
			// A host too long for a route is one no Agent can be called at, and
			// that Agent's AgentCallersApplied says so. A file of that name could
			// keep the Pods from starting.
			if host := r.Gateway.AgentsHostname(called.Name, agent.Namespace); len(host) <= maxHostnameLen {
				cfg.AgentHosts = append(cfg.AgentHosts, host)
			}
		}
		// Sorted, so that reordering the list restarts no Pod.
		sort.Strings(cfg.AgentHosts)
	}
	// Design 30: a tool host is injected only when the gateway URL is set and
	// the tool binding is complete (backendRef and allowedTools present).
	if !r.Gateway.Enabled || cfg.GatewayURL == "" {
		return cfg
	}
	for _, binding := range sortedToolBindings(agent.Spec.Tools) {
		if !toolBindingComplete(&binding) {
			continue
		}
		tool := InjectedTool{
			HostPrefix: binding.HostPrefix,
			Host:       ToolBindingHostname(agent.Name, agent.Namespace, binding.HostPrefix, r.Gateway.HostnameSuffix),
		}
		if binding.CallerAuth != "" {
			tool.TokenFile = toolTokenMountDir + "/" + toolTokenPath(binding.HostPrefix)
		}
		if binding.HostPrefix == "" {
			cfg.ToolHost, cfg.ToolTokenFile = tool.Host, tool.TokenFile
		} else {
			cfg.PrefixedTools = append(cfg.PrefixedTools, tool)
		}
	}
	return cfg
}

// workloadAvailable reports whether a revision has at least one available
// replica, through the manager's client. It is the shared send predicate
// workloadAvailableIn (sendpredicates.go), which the eval controller calls too.
func (r *AgentReconciler) workloadAvailable(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, rev, digest string) (bool, error) {
	return workloadAvailableIn(ctx, r.Client, agent, runNS, rev, digest, false)
}

// assessGates sets the gate reasons that can be decided before the card fetch,
// the I1 hold and the verdict are known (design 16 §1.1, "Where each reason
// is set"). Every other GatesPassed reason is set inside the rollout switch,
// in the branch the pass takes. desired and desiredDigest name the revision
// this pass converges, or are empty on a path that minted none.
func (r *AgentReconciler) assessGates(agent *assaydv1alpha1.Agent, mode gateMode, c *conditionSet,
	desired, desiredDigest string) {
	switch mode {
	// The no-gates case comes FIRST, and deliberately. With nothing declared to
	// gate, detection cannot change the outcome — the agent promotes either way —
	// so reporting "holding rather than promoting ungated" on an agent that just
	// promoted would be loud and wrong, which is exactly what NFR-8 forbids.
	case gateNone:
		removed := removedGateNote(agent.Status.Eval, desired, desiredDigest,
			agent.Status.ActiveRevisionDigest, specPinDigest(agent))
		c.set(assaydv1alpha1.CondGatesSkipped, metav1.ConditionTrue, "NoGatesDeclared",
			"no spec.gates are declared, so this rollout is not eval-gated"+removed)
		// GatesPassed is sticky, so on an Agent whose gate was removed it would
		// keep EvalFailed, say, beside a revision it no longer describes. It
		// flips instead, naming status.activeRevision as the pass found it
		// (Q9, A5; A20.23 declined, #121). An Agent that never had it does not
		// get it. A pass that promotes names the revision it promotes instead,
		// in the promotion branch, with the same text.
		if findCondition(agent.Status.Conditions, string(assaydv1alpha1.CondGatesPassed)) != nil {
			c.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, "NoGatesDeclared",
				removedGateMessage(agent.Status.ActiveRevision, agent.Status.ActiveRevisionDigest, removed))
		}
	case gateUnwired:
		// Gates ARE declared and we cannot tell whether the CRD is present. Hold,
		// and say exactly that.
		c.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, "GateDetectionUnwired",
			"the operator was built without EvalSuite detection, so it cannot tell whether "+
				"this rollout should be eval-gated; holding rather than promoting ungated")
	case gateCRDAbsent:
		c.set(assaydv1alpha1.CondGatesSkipped, metav1.ConditionTrue, "EvalSuiteCRDAbsent",
			"the EvalSuite CRD is not installed, so this rollout is NOT eval-gated (design 02 §3.3, core tier). "+
				"Apply the chart's CRDs (docs/install.md, upgrading), then trigger a reconcile after the configured discovery interval (default 30 s)")
	case gateEnforced:
		// A pin naming the revision serving, which status.eval's pair records
		// no Passed verdict for, bypasses the gate (design 16 Q5 (a)). Derived
		// here too, from status as the pass found it, so a pass that returns
		// early still says so.
		if msg := servingPinBypass(agent, &agent.Status, ""); msg != "" {
			c.set(assaydv1alpha1.CondGatesBypassed, metav1.ConditionTrue, ReasonPinnedRollback, msg)
		}
		// The unpassed statement, from status as the pass found it, so a
		// pass that returns early, a refused pin's included, still carries it
		// (design 16 A25.1). The block after the rollout switch derives it
		// again from the status the pass leaves.
		if msg := activeRevisionPassUnrecorded(agent, &agent.Status); msg != "" {
			c.set(assaydv1alpha1.CondActiveRevisionPassUnrecorded, metav1.ConditionTrue,
				ReasonNoPassedVerdictRecorded, msg)
		}
	}
}

// removedGateMessage is GatesPassed's NoGatesDeclared message on an Agent
// whose gate was removed (design 16 §1.1, Q9): it names the active revision,
// or says there is none, and ends with note, removedGateNote's answer. It says
// "the active revision" and not "serving", because a name in status does not
// show that its workload is available, and the Ready condition says whether
// it is. assessGates passes status.activeRevision as the pass found it, and
// the promotion branch the active revision it promotes, so the pass after a
// promotion writes the same text again rather than a second wording. Whether
// a revision is active is decided on the name, which the message prints; the
// digest is printed beside it when status records one.
func removedGateMessage(active, activeDigest, note string) string {
	const removed = "spec.gates was removed, so no revision of this Agent is eval-gated; "
	switch {
	case active == "":
		return removed + "no revision of this Agent is active yet" + note
	case activeDigest == "":
		return removed + fmt.Sprintf("revision %s is the active revision", active) + note
	}
	return removed + fmt.Sprintf("revision %s (digest %s) is the active revision", active, activeDigest) + note
}

// removedGateNote names a Failed or Running verdict status.eval records for
// desired, which removing the gate overrides (design 16 Q9 (a)), or is empty.
// assessGates passes the revision the spec mints, before the pin step; the
// promotion branch, the revision it promotes. Its last clause says whether
// that revision serves, from what the pass knows without a read (A27.1): it is
// activeDigest, status.activeRevisionDigest as the caller has it; or pin,
// spec.release.targetRevisionDigest, names another revision; or it takes
// traffic once it is available. The pin is read from the spec and never
// resolved, so a refused pin to the named revision is not seen here, and the
// refusal's Degraded message says it is not served.
func removedGateNote(e *assaydv1alpha1.EvalStatus, desired, desiredDigest, activeDigest, pin string) string {
	if desiredDigest == "" || e == nil || e.RevisionDigest != desiredDigest ||
		(e.Verdict != assaydv1alpha1.EvalVerdictFailed && e.Verdict != assaydv1alpha1.EvalVerdictRunning) {
		return ""
	}
	traffic := "and it takes traffic once it is available"
	switch {
	case desiredDigest == activeDigest:
		traffic = "and it is the active revision"
	case pin != "" && pin != desiredDigest:
		traffic = "but it takes no traffic while spec.release.targetRevisionDigest names another revision"
	}
	return fmt.Sprintf(". status.eval records verdict %s for revision %s (digest %s) against suite %s "+
		"(digest %s); with no gate declared that verdict does not hold it, %s (design 16 Q9)",
		e.Verdict, desired, desiredDigest, e.Suite, e.SuiteDigest, traffic)
}

// specPinDigest is spec.release.targetRevisionDigest, or empty when unset.
func specPinDigest(agent *assaydv1alpha1.Agent) string {
	if agent.Spec.Release == nil {
		return ""
	}
	return agent.Spec.Release.TargetRevisionDigest
}

// assessPromotedGate sets GatesPassed in the promotion branch of a gated
// Agent. EvalPassed is asserted only when status.eval's pair records Passed
// for the revision being promoted, or status.eval.passed[] holds an entry for
// it, never merely because this branch ran. A revision serving with no such
// verdict is not re-evaluated, because gates are policy surface (design 16
// §1.1); beside a pin the message says only that it serves by pin. A revert
// or pin to a revision that passed reads EvalPassed after a later run start
// has replaced the pair, if passed[] still holds it (A25.5, A29.1). passed[]
// keeps no score, and the message says so. Both forms of EvalPassed end with
// toolNotice, evalToolNotice's text (design 36 §2).
func assessPromotedGate(c *conditionSet, e *assaydv1alpha1.EvalStatus, desired, desiredDigest, specPin,
	toolNotice string) {
	if e != nil && e.Verdict == assaydv1alpha1.EvalVerdictPassed && e.RevisionDigest == desiredDigest {
		c.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionTrue, ReasonEvalPassed,
			fmt.Sprintf("revision %s (digest %s) passed suite %s (digest %s), score %s%s",
				desired, desiredDigest, e.Suite, e.SuiteDigest, e.Score, toolNotice))
		return
	}
	if p := passedEntry(e, desiredDigest); p != nil {
		c.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionTrue, ReasonEvalPassed,
			fmt.Sprintf("revision %s (digest %s) passed against suite digest %s, as status.eval.passed[] "+
				"records; passed[] keeps no score%s", desired, desiredDigest, p.SuiteDigest, toolNotice))
		return
	}
	// Say what status.eval records, not why: a gate added after the revision
	// began serving is one cause, and a revert to a revision whose own Passed
	// record a later candidate's run replaced, outside what status.eval.passed[]
	// holds, is another; a pin that served before design 38 required a recorded
	// pass is a third.
	recorded := "status.eval records no verdict, and status.eval.passed[] holds no entry for it"
	if e != nil && e.RevisionDigest != "" {
		recorded = fmt.Sprintf("status.eval's pair records %s for revision %s (digest %s) against suite %s "+
			"(digest %s), not a Passed verdict for this one, and status.eval.passed[] holds no entry for it",
			cmp.Or(string(e.Verdict), "no verdict"), e.Revision, e.RevisionDigest, e.Suite, e.SuiteDigest)
	}
	tail := "A gate does not re-evaluate the revision serving, because gates are policy surface; " +
		"the next revision this spec mints is held for its gate before it takes traffic"
	if specPin != "" {
		tail = "It serves by pin, and while the pin stands nothing is evaluated in its place; " +
			"GatesBypassed or Degraded says what the pin does, except on a pass that stops earlier, " +
			"such as one on an unresolved env source"
	}
	c.set(assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, ReasonActiveRevisionNotEvaluated,
		fmt.Sprintf("revision %s (digest %s) is serving, and %s. %s", desired, desiredDigest, recorded, tail))
}

// assessSandbox reports the §3.2 downgrade. The agent-sandbox CRD is not bound
// yet, so every sandboxed agent currently downgrades — stated loudly, per NFR-8,
// rather than silently running an unsandboxed pod.
//
// EnvSourceProtectionUnavailable is no longer raised. It announced the
// env-source bypass while A20, A35 and A42 were design; the last of the three
// landed with the run namespace (runnamespace.go), and a real-cluster test
// proves a principal with create/delete on ConfigMaps in the Agent's namespace
// can no longer replace a published revision's copy. The condition type stays
// in the closed vocabulary and in the OWNED set so a stale True written by an
// operator before A42 is CLEARED on the first reconcile after upgrade — an
// abnormal-true condition that no longer applies is what teaches operators to
// ignore conditions.
func (r *AgentReconciler) assessSandbox(agent *assaydv1alpha1.Agent, c *conditionSet) {
	if agent.Spec.Runtime == nil || agent.Spec.Runtime.Sandbox == nil {
		return
	}
	c.set(assaydv1alpha1.CondSandboxDowngraded, metav1.ConditionTrue, "SandboxRuntimeUnavailable",
		fmt.Sprintf("spec.runtime.sandbox.profile=%q was requested, but no sandbox runtime is bound; "+
			"running a hardened Deployment instead (non-root, read-only rootfs, seccomp, no capabilities)",
			agent.Spec.Runtime.Sandbox.Profile))
}

// assessTaskState implements §3.2's detected-not-assumed rule. The A2A card is
// the declaration point, and card fetch is unimplemented, so replicas>1 cannot
// currently be verified and the condition names that rather than assuming.
func (r *AgentReconciler) assessTaskState(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus, c *conditionSet) {
	if agent.Spec.Runtime == nil || agent.Spec.Runtime.Replicas <= 1 {
		return
	}
	// §3.2 says "the A2A card is the declaration point" for shared task state,
	// and A2A v1.0 has no such declaration. `AgentCapabilities` is exactly four
	// fields — streaming, pushNotifications, extensions, extendedAgentCard — and
	// `grep -ci shared` over a2a.proto returns 0 (A71). So no conformant agent
	// can ever clear this, and saying so is the honest reading.
	//
	// It is deliberately NOT keyed off the registered card any more. Doing that
	// meant keying off a field that could only be absent — a check that looks
	// like one and is a constant, which is worse than no check because it reads
	// as verified. The sanctioned vehicle would be capabilities.extensions[]
	// under a assayd-owned URI; that is a design decision, not one to take inside
	// an assessor.
	c.set(assaydv1alpha1.CondTaskStateUnverified, metav1.ConditionTrue,
		"ProtocolHasNoDeclaration",
		fmt.Sprintf("replicas=%d, and A2A v1.0 gives a card no way to assert shared task "+
			"state: AgentCapabilities carries streaming, pushNotifications, extensions and "+
			"extendedAgentCard, and nothing else. Concurrent replicas may lose task state "+
			"and this operator cannot tell (design 02 A71)", agent.Spec.Runtime.Replicas))
}

// collectGarbage deletes revisions beyond the retention window. The window is N
// revisions IN ADDITION TO the active one and any in-flight candidate, so a
// rollout can never GC its own rollback target. routed, when set, is a revision
// that a route still names although it should not, and is kept too.
func (r *AgentReconciler) collectGarbage(
	ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	owned []appsv1.Deployment, status *assaydv1alpha1.AgentStatus, routed string,
) error {
	protected := map[string]bool{}
	if routed != "" {
		protected[routed] = true
	}
	if status.ActiveRevision != "" {
		protected[status.ActiveRevision] = true
	}
	if status.CandidateRevision != "" {
		protected[status.CandidateRevision] = true
	}

	var retainable []appsv1.Deployment
	for _, d := range owned {
		if !protected[d.Labels[LabelRevision]] {
			retainable = append(retainable, d)
		}
	}
	// Newest first, so the oldest fall outside the window.
	sort.Slice(retainable, func(i, j int) bool {
		// Newest first. Kubernetes timestamps have one-second granularity, so
		// revisions created in the same second need a deterministic tie-break —
		// otherwise which revision survives GC depends on list order.
		if !retainable[i].CreationTimestamp.Equal(&retainable[j].CreationTimestamp) {
			return retainable[j].CreationTimestamp.Before(&retainable[i].CreationTimestamp)
		}
		return retainable[i].Name > retainable[j].Name
	})

	limit := DefaultRevisionHistoryLimit
	keep := map[string]bool{}
	for k := range protected {
		keep[k] = true
	}
	for i, d := range retainable {
		if i < limit {
			keep[d.Labels[LabelRevision]] = true
			continue
		}
		if err := r.Delete(ctx, &retainable[i]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("gc workload %s: %w", d.Name, err)
		}
	}
	// The material goes with the revision. It carries no ownerReference by A44,
	// so Kubernetes will not collect it and a leaked copy is a leaked snapshot of
	// a Secret's bytes.
	if err := r.collectRevisionMaterial(ctx, agent, runNS, keep); err != nil {
		return err
	}
	// Design 30: tool material ConfigMaps are collected separately, with the same
	// retention logic. Keep the serving digest from status.ToolPolicy until withdrawal.
	toolKeep := make(map[string]bool)
	for k := range keep {
		toolKeep[k] = true
	}
	for _, hostPrefix := range toolRecordPrefixes(status) {
		// A recorded tool publication can outlive the A2A active revision.
		if digest := toolRecord(status, hostPrefix).ServingDigest; len(digest) == 64 {
			toolKeep[digest[:revision.HashLength]] = true
		}
	}
	if err := r.collectToolMaterial(ctx, agent, runNS, toolKeep); err != nil {
		return err
	}
	// The Service goes with its revision for the same reason: no ownerReference,
	// so nothing else will collect it.
	if err := r.collectRevisionServices(ctx, agent, runNS, keep); err != nil {
		return err
	}
	// And the card entry, which §3.4 says is "collected with revisions" and which
	// nothing collected — one entry per revision the agent had ever registered.
	//
	// This runs AFTER the reconcile's status write, so a prune that changes
	// something must write again or it is simply lost. It is rare — only when a
	// revision leaves the retained set — and the alternative, dropping the write,
	// would make the pruning code look like it worked while nothing persisted.
	//
	// The Service records leave with their revisions on the same write, for
	// the same reason: `status.revisionServices` would otherwise grow one entry
	// per revision this Agent ever had.
	prunedCards := pruneCards(status, keep)
	prunedRecords := pruneServiceRecords(status, keep)
	prunedIntents := pruneToolIntentChecksums(status, owned, toolKeep)
	if prunedCards || prunedRecords || prunedIntents {
		if err := r.writeStatus(ctx, agent, status); err != nil {
			return fmt.Errorf("persist pruned revision records: %w", err)
		}
	}
	return r.collectPreA42Leftovers(ctx, agent)
}

// collectPreA42Leftovers removes what an operator built before A42 left in the
// Agent's OWN namespace: workloads it owned by controller reference, and
// copies of the material name shape. Without this an upgrade ran two
// workloads per Agent and leaked the old Secret copies where a namespace
// editor could read them (found by the code review of A61). Ownership here is
// the pre-A42 kind — a same-namespace controller reference, which nobody can
// forge by labelling — and the copies are decided by isRevisionMaterial's name
// authority as everywhere else.
func (r *AgentReconciler) collectPreA42Leftovers(ctx context.Context, agent *assaydv1alpha1.Agent) error {
	var list appsv1.DeploymentList
	if err := r.List(ctx, &list, client.InNamespace(agent.Namespace),
		client.MatchingLabels{LabelAgent: agent.Name}); err != nil {
		return fmt.Errorf("list pre-A42 workloads for %s/%s: %w", agent.Namespace, agent.Name, err)
	}
	for i := range list.Items {
		d := &list.Items[i]
		if ref := metav1.GetControllerOf(d); ref == nil || ref.UID != agent.UID {
			continue
		}
		if err := r.Delete(ctx, d); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete pre-A42 workload %s: %w", d.Name, err)
		}
	}
	return r.deleteMaterial(ctx, agent, agent.Namespace,
		client.MatchingLabels{MaterialAgentUIDLabel: string(agent.UID)})
}

// ownedWorkloads returns the Deployments this Agent actually controls.
//
// Selecting on the label alone was a defect with teeth: a stray assayd.dev/agent
// label — copied from an example, applied by a Kustomize commonLabels, or set by
// anyone with deployment-create in the namespace — made this operator a deleter
// of other people's workloads. Ownership used to be the controller reference;
// under A42 the Agent is in another namespace and that reference is treated as
// absent (A44/A60). So ownership is the NAME — `<agent>-<revision>`, immutable,
// so a victim object cannot be renamed into the shape (A57) — corroborated by
// the assayd.dev/agent-uid label. Nothing here is deleted for wearing a label.
func (r *AgentReconciler) ownedWorkloads(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) ([]appsv1.Deployment, error) {
	var list appsv1.DeploymentList
	if err := r.List(ctx, &list,
		client.InNamespace(runNS),
		client.MatchingLabels{LabelAgent: agent.Name},
	); err != nil {
		return nil, fmt.Errorf("list workloads for %s/%s: %w", agent.Namespace, agent.Name, err)
	}

	owned := make([]appsv1.Deployment, 0, len(list.Items))
	for _, d := range list.Items {
		if !isRevisionWorkload(agent, &d) {
			continue
		}
		owned = append(owned, d)
	}
	return owned, nil
}

// isRevisionWorkload decides whether a Deployment is one THIS operator created
// for THIS Agent: name shape, revision label, and the Agent's UID.
func isRevisionWorkload(agent *assaydv1alpha1.Agent, d *appsv1.Deployment) bool {
	rev := d.Labels[LabelRevision]
	// A workload with no revision label cannot be placed in the retention
	// window, so it must never be a GC candidate.
	if rev == "" || d.Labels[LabelAgentUID] != string(agent.UID) {
		return false
	}
	return d.Name == WorkloadName(agent.Name, rev)
}

// finalize runs §3.7's ordered teardown. Only the steps whose components exist
// are implemented; the rest are named here so that adding them is an edit to a
// stated sequence rather than a rediscovery of it.
func (r *AgentReconciler) finalize(ctx context.Context, agent *assaydv1alpha1.Agent) (ctrl.Result, error) {
	// TODO(design 03/06/05): revoke the gateway resources nothing emits yet
	// (Backends, the other policy concerns) in reverse apply order, deactivate
	// (never delete) the agent-actor OAuth client, GC directory entries.
	if !containsString(agent.Finalizers, Finalizer) {
		return ctrl.Result{}, nil
	}

	// Nothing here goes with an ownerReference: workloads and material live in
	// the run namespace (A42) and a cross-namespace owner is treated as absent
	// (A44/A60), so this step is the only thing that collects them. A copy left
	// behind is a snapshot of a Secret's bytes outliving the Agent that
	// justified reading them.
	runNS := RunNamespaceName(agent.Namespace)
	var run corev1.Namespace
	switch err := r.Get(ctx, types.NamespacedName{Name: runNS}, &run); {
	case err != nil && !apierrors.IsNotFound(err):
		return ctrl.Result{}, fmt.Errorf("read run namespace %s: %w", runNS, err)
	case err == nil && run.DeletionTimestamp.IsZero():
		// Withdraw and drain FIRST (design 02 §3.7, A88): the serving route
		// loses its backends, the Gateway confirms it, and the served
		// revisions drain under the deadline. Only then does anything else go,
		// so a task in flight keeps its tool route, its Service and its path
		// to the Pod until it ends or the deadline passes.
		if res, done, err := r.withdrawAndDrain(ctx, agent, runNS); err != nil || !done {
			return res, err
		}
		// Design 30: the tool route, after the drain. Route first; verify live
		// absence before deleting the policy.
		if res, done, err := r.finalizeToolRoute(ctx, agent); err != nil || !done {
			return res, err
		}
		if rec := agent.Status.AgentCallers; rec != nil {
			waiting, err := r.deleteAgentCallers(ctx, agent, runNS, rec)
			if err != nil {
				return ctrl.Result{}, err
			}
			if waiting != "" {
				return ctrl.Result{RequeueAfter: teardownPendingRequeue},
					r.reportTeardownWaiting(ctx, agent, waiting)
			}
		}
		// The serving route, and its `-auth` policy only once the route is
		// gone (design 03 §3.3, step 5). Guarded on the declared gateway: a
		// disabled install has no reason to carry the Gateway API CRDs, the
		// List would fail with a no-matching-kind error, and a finalizer that
		// returns an error never releases. Nothing else is torn down while
		// either delete is pending, so the route never outlives its policy.
		if r.Gateway.Enabled {
			waiting, err := r.revokeGateway(ctx, agent, runNS)
			if err != nil {
				return ctrl.Result{}, err
			}
			if waiting != "" {
				return ctrl.Result{RequeueAfter: teardownPendingRequeue},
					r.reportTeardownWaiting(ctx, agent, waiting)
			}
		}
		ownedSvc, err := r.ownedServices(ctx, agent, runNS)
		if err != nil {
			return ctrl.Result{}, err
		}
		for i := range ownedSvc {
			if err := r.Delete(ctx, &ownedSvc[i]); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("delete service %s: %w", ownedSvc[i].Name, err)
			}
		}
		if err := r.deleteToolCallerAccount(ctx, agent, runNS); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.collectToolMaterial(ctx, agent, runNS, nil); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.deleteMaterial(ctx, agent, runNS,
			client.MatchingLabels{MaterialAgentUIDLabel: string(agent.UID)}); err != nil {
			return ctrl.Result{}, err
		}
	default:
		// The run namespace is absent or terminating: the namespace controller
		// ends everything in it, in no order this sets, and there is nothing
		// to drain. The tool route lives outside it (design 30), so it is
		// still revoked here.
		if res, done, err := r.finalizeToolRoute(ctx, agent); err != nil || !done {
			return res, err
		}
	}
	if err := r.collectPreA42Leftovers(ctx, agent); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.releaseRunNamespaceIfLast(ctx, agent); err != nil {
		return ctrl.Result{}, err
	}
	// A metadata patch, for the reason the add gives: a typed Update of an
	// Agent stored with spec.budget is refused, the release fails forever, and
	// `kubectl delete` leaves the Agent Terminating after its workloads are gone.
	base := agent.DeepCopy()
	agent.Finalizers = removeString(agent.Finalizers, Finalizer)
	if err := r.Patch(ctx, agent, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, fmt.Errorf("release finalizer on %s/%s: %w", agent.Namespace, agent.Name, err)
	}
	r.forgetDrainEvents(agent.UID)
	return ctrl.Result{}, nil
}

// finalizeToolRoute revokes design 30's tool routes from the coordinates in
// status, outside the gateway.enabled guard. An absent CRD is skipped; a
// failed read is retried.
func (r *AgentReconciler) finalizeToolRoute(ctx context.Context, agent *assaydv1alpha1.Agent) (ctrl.Result, bool, error) {
	// Every route is withdrawn even while one is held up or errors (design 35).
	var held string
	var errs error
	for _, hostPrefix := range toolRecordPrefixes(&agent.Status) {
		waiting, err := r.revokeToolRoute(ctx, agent, hostPrefix)
		errs = errors.Join(errs, err)
		if waiting != "" && held == "" {
			held = waiting
		}
	}
	if errs != nil {
		return ctrl.Result{}, false, errs
	}
	if held != "" {
		return ctrl.Result{RequeueAfter: teardownPendingRequeue}, false,
			r.reportTeardownWaiting(ctx, agent, held)
	}
	return ctrl.Result{}, true, nil
}

func (r *AgentReconciler) writeStatus(ctx context.Context, agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus) error {
	// Bound every message before comparing, so an over-long one cannot reach the
	// API server and cannot churn either (the truncation is deterministic, so a
	// converged Agent still compares equal).
	boundConditionMessages(status.Conditions)
	keySourceEmpty := status.Auth != nil && status.Auth.KeySourceEmpty
	if !keySourceEmpty {
		// Design 03 A87: the claim is gone, so the next pruned one logs again.
		r.keySourcePruneLogged.Delete(client.ObjectKeyFromObject(agent))
	}
	if equalStatus(&agent.Status, status) {
		return nil // no-op writes churn the API server and fight other controllers
	}
	agent.Status = *status
	if err := r.Status().Update(ctx, agent); err != nil {
		return fmt.Errorf("update status of %s/%s: %w", agent.Namespace, agent.Name, err)
	}
	// Design 03 A86: a write that sets status.auth.keySourceEmpty reads it
	// back from the response, as persistServiceRecord does for
	// status.revisionServices. An installed Agent CRD that predates the field
	// prunes it without an error, and then every pass re-derives the claim and
	// a failed list drops it for that pass. That is LOGGED, never refused:
	// authKept deliberately does not compare this field, because on a pruning
	// CRD the stored value and the wanted one are both false and a refusal
	// could never fire on a real install (A86, case 20 (m)).
	//
	// ONCE per Agent at the default level, and at V(1) after that. On a pruning
	// CRD every pass of an Agent with an empty key source wants the field and
	// gets it back false, so it writes again — a write the API server stores
	// as a no-op, with no event — and without this the line would repeat on
	// every pass (A87, the review's MINOR 9). The memory is cleared when the
	// field comes back, when the claim clears, and when the Agent is gone.
	if keySourceEmpty {
		logger := log.FromContext(ctx)
		if agent.Status.Auth == nil || !agent.Status.Auth.KeySourceEmpty {
			if _, seen := r.keySourcePruneLogged.LoadOrStore(client.ObjectKeyFromObject(agent), true); seen {
				logger = logger.V(1)
			}
			logger.Info("the installed Agent CRD pruned status.auth.keySourceEmpty: a claim "+
				"that this Agent's API-key source is empty is re-derived on every pass and not held across "+
				"one whose list fails. Apply this release's charts/assayd/crds/ with kubectl; helm upgrade "+
				"never updates a chart's crds/", "agent", client.ObjectKeyFromObject(agent))
		} else {
			r.keySourcePruneLogged.Delete(client.ObjectKeyFromObject(agent))
		}
	}
	return nil
}

// ConditionMessageMax is the cap apimachinery puts on metav1.Condition.Message
// and the generated CRD therefore carries. Exceed it and the API server refuses
// the whole status write, not just that condition.
//
// The API server counts it in RUNES (apiextensions validates `maxLength` with
// utf8.RuneCount), which is why the bound below is applied to runes and not to
// bytes. Counting bytes would be safe — bytes are never fewer than runes — but
// it would cut messages the API server would have taken, and a byte slice can
// split a rune and leave the encoder to replace it with U+FFFD.
const ConditionMessageMax = 32768

// conditionMessageTruncated marks a message this operator shortened, so a
// reader knows the text ends because of the cap and not because the operator
// had nothing more to say.
const conditionMessageTruncated = "… (message truncated at the API server's limit)"

// boundConditionMessages is the backstop for the cap.
//
// It exists because this has now happened twice. A81 grew a held report by a
// few hundred bytes a pass until every status write for that Agent failed, and
// A77's first implementation rendered an unbounded `spec.externalIPs` into a
// refusal message with the same result — and the failure mode is the worst one
// this controller has: the whole status frozen at its pre-incident value, so an
// Agent reports Ready=True with its route published while the incident the
// message describes goes unwritten. Every individual message should be bounded
// where it is composed, and each one that is has its own reason for the bound;
// this is what makes the class non-fatal when the next one is not.
func boundConditionMessages(conds []metav1.Condition) {
	for i := range conds {
		if utf8.RuneCountInString(conds[i].Message) <= ConditionMessageMax {
			continue
		}
		keep := ConditionMessageMax - utf8.RuneCountInString(conditionMessageTruncated)
		conds[i].Message = string([]rune(conds[i].Message)[:keep]) + conditionMessageTruncated
	}
}

// seedCandidateMaterialHold seeds a stored Progressing=True/CandidateMaterialUnavailable
// as False/CandidateMaterialHoldNotReasserted. The seeded condition is a default
// that any fresh report from the hold path or the rollout switch overrides. If
// the pass neither enters the hold path nor reaches phaseRollout, this default
// is what gets persisted, telling the reader the prior hold was not reasserted.
// Design 02 A86, #245.
func seedCandidateMaterialHold(agent *assaydv1alpha1.Agent, conds *conditionSet) {
	// Find a stored Progressing=True/CandidateMaterialUnavailable.
	c := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondProgressing))
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonCandidateMaterialUnavailable {
		return
	}
	// Seed as False, keeping the original ObservedGeneration: this pass has not
	// yet derived Progressing, so the seeded value will be overridden by any
	// fresh report from phaseRollout or candidateMaterialHold.
	conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionFalse, ReasonCandidateMaterialHoldNotReasserted,
		"the prior candidate material hold was not reasserted on this pass; it may have recovered, "+
			"the spec may have reverted, or the pass may have returned early for another reason")
}

// WorkloadName is the Deployment name for one revision of one agent. Agent names
// are capped at 52 characters by CEL so that this always fits a DNS-1123 label.
func WorkloadName(agent, rev string) string { return agent + "-" + rev }

func (r *AgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Workloads carry no ownerReference (A42/A60), so Owns() would never fire.
	// The watch maps by the labels the operator stamps: the Agent's own
	// namespace and name. Anyone who labels a Deployment that way only triggers
	// a reconcile, which is idempotent.
	byAgentLabels := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		l := o.GetLabels()
		if l[LabelAgentNamespace] == "" || l[LabelAgent] == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Namespace: l[LabelAgentNamespace], Name: l[LabelAgent]}}}
	})
	// Design 03 A86's key-set watch maps through this index (KeySetRequests).
	// Registered before the manager starts its cache, as an index must be.
	if err := IndexAgentRunNamespace(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("index Agents by run namespace: %w", err)
	}
	// Design 30: tool Backend watch maps through this index (backendToAgents).
	if err := IndexAgentToolBackend(context.Background(), mgr.GetFieldIndexer()); err != nil {
		return fmt.Errorf("index Agents by tool backend: %w", err)
	}
	// A ResourceQuota or LimitRange change in a source namespace must reach its
	// run namespace (A60): every Agent in that namespace is enqueued, and the
	// first to reconcile mirrors it.
	byNamespace := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		var agents assaydv1alpha1.AgentList
		if err := mgr.GetClient().List(ctx, &agents, client.InNamespace(o.GetNamespace())); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(agents.Items))
		for i := range agents.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&agents.Items[i])})
		}
		return out
	})
	agents := ctrl.NewControllerManagedBy(mgr).
		For(&assaydv1alpha1.Agent{}).
		Watches(&appsv1.Deployment{}, byAgentLabels).
		// Read only, and only on a changed cause (A94, PodCache).
		Watches(&corev1.Pod{}, byAgentLabels, builder.WithPredicates(podFaultChanged())).
		Watches(&corev1.ResourceQuota{}, byNamespace).
		Watches(&corev1.LimitRange{}, byNamespace)
	// Routes are watched only where they exist. Registering the watch
	// unconditionally would start a cluster-wide informer on a kind a P1
	// install has no CRD for, and the manager would fail to start — so the
	// declared-off tier would break the operator outright.
	//
	// Declared ON with the CRDs absent is design 03 §3.1's broken-install row,
	// and this refuses to start rather than reporting it per-Agent. The
	// GatewayIncompatible=CRDsAbsent condition that row calls for is NOT
	// implemented; what is implemented is fail-closed and loud, which is the
	// half of that row that matters, and this comment is where the other half
	// is owed from.
	if r.Gateway.Enabled {
		if _, err := mgr.GetRESTMapper().RESTMapping(
			schema.GroupKind{Group: gatewayv1.GroupName, Kind: "HTTPRoute"}, "v1"); err != nil {
			return fmt.Errorf("--gateway-enabled is set and this cluster serves no "+
				"gateway.networking.k8s.io/v1 HTTPRoute: %w. Install the Gateway API CRDs, or "+
				"unset gateway.enabled to run the declared-ungoverned tier (design 03 §3.1). "+
				"Starting without them would emit no route while every Agent reported nothing "+
				"wrong, which is the fail-open this refuses", err)
		}
		// And the kind of the slice's `<agent>-auth`: design 03 §3.1 says that
		// "before any AgentgatewayPolicy is emitted it must also read
		// AgentgatewayPolicy". Refused for the same reason, and before the
		// emitter needs it, because the finalizer already reads the kind:
		// against a cluster that serves none, every Agent's teardown would fail
		// its read of `<agent>-auth`, so no Agent could be deleted.
		if _, err := mgr.GetRESTMapper().RESTMapping(
			AgentgatewayPolicyGVK.GroupKind(), AgentgatewayPolicyGVK.Version); err != nil {
			return fmt.Errorf("--gateway-enabled is set and this cluster serves no "+
				"%s AgentgatewayPolicy: %w. Install the agentgateway CRDs, or unset "+
				"gateway.enabled to run the declared-ungoverned tier (design 03 §3.1). "+
				"Starting without them would leave no Agent deletable, because teardown "+
				"reads each Agent's -auth policy, which is the failure this refuses",
				compiler.PolicyAPIVersion, err)
		}
		// Policies map to their Agent by the labels routes do (§3.2), and a
		// NACK Event by the labels of the policy it names (§3.3). Both read
		// through a cache scoped to what they can map (gatewaySources), not
		// the manager's, which would hold every policy and Event cluster-wide.
		sources, err := r.gatewaySources(mgr, byAgentLabels)
		if err != nil {
			return err
		}
		agents = agents.Watches(&gatewayv1.HTTPRoute{}, byAgentLabels)
		for _, src := range sources {
			agents = agents.WatchesRawSource(src)
		}
		// Design 30: tool policy watches — Backends, the attestation ConfigMap,
		// and the Gateway. Each requeues Agents whose tool policy may need to
		// change when the watched object changes.
		toolSources, err := r.toolSources(mgr)
		if err != nil {
			return err
		}
		for _, src := range toolSources {
			agents = agents.WatchesRawSource(src)
		}
	}
	if err := agents.Complete(r); err != nil {
		return err
	}
	// The Namespace-keyed reconciler exists so the Terminating/Deleting handler
	// runs when the source namespace holds no Agent at all (A60). It keys on the
	// pods-by label and the name shape — not on assayd.dev/run-namespace, which a
	// vCluster's host sync namespace also carries (design 26 A1).
	isRun := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return strings.HasPrefix(o.GetName(), RunNamespacePrefix) &&
			o.GetLabels()[LabelPodsBy] == PodsByAgentOperator
	})
	// isRun applies to delete events too, and a namespace whose deletion
	// completed is exactly when the binding must be removed.
	return ctrl.NewControllerManagedBy(mgr).
		Named("run-namespace").
		For(&corev1.Namespace{}, builder.WithPredicates(isRun)).
		Complete(NewRunNamespaceReconciler(r))
}

// RunNamespaceReconciler runs the binding handler for a run namespace with no
// Agent to reconcile it — a namespace whose last Agent is gone, or whose
// deletion completed after the finalizer that issued it released.
type RunNamespaceReconciler struct{ agents *AgentReconciler }

// NewRunNamespaceReconciler wraps an AgentReconciler; SetupWithManager
// registers one, and tests drive it directly.
func NewRunNamespaceReconciler(agents *AgentReconciler) *RunNamespaceReconciler {
	return &RunNamespaceReconciler{agents: agents}
}

func (n *RunNamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if n.agents == nil {
		return ctrl.Result{}, fmt.Errorf("run-namespace reconciler built without an AgentReconciler; " +
			"use NewRunNamespaceReconciler")
	}
	defer n.agents.lockRunNamespace(req.Name)()
	b, err := n.agents.readBinding(ctx, req.Name)
	if err != nil {
		if rerr := (*runNamespaceError)(nil); errors.As(err, &rerr) {
			// An invalid record is reported on the Agents; nothing to do here.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if b == nil {
		return ctrl.Result{}, nil
	}
	if err := n.agents.runNamespaceHandler(ctx, b, nil); err != nil {
		return ctrl.Result{}, err
	}
	if b.state == bindingTerminating || b.state == bindingDeleting {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

func ptr[T any](v T) *T { return &v }

func port(rt *assaydv1alpha1.AgentRuntime) int32 {
	if rt.Port == 0 {
		return 8080
	}
	return rt.Port
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func removeString(xs []string, s string) []string {
	out := xs[:0]
	for _, x := range xs {
		if x != s {
			out = append(out, x)
		}
	}
	return out
}

// appendSuperseded records an abandoned candidate, deduplicated and trimmed to
// the CRD's MaxItems.
//
// The cap is not free. Design 02 §3.3 promises the abandoned revision is
// "appended to status.supersededCandidates AND emitted as an event" — status
// being the convenience and the event the durable record. No such
// Event is emitted (§5), so past the cap the record is
// GONE rather than relocated. Stated plainly rather than justified by a
// mechanism that does not exist; emitting this event is what makes the cap
// harmless.
func appendSuperseded(list []string, rev string) []string {
	if rev == "" || containsString(list, rev) {
		return list
	}
	list = append(list, rev)
	if n := len(list); n > maxSupersededCandidates {
		list = list[n-maxSupersededCandidates:]
	}
	return list
}
