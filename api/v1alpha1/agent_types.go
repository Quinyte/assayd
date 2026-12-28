// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// AgentSpec is the platform's front door: it turns a container that speaks A2A
// into a governed, discoverable, eval-gated workload.
//
// Design 02 §3.1 (r3, integrated). Exactly one of Runtime or External is set.
//
// +kubebuilder:validation:XValidation:rule="has(self.runtime) != has(self.external)",message="set exactly one of spec.runtime (an agent this cluster runs) or spec.external (an agent running elsewhere)"
// +kubebuilder:validation:XValidation:rule="!has(self.budget)",message="spec.budget is not enforced yet: no gateway rate limit and no spend backstop exist (ADR-0030 step 1). Remove spec.budget; it is accepted again when design 03's -ratelimit and design 04's spend aggregation ship."
// WS-4a: refuse spec.knowledge and spec.llm while nothing enforces them.
// These are TRANSITION rules (optionalOldSelf=true) that allow legacy Agents stored
// before the rule was added to continue working. The spec.loop rule is on the Loop
// field itself to avoid CEL's __loop__ escape issues with oldSelf.value().
// +kubebuilder:validation:XValidation:rule="!has(self.knowledge) || (oldSelf.hasValue() && has(oldSelf.value().knowledge))",message="spec.knowledge is not enforced yet: design 01's KnowledgeGraph binding does not exist. Remove spec.knowledge.",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="!has(self.llm) || (oldSelf.hasValue() && has(oldSelf.value().llm))",message="spec.llm is not enforced yet: design 20's model routing and design 03's egress policy do not exist. Remove spec.llm.",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="!has(self.external) || !has(self.expose) || !has(self.expose.a2a) || !has(self.expose.a2a.agentCallers)",message="spec.expose.a2a.agentCallers cannot be set with spec.external: an external agent has no route here for the list to protect"
// +kubebuilder:validation:XValidation:rule="!has(self.external) || !has(self.agents)",message="spec.agents cannot be set with spec.external: an external agent has no Pod here to hold the tokens"
type AgentSpec struct {
	// Runtime describes an in-cluster agent workload.
	// +optional
	Runtime *AgentRuntime `json:"runtime,omitempty"`

	// External declares an agent that runs outside this cluster. External
	// registration is not implemented: the reconciler reports Ready=False,
	// reason ExternalRegistrationUnimplemented. The field exists so the CRD
	// surface is complete; implementation is planned.
	// +optional
	External *ExternalAgent `json:"external,omitempty"`

	// Release selects which revision serves, when that is not simply the one
	// this spec computes to (ADR-0031 decision 2).
	// +optional
	Release *ReleaseSpec `json:"release,omitempty"`

	// Card locates the A2A Agent Card. The container is the source of truth
	// (ADR-0019): the operator fetches, validates and digests it per revision.
	// +optional
	Card CardSpec `json:"card,omitempty"`

	// Knowledge binds pinned KnowledgeGraph versions. Scope is injected by the
	// gateway and enforced by the provider (design 01 A1) — the gateway never
	// parses MCP bodies.
	// +optional
	Knowledge []KnowledgeBinding `json:"knowledge,omitempty"`

	// Tools grants MCP tool servers. This is the only agent-facing connector
	// surface (ADR-0009).
	//
	// Each binding is served at a tool host of its own, with its own allowlist,
	// rate limit and caller check (design 35). With two or more bindings, all
	// but one need a hostPrefix.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.filter(t, !has(t.hostPrefix)).size() <= 1",message="at most one entry of spec.tools may leave out hostPrefix: that one is served at the Agent's own tool host. Set a different hostPrefix on each of the others."
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.hostPrefix) || self.filter(o, has(o.hostPrefix) && o.hostPrefix == t.hostPrefix).size() == 1)",message="two entries of spec.tools have the same hostPrefix, and each needs a tool host of its own. Change one of them."
	// +kubebuilder:validation:XValidation:rule="(self.size() <= 1 && self.all(t, !has(t.hostPrefix))) || self.all(t, has(t.backendRef) && has(t.allowedTools) && !(has(t.requiresApproval) && t.requiresApproval))",message="with two or more entries, or any hostPrefix, every entry of spec.tools needs backendRef and allowedTools, and none may set requiresApproval: true, which is not supported yet. Complete or remove it."
	// +optional
	Tools []ToolBinding `json:"tools,omitempty"`

	// Agents are the Agents, in this Agent's namespace, that this one calls
	// through the gateway (design 37). Its Pods then run as a ServiceAccount of
	// their own and hold a one-hour token for each entry, made out to that
	// Agent. The agent has to send it: it calls the address in
	// ASSAYD_AGENT_GATEWAY_URL, with a file in ASSAYD_AGENT_TOKEN_DIR for each
	// entry. The file's name is the Host to send and its content is the bearer
	// token, read again for each request.
	//
	// The called Agent decides: it refuses this one until its own
	// spec.expose.a2a.agentCallers names it. Nothing reports that the two lists
	// disagree. A call then gets 403, or 404 when that Agent has no list.
	//
	// With the gateway disabled the Pods get no token and no address. Setting or
	// changing the list still makes a new revision.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	Agents []CalledAgent `json:"agents,omitempty"`

	// LLM declares model access. Designs 03, 20 and 25 compile against this.
	// +optional
	LLM *LLMSpec `json:"llm,omitempty"`

	// Budget is REFUSED at admission (design 03 §3.1, ADR-0034 B2). Nothing
	// enforces a budget yet: no gateway rate limit is compiled and design 04's
	// spend aggregation does not exist, so an admitted budget would be a limit
	// the developer believes in and nothing applies. The type stays because an
	// Agent stored before the refusal may carry one, and the revision projection
	// still reads it. The refusal is removed in the change that ships
	// enforcement. An upgraded install refuses only once this CRD is applied:
	// the chart ships the CRD under crds/, which helm upgrade never updates.
	//
	// An Agent stored with a budget before the refusal accepts every write that
	// leaves its spec unchanged, and refuses any spec edit until the budget is
	// removed. A typed Update is a spec edit, because the round-trip adds empty
	// blocks, so the operator writes its finalizer with a metadata patch.
	// +optional
	Budget *BudgetSpec `json:"budget,omitempty"`

	// Loop bounds re-entry for this agent. Enforcement is stateless in-proxy CEL
	// over a gateway-owned lineage header (design 22).
	// +optional
	Loop *LoopSpec `json:"loop,omitempty"`

	// Gates must pass before a candidate revision receives traffic (ADR-0006).
	// At most one gate is accepted (design 16 §1.1, Q4 (a)). Nothing requires a
	// gate, in prod or anywhere: design 02 §5's admission binding for that is
	// unbuilt. With no EvalSuite CRD installed, declared gates are skipped and
	// the rollout proceeds with a loud GatesSkipped condition.
	// +kubebuilder:validation:XValidation:rule="self.size() <= 1",message="spec.gates holds at most one gate in this release (design 16 §1.1): a candidate is evaluated against one EvalSuite. Keep one evalSuiteRef, and move the other suite's cases into it."
	// +optional
	Gates []GateRef `json:"gates,omitempty"`

	// Expose publishes this agent beyond the cluster over open standards.
	// +optional
	Expose *ExposeSpec `json:"expose,omitempty"`
}

// AgentRuntime describes the in-cluster workload. Default materialization is a
// Deployment; setting Sandbox switches to an agent-sandbox Sandbox singleton.
//
// resourceFieldRef is not supported (ADR-0031): it reads a resource limit or
// request into the container, and spec.runtime.resources is editable in place
// without minting a revision — so a CPU or memory edit could change what the
// program reads while the revision digest, and the evaluation that gated it,
// stayed the same. The selector is hashed; the value it resolves to is not.
// Pass the value literally, or set spec.runtime.resources and read it from the
// downward API in a way that does not affect behaviour.
//
// Environment variables may not use names or prefixes beginning with ASSAYD_:
// that prefix is reserved for operator-injected variables (design 02 §11, A65).
// The operator appends its own values last, so they win any duplicate.
//
// +kubebuilder:validation:XValidation:rule="!(has(self.sandbox) && self.replicas > 1)",message="spec.runtime.sandbox is a stateful singleton: set replicas to 1, or drop sandbox to scale out"
// +kubebuilder:validation:XValidation:rule="!has(self.env) || self.env.all(e, !has(e.valueFrom) || !has(e.valueFrom.resourceFieldRef))",message="resourceFieldRef is not supported: it reads resources editable without minting a revision, so a capacity edit could change behaviour under an unchanged digest. Pass the value literally (ADR-0031)."
// +kubebuilder:validation:XValidation:rule="!has(self.env) || self.env.all(e, !e.name.startsWith('ASSAYD_'))",message="env names may not begin with ASSAYD_: that prefix is reserved for operator-injected variables. Choose another name."
// +kubebuilder:validation:XValidation:rule="!has(self.envFrom) || self.envFrom.all(f, !has(f.prefix) || !f.prefix.startsWith('ASSAYD_'))",message="envFrom prefixes may not begin with ASSAYD_: that prefix is reserved for operator-injected variables."
type AgentRuntime struct {
	// Image is digest-pinned: a lowercase registry and repository with exactly one "@sha256:"
	// followed by 64 lowercase hex characters, e.g. ghcr.io/org/repo@sha256:abc123...
	// (A21). A tag can be repointed at other bytes after a revision is gated —
	// retag while `agent:prod` is serving, let a node drain, and Kubernetes pulls
	// the new image while the spec, the revision digest and the gate result all
	// still name the old one. No Agent write is involved, so nothing in the
	// revision machinery can see it. Resolve a tag to a digest with
	// `docker buildx imagetools inspect`, or use the digest your CI already
	// publishes.
	//
	// The rule this comment used to make — "must be cosign-signed; admission
	// rejects unsigned images" — was FALSE and shipped verbatim in the generated
	// CRD. Nothing in assayd verifies a signature: CEL cannot, and the chart
	// ships no admission policy. That arrives with the Sigstore
	// policy-controller binding design 07 A2 chose. Digest-pinning is what will
	// make it meaningful, because a signature is verified against a digest.
	//
	// Unconditional, with no local-profile relaxation: one schema applies
	// cluster-wide and CEL has no profile in its evaluation context, so an
	// alternative permitting `:dev` would permit a mutable tag in production.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.matches('^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+(:[a-zA-Z0-9._-]+)?@sha256:[0-9a-f]{64}$')",message="must be a lowercase registry and repository, then @sha256: and 64 lowercase hex. This sha256 digest pins the image. Use `docker buildx imagetools inspect`."
	Image string `json:"image"`

	// Replicas >1 requires the card to assert shared task state, else the
	// operator raises TaskStateUnverified (design 02 §3.2). Mutually exclusive
	// with Sandbox.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// Port is the A2A server port.
	// +kubebuilder:default=8080
	// +optional
	Port int32 `json:"port,omitempty"`

	// Sandbox opts into an isolated, stateful singleton with a persistent
	// scratchpad. Where the runtime class is absent the operator falls back to a
	// hardened Deployment and sets SandboxDowngraded — never silently.
	// +optional
	Sandbox *SandboxSpec `json:"sandbox,omitempty"`

	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
	// Env carries non-secret values only; secrets arrive via EnvFrom.
	// resourceFieldRef is not supported (ADR-0031): it reads a resource limit or
	// request, and spec.runtime.resources is editable without minting a revision,
	// so a capacity edit could change behaviour under an unchanged digest. The
	// selector is hashed; the value it resolves to is not. Pass the value
	// literally, or read from the downward API in a way that does not affect
	// behaviour. Names beginning with ASSAYD_ are reserved for operator-injected
	// variables; the operator appends its own values last.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
	// EnvFrom maps whole ConfigMaps or Secrets into the environment. Prefixes
	// beginning with ASSAYD_ are reserved for operator-injected variables; the
	// operator appends its own values last (design 02 A65).
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`
}

type SandboxSpec struct {
	// +kubebuilder:validation:Enum=gvisor;kata
	Profile string `json:"profile"`
}

type ExternalAgent struct {
	// +kubebuilder:validation:Pattern=`^https://`
	Endpoint string `json:"endpoint"`
	// +optional
	OAuthClientRef string `json:"oauthClientRef,omitempty"`
	// Card may be inlined only where the external endpoint cannot serve one.
	// +optional
	InlineCard string `json:"inlineCard,omitempty"`
}

type CardSpec struct {
	// Path is the absolute path the agent serves its Agent Card on, on the
	// revision's own Service. It must start with "/", use only the unreserved
	// characters, the sub-delimiters !$&'()*+,;= , ":" and "@", and be at most
	// 1024 characters. Anything else is refused at apply time, an empty string
	// included (design 02 A76). Omitting the field takes the default.
	//
	// That class is RFC 3986 section 3.3's `pchar` MINUS `pct-encoded`. The
	// operator treats this value as a DECODED path: it is escaped into the
	// request URL and arrives as the path that was written, whatever the class
	// admits (TestCardURLCarriesAnAdmittedPathWithoutChangingIt). What "?", "#"
	// and "%" cost is not bytes but MEANING — this field is one path and cannot
	// express a query, a fragment, or a pre-encoded byte. A "?" becomes a
	// literal "?" inside the path, and /card%20.json asks the agent for a path
	// whose name contains "%20". Refusing the three at apply time says the field
	// cannot express what the author meant, instead of 404ing later.
	//
	// What the class does NOT exclude: dot segments, so /../../card.json is
	// admitted, and a host-shaped path, so //elsewhere.example.com/card.json is
	// admitted. Neither moves the fetch — cardURL writes the revision's own
	// authority first and url.URL keeps a path a path (internal/controller/
	// authprobe.go). It is that construction, not this schema, that stops a
	// path naming a host. Both are sent as written, and what answers is the
	// agent's own server: a Go http.ServeMux cleans the path and redirects,
	// which the operator reports as Registered=False, reason CardRedirected.
	//
	// 1024 is a choice with headroom, not a limit anything imposes: describeProbe
	// quotes this value raw into a condition message, and metav1.Condition's
	// message caps at 32768 characters. It is a maxLength rather than a CEL
	// size() check, and the cost of that is measured: TooLong is BLOCKING, so
	// when it fires the API server evaluates no CEL rule on the object and an
	// over-long path reads the API server's own wording, never the message
	// below (A76).
	//
	// Validation ratcheting keeps an Agent stored before these rules updatable:
	// its status is writable and an unrelated spec field can be edited, while a
	// newly invalid path is still refused (TestAStoredCardPathStaysEditable,
	// measured at Kubernetes 1.36.2).
	// +kubebuilder:default=/.well-known/agent-card.json
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:XValidation:rule=`self.matches("^/[A-Za-z0-9._~!$&'()*+,;=:@/-]*$")`,message="spec.card.path is not a URL: start with '/', use only letters, digits, '-._~!$&'()*+,;=:@/'. '?'/'#' would never be read as a query or a fragment; /card%20.json is a path whose name contains '%20'."
	// +optional
	Path string `json:"path,omitempty"`
}

// KnowledgeBinding pins one graph version. Binds are refused to versions that
// are not active or superseded (design 01 A5.2).
//
// The graph reference is inline rather than wrapped in a graphRef object: the
// wrapper named a protocol, not a choice, so it nested without discriminating.
// Compare ExposeSpec, whose arm does select between protocols and earns it.
// Graphs resolve in the agent's own namespace, for the reason ToolBinding gives.
type KnowledgeBinding struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Version is pinned. "active" is permitted only in the local profile.
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version"`
	// Scope narrows what this agent may read: injected by the gateway, enforced
	// by the provider (design 01 A1).
	// +optional
	Scope *KGScope `json:"scope,omitempty"`
}

type KGScope struct {
	// +optional
	EntityTypes []string `json:"entityTypes,omitempty"`
}

// ToolBinding grants this agent one MCP tool server, resolved in the agent's own
// namespace. A name may be served by a Connector tool facet or by an MCPServer
// CR; names are unique across both kinds within a namespace, enforced at
// admission (design 11 §4), so the binding needs no kind discriminator — which
// is why the reference is inline rather than wrapped.
//
// There is deliberately no namespace field. Design 24 §4.1 derives the `can_call`
// ReBAC tuple FROM this binding, so a cross-namespace reference would authorize
// itself: whoever may create an Agent in one namespace could reach a tool in
// another. Cross-namespace tool use needs consent from the target namespace (the
// ReferenceGrant shape) — a design change, not a field.
type ToolBinding struct {
	// Name is a logical identifier for this binding, used in the revision digest.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// HostPrefix gives this binding a tool host of its own,
	// <hostPrefix>.<agent>.<namespace>.tools.<suffix>, which the agent finds in
	// ASSAYD_TOOL_HOST_<PREFIX>: the prefix in upper case, with - as _. One
	// binding may leave it out, and is served at the Agent's own tool host, in
	// ASSAYD_TOOL_HOST. Changing it closes the old host at once, also for the
	// revision that serves, which is then without the tool until a revision that
	// uses the new host is promoted (designs 35 and 39).
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	HostPrefix string `json:"hostPrefix,omitempty"`

	// BackendRef names an AgentgatewayBackend in the Gateway namespace that
	// carries the MCP server's address. The operator never writes a Backend;
	// an administrator authors one per approved MCP server (design 30).
	// +optional
	BackendRef *ToolBackendRef `json:"backendRef,omitempty"`

	// AllowedTools is the allowlist of tool names this binding grants. Each
	// entry matches ^[A-Za-z0-9_.-]{1,64}$. The gateway refuses any tool call
	// whose name is not in this list (design 30).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]{1,64}$`
	// +optional
	AllowedTools []string `json:"allowedTools,omitempty"`

	// RateLimitPerMinute caps how many tool calls this binding allows per
	// minute, per downstream IP, per proxy replica. Unset means no limiter.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10000
	// +optional
	RateLimitPerMinute *int32 `json:"rateLimitPerMinute,omitempty"`

	// RequiresApproval routes calls through the approval interceptor, which
	// returns a retryable typed pending and issues a single-use voucher the
	// gateway consumes (design 22).
	// +optional
	RequiresApproval bool `json:"requiresApproval,omitempty"`

	// CallerAuth makes the gateway check who calls these tools. Unset, any Pod
	// that reaches the gateway and knows this Agent's tool host may call them.
	// With ServiceAccountToken, the Agent runs as a ServiceAccount of its own,
	// and its tool route refuses every call that does not carry that
	// ServiceAccount's token. The agent must send the token in the file named by
	// ASSAYD_TOOL_TOKEN_FILE, read again for each request; an agent that does
	// not loses its tools (design 32). With a hostPrefix the variable is
	// ASSAYD_TOOL_TOKEN_FILE_<PREFIX>, and its token works at that host only.
	// +optional
	CallerAuth ToolCallerAuth `json:"callerAuth,omitempty"`
}

// ToolCallerAuth is how a tool binding's caller proves who it is.
// +kubebuilder:validation:Enum=ServiceAccountToken
type ToolCallerAuth string

// ToolCallerServiceAccountToken: a Kubernetes service account token made out to
// the Agent's own tool host.
const ToolCallerServiceAccountToken ToolCallerAuth = "ServiceAccountToken"

// ToolBackendRef names an AgentgatewayBackend in the Gateway namespace.
type ToolBackendRef struct {
	// Name is a DNS-1123 subdomain name of the AgentgatewayBackend.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// LLMArm discriminates an endpoint identity. Design 02 A24: an endpoint is
// `{arm, that arm's instance fields, model}` — NOT `(provider, model)`, which is
// non-injective. Two Azure OpenAI resources share the arm and a model name while
// differing in endpoint, deployment, region and BAA posture, so a flat string
// cannot tell them apart: the compiler could not prove requested-is-a-subset-of-
// permitted, design 20 could not target the right fallback, and price and drift
// attribution had to guess (r8 BLOCKER 6).
// +kubebuilder:validation:Enum=anthropic;openai;azureopenai;vertexai;bedrock;custom
type LLMArm string

const (
	ArmAnthropic   LLMArm = "anthropic"
	ArmOpenAI      LLMArm = "openai"
	ArmAzureOpenAI LLMArm = "azureopenai"
	ArmVertexAI    LLMArm = "vertexai"
	ArmBedrock     LLMArm = "bedrock"
	ArmCustom      LLMArm = "custom"
)

// AzureOpenAIInstance is what distinguishes two Azure resources. Design 03
// §3.4.1.1: this arm carries no `model` field, and at `apiVersion: v1` the model
// may be supplied by the request — which is why a models-narrowed allowlist
// entry is rejected for it unless a non-v1 deploymentName pins the identity.
type AzureOpenAIInstance struct {
	// +kubebuilder:validation:MinLength=1
	Endpoint string `json:"endpoint"`
	// +optional
	DeploymentName string `json:"deploymentName,omitempty"`
	// +optional
	APIVersion string `json:"apiVersion,omitempty"`
}

type VertexAIInstance struct {
	// +kubebuilder:validation:MinLength=1
	ProjectID string `json:"projectId"`
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`
}

type BedrockInstance struct {
	// +kubebuilder:validation:MinLength=1
	Region string `json:"region"`
	// +optional
	Guardrail string `json:"guardrail,omitempty"`
}

type CustomInstance struct {
	// +kubebuilder:validation:MinLength=1
	Host string `json:"host"`
	// +optional
	Port int32 `json:"port,omitempty"`
	// +optional
	PathPrefix string `json:"pathPrefix,omitempty"`
}

// LLMEndpoint is one endpoint identity: an arm, that arm's instance fields, and
// a model where the arm carries one.
//
// The instance block must match the arm, or the identity is not an identity —
// an azureopenai entry with no instance names every Azure resource in the
// tenant, which is the collapse this type exists to prevent. Two Azure
// resources share the arm and a model name while differing in endpoint,
// deployment, region and BAA posture, so the instance block is what
// distinguishes them.
// +kubebuilder:validation:XValidation:rule="(self.arm == 'azureopenai') == has(self.azureopenai)",message="arm azureopenai requires an azureopenai block (endpoint; deploymentName where the model is pinned); no other arm may set it. Two Azure resources share arm and model while differing in endpoint."
// +kubebuilder:validation:XValidation:rule="(self.arm == 'vertexai') == has(self.vertexai)",message="arm vertexai requires spec.llm…vertexai (projectId, region), and no other arm may set it"
// +kubebuilder:validation:XValidation:rule="(self.arm == 'bedrock') == has(self.bedrock)",message="arm bedrock requires spec.llm…bedrock (region), and no other arm may set it"
// +kubebuilder:validation:XValidation:rule="(self.arm == 'custom') == has(self.custom)",message="arm custom requires spec.llm…custom (host), and no other arm may set it"
// +kubebuilder:validation:XValidation:rule="self.arm != 'azureopenai' || !has(self.model)",message="arm azureopenai carries no model field; the deployment is the identity (design 03 §3.4.1.1). Set azureopenai.deploymentName instead."
type LLMEndpoint struct {
	Arm LLMArm `json:"arm"`
	// Model is carried by anthropic, openai, vertexai, bedrock and custom.
	// azureopenai does not have one — see the CEL rule above.
	// +optional
	Model string `json:"model,omitempty"`
	// +optional
	AzureOpenAI *AzureOpenAIInstance `json:"azureopenai,omitempty"`
	// +optional
	VertexAI *VertexAIInstance `json:"vertexai,omitempty"`
	// +optional
	Bedrock *BedrockInstance `json:"bedrock,omitempty"`
	// +optional
	Custom *CustomInstance `json:"custom,omitempty"`
}

// LLMAllowEntry is an endpoint identity with `models` in place of `model`: the
// permitted set, which requested providers must be a subset of.
//
// A models-narrowed entry on azureopenai requires azureopenai.deploymentName:
// at apiVersion v1 the model may be supplied by the request, so nothing in
// the emitted provider block constrains it without a pinned deployment
// (design 03 §3.4.1.1, A19).
// +kubebuilder:validation:XValidation:rule="(self.arm == 'azureopenai') == has(self.azureopenai)",message="arm azureopenai requires an azureopenai instance block; an arm-level entry names every Azure resource in the tenant"
// +kubebuilder:validation:XValidation:rule="(self.arm == 'vertexai') == has(self.vertexai)",message="arm vertexai requires a vertexai instance block"
// +kubebuilder:validation:XValidation:rule="(self.arm == 'bedrock') == has(self.bedrock)",message="arm bedrock requires a bedrock instance block"
// +kubebuilder:validation:XValidation:rule="(self.arm == 'custom') == has(self.custom)",message="arm custom requires a custom instance block"
// +kubebuilder:validation:XValidation:rule="self.arm != 'azureopenai' || !has(self.models) || (has(self.azureopenai) && has(self.azureopenai.deploymentName))",message="a models-narrowed azureopenai entry requires deploymentName: at apiVersion v1 the model may be request-supplied, so without a pinned deployment the allowlist cannot be enforced."
type LLMAllowEntry struct {
	Arm LLMArm `json:"arm"`
	// Models narrows the entry. Absent means every model this identity serves.
	// +optional
	Models []string `json:"models,omitempty"`
	// +optional
	AzureOpenAI *AzureOpenAIInstance `json:"azureopenai,omitempty"`
	// +optional
	VertexAI *VertexAIInstance `json:"vertexai,omitempty"`
	// +optional
	Bedrock *BedrockInstance `json:"bedrock,omitempty"`
	// +optional
	Custom *CustomInstance `json:"custom,omitempty"`
}

type LLMSpec struct {
	// Providers are endpoint IDENTITIES, not strings (A53).
	// +optional
	Providers []LLMEndpoint `json:"providers,omitempty"`
	// EgressAllowlist may be pinned by a compliance profile (ADR-0014). It is the
	// permitted set; Providers must be a subset of it.
	// +optional
	EgressAllowlist []LLMAllowEntry `json:"egressAllowlist,omitempty"`
	// Fallback is the ModelDrifted remediation target (design 20). It is a full
	// endpoint identity because design 20 A2 keys drift on one: an arm plus a
	// model name would let a canary against a healthy deployment clear drift on
	// the one that was actually drifting.
	// +optional
	Fallback *LLMEndpoint `json:"fallback,omitempty"`
}

type BudgetSpec struct {
	// +optional
	TokensPerDay *int64 `json:"tokensPerDay,omitempty"`
	// USDPerDay names a daily spend ceiling. NOTHING COMPILES IT TODAY: the
	// whole of spec.budget is refused at admission (AgentSpec's XValidation,
	// ADR-0030 step 1), and a budget stored before that refusal is
	// PolicyCompileFailed.
	//
	// This comment used to promise that it "compiles at the max price across
	// allowed models; a model matching no pricing pattern is a compile error
	// (ADR-0020)". ADR-0028 supersedes ADR-0020 and withdraws that guarantee:
	// the gateway tier bounds sustained rate rather than any single request, no
	// overshoot bound is published at all (Amendment 1), and neither tier is
	// exact in USD. The sentence survived here because test/docs scans docs/**
	// and never read api/**; docs/reference/crd-agent.md, which is generated
	// from this comment, is what surfaced it.
	// +optional
	USDPerDay *string `json:"usdPerDay,omitempty"`
	// +optional
	TaskTimeout *metav1.Duration `json:"taskTimeout,omitempty"`
	// +optional
	MaxHops *int32 `json:"maxHops,omitempty"`
}

// WS-4a: spec.loop is refused while nothing enforces it. The rule is on the type
// (not on AgentSpec) to avoid CEL's __loop__ escape issues with oldSelf.value().
// A field-scoped transition rule blocks creates and additions while allowing
// legacy status writes, finalizer operations, unrelated spec edits, and removal.
//
// +kubebuilder:validation:XValidation:rule="oldSelf.hasValue()",message="spec.loop is not enforced yet: design 22's re-entry guard does not exist. Remove spec.loop.",optionalOldSelf=true
type LoopSpec struct {
	// AllowReentry opts into bounded revisits. Default is any-revisit-denied.
	// +optional
	AllowReentry bool `json:"allowReentry,omitempty"`
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxVisits int32 `json:"maxVisits,omitempty"`
}

// ReleaseSpec is the rollback request surface. Design 02 promised instant
// rollback and retention delivered it — a retained revision's workload, Service
// and immutable material all survive — but until ADR-0031 nothing could ask for
// one. Reapplying the old YAML is not the same operation: env-source CONTENT is
// part of the revision identity, so once a referenced ConfigMap has drifted the
// same spec computes a NEW digest and mints a new revision rather than
// returning to the evaluated one. Status is operator-owned, so a user cannot
// set activeRevisionDigest either.
//
// A field rather than a request CR, because rollback is durable desired state:
// a transient request object races the spec and is reverted by the next
// reconcile, while a field survives GitOps. The consequence GitOps users must
// know is the same one: the pin belongs in the source of truth, or their
// reconciler will revert a manual patch.
type ReleaseSpec struct {
	// TargetRevisionDigest pins the release to a retained revision, named by its
	// FULL SHA-256 — never the 40-bit workload name, which a chosen collision can
	// forge (A57). Unset means follow the ordinary desired spec.
	//
	// The pinned revision is SELECTED, never recomputed: the operator serves the
	// retained material that revision was evaluated with, which is the whole
	// point under source drift.
	//
	// A pin is checked before it is served, and a refused pin rolls nothing
	// back: Degraded=True names the reason and the active revision keeps
	// serving. On every Agent, a pin to a revision that reads a Secret value
	// which has changed or gone since is refused with PinnedSecretChanged. On an
	// Agent that declares spec.gates, with the EvalSuite CRD installed, a pin
	// needs a Passed verdict recorded for that revision, in status.eval's pair
	// or in status.eval.passed[], against any suite; without one it is refused
	// with PinnedRevisionNotEligible, and so is a pin to the revision the
	// current spec mints, or to one status.eval.failed[] records against the
	// suite in force. An Agent CRD too old to keep status.eval records no pass,
	// so there every such pin is refused. To serve a revision with no recorded
	// pass, leave the pin in place and remove spec.gates.
	//
	// An admitted pin is served without another evaluation, under
	// GatesBypassed=True/PinnedRollback, and is judged again on each pass until
	// it serves. A pin to the revision already serving is not judged by these
	// rules, and reads GatesBypassed only while status.eval's pair records no
	// Passed verdict for it (design 38, design 16 Q5).
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	TargetRevisionDigest string `json:"targetRevisionDigest,omitempty"`
}

// GateRef names the EvalSuite a candidate revision must pass.
type GateRef struct {
	// EvalSuiteRef is the name of an EvalSuite in the Agent's own namespace.
	// +kubebuilder:validation:MinLength=1
	EvalSuiteRef string `json:"evalSuiteRef"`
}

type ExposeSpec struct {
	// +optional
	A2A *ExposeProtocol `json:"a2a,omitempty"`
}

// ExposeProtocol is one protocol's exposure. An a2a block must state its
// authentication, and auth has no default (design 03 §3.4.4, ADR-0034 C2): a
// default would choose the Agent's identity story — OAuth or shared bearer keys
// — for a developer who never chose one, and the API server would write it into
// every stored object, where nobody can tell it from a choice.
//
// An upgraded install enforces this only once this CRD is applied: the chart
// ships the CRD under crds/, which helm upgrade never updates, so until then
// auth still defaults to oauth and apikey is refused.
//
// +kubebuilder:validation:XValidation:rule="has(self.auth)",message="spec.expose.a2a.auth is required and has no default: set apikey (keys in the group named for this namespace), none (an unauthenticated route), or oauth (not compilable until design 06 ships)"
// +kubebuilder:validation:XValidation:rule="!has(self.agentCallers) || (has(self.auth) && self.auth == 'apikey')",message="spec.expose.a2a.agentCallers requires auth: apikey: with auth: none anyone who reaches the gateway already gets through, so the list would admit nobody new and refuse nobody"
type ExposeProtocol struct {
	// +kubebuilder:validation:Enum=cluster;org;public
	// +kubebuilder:default=cluster
	Visibility string `json:"visibility,omitempty"`
	// Auth is how the Agent's route authenticates callers. It is required by a
	// CEL rule on the a2a block rather than by `required`, so the refusal names
	// the fix.
	//
	//   - apikey: API keys, admitting the one group named for this Agent's
	//     namespace. There is no field that names another group (design 03 §1.1).
	//   - none: an unauthenticated route.
	//   - oauth: admitted, and not compilable until design 06 ships.
	//
	// With the gateway enabled, apikey and none are enforced for a NEW Agent:
	// apikey's route is published only after the operator's API-key policy
	// refuses an anonymous request, and none's is published at once, labelled
	// assayd.dev/auth: none. oauth is PolicyCompileFailed. A served none Agent
	// edited to apikey is locked in place: the operator writes the policy onto
	// the route already serving, and records apikey only after an anonymous
	// request through that route goes 200 then 401 (design 03 §3.3.3, J2). The
	// reverse, apikey to none, is refused: recreate the Agent. An Agent stored
	// while this field defaulted carries auth: oauth whether or not a person
	// chose it: removing a default migrates nothing.
	// +kubebuilder:validation:Enum=none;oauth;apikey
	// +optional
	Auth string `json:"auth,omitempty"`
	// AgentCallers are the Agents, in this Agent's namespace, that may call it
	// with their own ServiceAccount token (design 37). It needs auth: apikey.
	//
	// They call another address, `<name>.<namespace>.agents.<suffix>`, where the
	// gateway admits only a token made out to that address by one of the listed
	// Agents. This Agent's own address, its API keys and its policy stay as they
	// are, and a listed Agent that also holds an API key can still use that one.
	//
	// The list follows the current spec. It belongs to no revision: an edit
	// takes effect without one, and a rollback does not restore a removed
	// caller. Adding or removing a caller briefly interrupts all of this Agent's
	// calling Agents, because the route is withdrawn before its policy changes.
	// It never affects API-key callers.
	//
	// AgentCallersApplied reports whether the list is in force.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=name
	// +optional
	AgentCallers []AgentCaller `json:"agentCallers,omitempty"`
}

// CalledAgent names one Agent that this one calls (design 37). It is an object
// so that a namespace can be added later.
type CalledAgent struct {
	// Name is the called Agent's name, in this Agent's namespace. Nothing checks
	// that it exists.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=52
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	Name string `json:"name"`
}

// AgentCaller names one Agent that may call this one (design 37). It is an
// object so that a namespace can be added later.
type AgentCaller struct {
	// Name is the calling Agent's name, in this Agent's namespace. Nothing checks
	// that it exists: an Agent created under this name later may call too.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=52
	// +kubebuilder:validation:Pattern=`^[a-z]([a-z0-9-]*[a-z0-9])?$`
	Name string `json:"name"`
}

// AgentPhase renders in `kubectl get agents`. Guard states (BudgetHeld, Killed)
// win over rollout states.
// +kubebuilder:validation:Enum=Pending;Held;Canary;Ready;Degraded;BudgetHeld;Killed
type AgentPhase string

const (
	PhasePending    AgentPhase = "Pending"
	PhaseHeld       AgentPhase = "Held"
	PhaseCanary     AgentPhase = "Canary"
	PhaseReady      AgentPhase = "Ready"
	PhaseDegraded   AgentPhase = "Degraded"
	PhaseBudgetHeld AgentPhase = "BudgetHeld"
	PhaseKilled     AgentPhase = "Killed"
)

// Condition types. Every unavailable guarantee surfaces as one of these — the
// platform never degrades silently (NFR-8).
const (
	CondRegistered                  = ConditionType("Registered")
	CondCardUnsigned                = ConditionType("CardUnsigned")
	CondIdentityIssued              = ConditionType("IdentityIssued")
	CondIdPUnavailable              = ConditionType("IdPUnavailable")
	CondOnBehalfOfUnavailable       = ConditionType("OnBehalfOfUnavailable")
	CondIdentityBootstrapIncomplete = ConditionType("IdentityBootstrapIncomplete")
	CondKnowledgeBound              = ConditionType("KnowledgeBound")
	CondGatesPassed                 = ConditionType("GatesPassed")
	CondGatesSkipped                = ConditionType("GatesSkipped")
	CondGatesBypassed               = ConditionType("GatesBypassed")
	CondSandboxDowngraded           = ConditionType("SandboxDowngraded")
	CondTaskStateUnverified         = ConditionType("TaskStateUnverified")
	CondScratchpadDegraded          = ConditionType("ScratchpadDegraded")
	CondBudgetExhausted             = ConditionType("BudgetExhausted")
	CondBudgetEnforcementDegraded   = ConditionType("BudgetEnforcementDegraded")
	CondPricingStale                = ConditionType("PricingStale")
	CondReceiptsDegraded            = ConditionType("ReceiptsDegraded")
	CondKilled                      = ConditionType("Killed")
	CondReady                       = ConditionType("Ready")
	CondDegraded                    = ConditionType("Degraded")
	// CondProgressing reports a rollout in flight. Added by A13: without it, a
	// spec edit on a serving agent had to be reported either as Canary — whose
	// meaning §3.3 fixes as "weights are shifting", which is false before design
	// 03 exists — or as Ready=False on an agent that is serving normally, which
	// trips every alert keyed on the canonical condition.
	CondProgressing = ConditionType("Progressing")
	// CondActiveRevisionPassUnrecorded says that, while a gate is enforced,
	// no Passed verdict is recorded for the active revision, in status.eval
	// or status.eval.passed[], pinned or not (design 16 A25).
	CondActiveRevisionPassUnrecorded = ConditionType("ActiveRevisionPassUnrecorded")

	// Thirteen conditions design 02 §3.1 declares that had no constant here.
	// Nine predate the round that added this comment; the vocabulary drifted
	// unnoticed because the closure test asserted a hard-coded count and never
	// compared a single name. Grouped by the design that raises each.
	CondPolicyCompileFailed      = ConditionType("PolicyCompileFailed")      // design 03 §5
	CondPolicyApplyIncomplete    = ConditionType("PolicyApplyIncomplete")    // design 03 §3.3.2
	CondPolicyInputDrifted       = ConditionType("PolicyInputDrifted")       // design 03 A29
	CondCapabilityUnavailable    = ConditionType("CapabilityUnavailable")    // design 03 A33
	CondRevisionRecordUnreadable = ConditionType("RevisionRecordUnreadable") // design 03 A28
	CondLLMFallbackUnavailable   = ConditionType("LLMFallbackUnavailable")   // design 03 A34 / design 20 A3
	CondGatewayIncompatible      = ConditionType("GatewayIncompatible")
	CondModelDrifted             = ConditionType("ModelDrifted") // design 20
	CondGovernanceSkipped        = ConditionType("GovernanceSkipped")
	CondEnvSourceUnresolved      = ConditionType("EnvSourceUnresolved")     // A20
	CondRevisionMaterialChanged  = ConditionType("RevisionMaterialChanged") // A20/A23
	// CondImageSignatureUnverified is set True, reason
	// SignatureVerificationNotBuilt, from each exit that builds a pass's
	// conditions: assayd verifies no image signature and does not detect an
	// admission verifier installed outside it, and the message says whether a
	// sha256 digest pins spec.runtime.image. It is an announcement, not an incident, and touches
	// neither Ready nor Degraded (design 02 A78, the human's decision of
	// 2026-09-29; design 07 A2).
	CondImageSignatureUnverified = ConditionType("ImageSignatureUnverified")
	// CondEnvSourceProtectionUnavailable is NO LONGER RAISED. It announced the
	// env-source bypass while A20, A35 and A42 were design; A42's run namespace
	// closed the last of it (design 02 A61) and a real-cluster test proves it.
	// The type stays in §3.1's closed vocabulary so an operator built after A42
	// can still CLEAR a stale True left by one built before; removing it from
	// the API is a later, separate amendment.
	CondEnvSourceProtectionUnavailable = ConditionType("EnvSourceProtectionUnavailable")
	// CondRevisionHashCollision reports two DIFFERENT projections sharing one
	// 40-bit revision name (A37). It is terminal: the operator will not adopt or
	// rewrite a workload whose recorded digest disagrees with the desired one,
	// because doing so is exactly the gate bypass the collision buys.
	CondRevisionHashCollision = ConditionType("RevisionHashCollision")
	// CondRevisionMaterialCollision reports a revision-scoped copy that already
	// exists under the expected name but does not satisfy the whole invariant —
	// kind, owner UID, immutability, bytes (A39). It is terminal for the same
	// reason as above: adopting by name is how a name that looks right comes to
	// hold content nobody hashed.
	CondRevisionMaterialCollision = ConditionType("RevisionMaterialCollision")
	// CondRevisionRecordUnsupported reports a retained revision whose record was
	// written by a schema version this operator no longer carries a decoder for
	// (design 03 A39). Deliberately NOT the corruption condition: "damaged" and
	// "written by a version I dropped" call for different human actions, and
	// collapsing them tells the operator to go looking for the wrong thing.
	CondRevisionRecordUnsupported = ConditionType("RevisionRecordUnsupported")
	// CondRevisionMaterialUnavailable reports a revision-scoped copy that is
	// missing, or whose owner UID or digest disagrees with the record (A41). The
	// revision's route goes to weight 0: losing availability is the right
	// direction when the alternative is serving material nobody can vouch for.
	CondRevisionMaterialUnavailable = ConditionType("RevisionMaterialUnavailable")
	// CondRunNamespaceUnavailable reports that the operator-owned run namespace
	// an Agent's workload and material must live in (design 02 A42/A60) cannot
	// be used. Reasons: NotCreatedByOperator (a namespace of that name exists
	// that the binding record does not vouch for — pre-created, or deleted and
	// recreated), NameCollision (two source namespaces truncate-and-hash to one
	// run name), Terminating (teardown in progress; clears by itself),
	// BindingRecordInvalid (the record is missing a field, carries an unknown
	// state, or a schema version this operator does not decode) and
	// LabelAuthorityAbsent (the admission policies that reserve the assayd.dev
	// namespace labels to the operator are not installed). All but Terminating
	// are terminal until a human acts, and the message says what to do.
	CondRunNamespaceUnavailable = ConditionType("RunNamespaceUnavailable")
	// CondToolPolicyApplied reports whether the tool policy (design 30) is
	// applied. True only after the published route's intended Backend is
	// confirmed in the live spec AND status predicates pass; otherwise False
	// with the reason that applies (A1.1). It NEVER changes Ready, Degraded or
	// A2A serving.
	CondToolPolicyApplied = ConditionType("ToolPolicyApplied")
	// CondAgentCallersApplied reports whether spec.expose.a2a.agentCallers is in
	// force (design 37), and names the Agents that may call. It is present only
	// while the list is set, or while a removed list's route is still being
	// withdrawn. True only after the gateway accepted the policy and a route
	// with a backend. A reconcile that ends early repeats the last report,
	// unless it withdrew the route or could not check it. It NEVER changes Ready.
	CondAgentCallersApplied = ConditionType("AgentCallersApplied")
)

type AgentStatus struct {
	// +optional
	Phase AgentPhase `json:"phase,omitempty"`
	// ActiveRevision serves traffic.
	// +optional
	ActiveRevision string `json:"activeRevision,omitempty"`
	// CandidateRevision is held at weight 0 until its gates pass. At most one is
	// ever in flight; a new generation supersedes it.
	// +optional
	CandidateRevision string `json:"candidateRevision,omitempty"`
	// ActiveRevisionDigest and CandidateRevisionDigest are the FULL SHA-256 of
	// each revision's behaviour projection, and are the only values compared to
	// decide revision identity (A37).
	//
	// The two fields above are 40-bit names. A chosen 40-bit collision against an
	// attacker-controlled projection takes about a second, and comparing names
	// let a malicious spec present itself as a revision that had already passed
	// its gate. The names stay, because a workload needs one and the ACTIVE
	// column needs to be readable; the decision moved to these.
	// +optional
	ActiveRevisionDigest string `json:"activeRevisionDigest,omitempty"`
	// +optional
	CandidateRevisionDigest string `json:"candidateRevisionDigest,omitempty"`
	// ServiceReplacedRevision and ServiceReplacedAt record the last revision
	// Service this operator DELETED and recreated because it could not repair
	// it in place (design 02 §3.2, A77). They bound that operation to one per
	// revision per cooldown.
	//
	// They live in `status` and not on the Service, which is where the first
	// implementation put them, because `status` is the non-forgeable side: this
	// controller is its only author and writes it through the status
	// subresource, while `metadata.annotations` is writable by the very
	// principal the bound exists to stop. An annotation bound was measured
	// broken both ways — a future-dated value held the replace forever, which
	// is the permanent wedge this amendment exists to remove, and deleting the
	// value removed the bound entirely and produced a delete, a new ClusterIP
	// and a traffic gap on every pass.
	//
	// The revision is recorded beside the time because a NEW revision gets a
	// new Service, which the last revision's cooldown must not hold.
	// +optional
	ServiceReplacedRevision string `json:"serviceReplacedRevision,omitempty"`
	// ServiceReplacedAt is when this operator last deleted and recreated the
	// revision Service named by serviceReplacedRevision because it could not
	// repair it in place. A second replace of that revision's Service is held
	// until ten minutes after this time (design 02 §3.2, A77).
	// +optional
	ServiceReplacedAt *metav1.Time `json:"serviceReplacedAt,omitempty"`
	// RevisionServices records the UID of each revision Service this operator
	// CREATED OR ADOPTED, per revision and digest (design 02 §3.2, A77). It is
	// the authority for the one destructive act on a Service outside teardown:
	// a revision Service that cannot be repaired in place is deleted and
	// recreated only when its UID equals the one recorded here, whatever its
	// labels or annotations say. The authority is exactly as strong as the RBAC
	// on agents/status, which the chart grants only to this operator.
	//
	// A UID is assigned by the API server and cannot be chosen by whoever
	// creates an object. An entry written from this operator's own create
	// therefore proves it created that Service; the labels and annotations it
	// also stamps prove nothing, being forgeable by any principal who can
	// create a Service in the run namespace and strippable by any who can
	// patch one.
	//
	// An entry is ALSO written, by adoption, for an existing Service that has
	// no entry for its revision and digest, passes provenance, is addressable,
	// and has just been converged to the render. That happens on the first
	// sight of ANY revision's Service without a record — every new revision
	// included, not only an Agent created before this field — so an adopted
	// entry proves only that the object carried this Agent's provenance and
	// was made this operator's shape; it may be an object someone else
	// created at the revision's predictable name. A headless Service is never
	// adopted, and an existing entry is never overwritten by adoption.
	// Entries leave with their revision.
	// +optional
	RevisionServices []RevisionServiceRecord `json:"revisionServices,omitempty"`
	// SupersededCandidates records abandoned in-flight candidates so the
	// transition is auditable rather than silent. It is capped: the audit trail
	// belongs in events and receipts, which are durable, whereas an unbounded
	// status list grows an object nobody prunes.
	//
	// Entries are `<name>@<digest>` (A50). A bare name is not an audit record of
	// WHICH revision was abandoned — two colliding projections share the name,
	// so the trail would be unable to distinguish the one that was superseded
	// from the one that superseded it.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	SupersededCandidates []string `json:"supersededCandidates,omitempty"`
	// Cards carries one entry per live revision — two coexist during a rollout.
	// +optional
	Cards []CardStatus `json:"cards,omitempty"`
	// +optional
	Budget *BudgetStatus `json:"budget,omitempty"`
	// Auth is the per-Agent -auth's applied record: design 03 §3.3's
	// status.auth, in the first slice's subset (§1.1), owed to design 02. It is
	// separate from any per-revision record because -auth belongs to no
	// revision: it follows the Agent's current spec.
	//
	// The operator writes it when the gateway is enabled: a Create transaction
	// while a new Agent's -auth is being applied, and the served mode once it
	// is. The chart installs this CRD under crds/, which helm upgrade never
	// updates, and a status field an operator writes before its CRD carries it
	// is pruned without an error.
	// +optional
	Auth *AuthStatus `json:"auth,omitempty"`
	// ToolPolicy is the publication coordinates for the tool policy (design 30).
	// It is used for cleanup after gateway.namespace changes and to refuse
	// publication when the read-back lacks coordinates.
	//
	// It is the record of the binding without a hostPrefix (design 35).
	// +optional
	ToolPolicy *ToolPolicyStatus `json:"toolPolicy,omitempty"`
	// ToolPolicies is the same record for each binding with a hostPrefix
	// (design 35). An entry stays until its route is withdrawn, so one whose
	// binding is gone from the spec is a withdrawal that has not finished.
	// +listType=map
	// +listMapKey=hostPrefix
	// +optional
	ToolPolicies []PrefixedToolPolicyStatus `json:"toolPolicies,omitempty"`
	// AgentCallers is the record of the route and the policy that let other
	// Agents call this one (design 37). It is written before that route forwards
	// anything, and stays until both are gone.
	// +optional
	AgentCallers *AgentCallersStatus `json:"agentCallers,omitempty"`
	// ToolIntentChecksums records the checksum of the immutable tool intent
	// of each retained revision, keyed by its full SHA-256 revision digest.
	// It holds the word none for a revision whose spec lists no tools. A
	// revision without an entry is one whose tools are not known.
	// The published revision's checksum is retained until withdrawal.
	// +optional
	ToolIntentChecksums map[string]string `json:"toolIntentChecksums,omitempty"`
	// Eval carries the last gate result. It is a printer column because it answers
	// "why is this Held?", which a developer would otherwise reconstruct by
	// reading conditions.
	// +optional
	Eval *EvalStatus `json:"eval,omitempty"`
	// Conditions is a map-list keyed by type: the API server then rejects
	// duplicates outright, for every writer rather than only this operator.
	//
	// The type is closed by ConditionType in Go, NOT by CEL here (A52). A CEL
	// enum was tried and withdrawn: one unrecognised type rejects the ENTIRE
	// status write, so an operator asserting a condition its installed CRD does
	// not list loses `phase`, `activeRevisionDigest` and `Ready` for that Agent
	// and error-loops forever. The chart ships the CRD under `crds/`, which
	// `helm upgrade` never updates, and half the vocabulary belongs to
	// components that ship on their own cadence — so the first one to assert its
	// own condition would take out every Agent it touched. That is NFR-8 with a
	// wider blast radius than the typo the rule was meant to catch.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// RevisionServiceRecord is one revision Service this operator created, or
// adopted after converging it (see AgentStatus.RevisionServices).
type RevisionServiceRecord struct {
	// Revision is the revision the Service belongs to; its name is
	// `<agent>-<revision>`.
	Revision string `json:"revision"`
	// RevisionDigest is the full digest of that revision's projection. The
	// record matches only while the desired revision carries this digest, so a
	// 40-bit name collision between two projections cannot borrow the other's
	// record.
	RevisionDigest string `json:"revisionDigest"`
	// UID is the Service's metadata.uid: as the API server returned it on
	// this operator's create, or as read from the object when it was adopted.
	UID types.UID `json:"uid"`
}

type CardStatus struct {
	Revision string `json:"revision"`
	// RevisionDigest identifies which revision this card belongs to (A50); the
	// field above only names it.
	// +optional
	RevisionDigest string `json:"revisionDigest,omitempty"`
	// +optional
	Name string `json:"name,omitempty"`
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	FetchedAt *metav1.Time `json:"fetchedAt,omitempty"`
	// Digest detects card drift without minting a new revision.
	// +optional
	Digest string `json:"digest,omitempty"`
	// +optional
	Signed bool `json:"signed,omitempty"`
	// SharedTaskState is what the card DECLARED. §3.2 makes the card the
	// declaration point for shared task state, and TaskStateUnverified is keyed
	// off it — so the value has to be recorded rather than re-derived, and a
	// condition that claims to key on it must have something to read.
	// +optional
	SharedTaskState bool `json:"sharedTaskState,omitempty"`
}

// EvalStatus is the last gate result for whichever revision was gated most
// recently — the candidate during a rollout, the active revision otherwise.
type EvalStatus struct {
	// Score is the headline number the gate produced, rendered verbatim in the
	// Eval printer column.
	// +optional
	Score string `json:"score,omitempty"`
	// +optional
	Suite string `json:"suite,omitempty"`
	// Revision names what was gated, so a stale score is recognisable as stale.
	// +optional
	Revision string `json:"revision,omitempty"`
	// RevisionDigest identifies it (A50). The name is 40 bits and a chosen
	// collision against it costs about a second, so a gate controller comparing
	// evalStatus.revision alone can promote a DIFFERENT projection on the verdict
	// this one earned — a decision made before any workload is inspected, so the
	// workload-level collision guard never sees it.
	// +optional
	RevisionDigest string `json:"revisionDigest,omitempty"`
	// +optional
	At *metav1.Time `json:"at,omitempty"`

	// The fields below are design 16 §1.1's record of a run, owed to design
	// 02. Only the operator's eval controller writes them, by merge patch.

	// SuiteDigest is the suite digest the run used: SHA-256 of the canonical
	// JSON of the EvalSuite's spec.
	// +optional
	SuiteDigest string `json:"suiteDigest,omitempty"`
	// EndpointPath is the path, taken from the candidate's card at run start,
	// that each case is sent to. At most 1024 characters: the eval controller
	// refuses a longer one at run start, under EvalBindingUnsupported, before
	// it is written.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	EndpointPath string `json:"endpointPath,omitempty"`
	// CardDigest is the digest of the card EndpointPath was taken from.
	// +optional
	CardDigest string `json:"cardDigest,omitempty"`
	// Blocked is the one reason, if any, why no case can be sent that only
	// the eval controller observes. It applies only while BlockedFor matches
	// the current state.
	// +optional
	Blocked *EvalBlocked `json:"blocked,omitempty"`
	// BlockedFor is the pair, and the Lock deadline, Blocked was computed for.
	// Absent or unmatched reads as not evaluated.
	// +optional
	BlockedFor *EvalBlockedFor `json:"blockedFor,omitempty"`
	// Verdict is the run's state for the recorded pair.
	// +optional
	Verdict EvalVerdict `json:"verdict,omitempty"`
	// Cases holds at most one entry per suite id, sorted by id, for the pair
	// this record names.
	// +kubebuilder:validation:MaxItems=20
	// +optional
	Cases []EvalCaseRecord `json:"cases,omitempty"`
	// Failed records pairs whose run failed, so that neither an automatic
	// re-run nor an edit-free one evaluates them again. At most 10; the
	// oldest is evicted.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Failed []EvalPair `json:"failed,omitempty"`
	// Passed records pairs whose Passed record a run start replaced, at most
	// one per revision digest: a new entry for a revision replaces its old
	// one at the newest place. A Failed verdict removes the revision's entry.
	// At most 10; when full, the oldest whose revision digest is not
	// status.activeRevisionDigest is evicted. It is read to say whether a
	// Passed verdict is recorded for a revision: a rollback pin needs one
	// (design 38). No other promotion is decided by it.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Passed []EvalPair `json:"passed,omitempty"`
}

// EvalVerdict is a run's state.
// +kubebuilder:validation:Enum=Running;Passed;Failed
type EvalVerdict string

const (
	EvalVerdictRunning EvalVerdict = "Running"
	EvalVerdictPassed  EvalVerdict = "Passed"
	EvalVerdictFailed  EvalVerdict = "Failed"
)

// EvalBlocked is a reason no case can be sent, with its message.
type EvalBlocked struct {
	// +optional
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// EvalBlockedFor is what EvalBlocked was computed for.
type EvalBlockedFor struct {
	// +optional
	RevisionDigest string `json:"revisionDigest,omitempty"`
	// +optional
	SuiteDigest string `json:"suiteDigest,omitempty"`
	// LockDeadline is the deadline of the Lock recorded in status.auth when
	// Blocked was computed, if one was.
	// +optional
	LockDeadline *metav1.Time `json:"lockDeadline,omitempty"`
}

// EvalCaseRecord is one case's entry in a run: id, outcome, reason and the
// claim nonce, never the answer text.
type EvalCaseRecord struct {
	// ID is the suite case's id.
	ID string `json:"id"`
	// Outcome is Sending between a claim and its record; otherwise Passed or
	// Failed.
	// +optional
	Outcome EvalCaseOutcome `json:"outcome,omitempty"`
	// Reason names why a case failed.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Claim is the nonce of the send that claimed the case.
	// +optional
	Claim string `json:"claim,omitempty"`
}

// EvalCaseOutcome is a case's state in a run: claimed and in flight, or
// recorded. Spelled as the verdict is.
// +kubebuilder:validation:Enum=Sending;Passed;Failed
type EvalCaseOutcome string

const (
	// EvalCaseSending is a claim with no outcome yet (design 16 §1.1 step 10).
	EvalCaseSending EvalCaseOutcome = "Sending"
	EvalCasePassed  EvalCaseOutcome = "Passed"
	EvalCaseFailed  EvalCaseOutcome = "Failed"
)

// EvalPair is a revision digest and the suite digest it was evaluated against.
type EvalPair struct {
	RevisionDigest string `json:"revisionDigest"`
	SuiteDigest    string `json:"suiteDigest"`
}

type BudgetStatus struct {
	// +optional
	TokensRemaining *int64 `json:"tokensRemaining,omitempty"`
	// +optional
	USDRemaining *string `json:"usdRemaining,omitempty"`
	// USDSpentToday backs the Cost/Day printer column. Spend is what an operator
	// scans a namespace for; remaining is what an agent is throttled on.
	// +optional
	USDSpentToday *string `json:"usdSpentToday,omitempty"`
	// +optional
	WindowResetsAt *metav1.Time `json:"windowResetsAt,omitempty"`
}

// AuthStatus is design 03 §3.3's status.auth in the first slice's subset
// (§1.1): the served -auth mode, what the last Served transaction verified, and
// the transaction in flight. The operator alone writes it. The Create
// transaction is built; Lock and Adopt are not yet.
//
// Three of §3.3's transaction fields are deliberately absent. targetGroups
// and targetKeySource are filled only by a group or key-source change, and in
// the slice the key source is a constant compiled into the operator and the
// admitted group is the one named for the Agent's namespace, so neither can
// change. afterShift is Loosen's flag for waiting on its edit's weight shift,
// and the slice runs no Loosen. They arrive with the scope that makes them
// reachable. An install that keeps this CRD prunes them without an error if a
// later operator writes them (design 03 A68).
//
// Every field is optional. The presence rules in the field comments are the
// design's, and THE SCHEMA DOES NOT ENFORCE THEM: a CEL rule on status rejects
// the whole status write when it fails, which is the failure A52 withdrew a
// condition enum for (see AgentStatus.Conditions). The writer must hold to
// them; no rule here does.
//
// The mode enums are safe where that condition enum was not. A mode is only
// ever recorded from a spec this same CRD admitted, so an operator never needs
// to write a mode its installed CRD lacks.
type AuthStatus struct {
	// Mode is the served -auth mode. It is absent until a transaction first
	// reaches Served; a Create of an auth: none route then records
	// {mode: none} and nothing beside it. So Mode present means a compiler has
	// recorded this Agent's served -auth state. Adopt keys on status.auth as a
	// whole, never on Mode alone (design 03 §3.3.3).
	// +kubebuilder:validation:Enum=apikey;none
	// +optional
	Mode string `json:"mode,omitempty"`
	// KeySource is the canonical selector the served policy selects. Present
	// exactly when Mode is apikey.
	// +optional
	KeySource string `json:"keySource,omitempty"`
	// AdmittedGroups is the sorted set of groups the last Served transaction
	// verified. Present exactly when Mode is apikey. In the slice it is the one
	// group named for the Agent's namespace.
	// +listType=set
	// +optional
	AdmittedGroups []string `json:"admittedGroups,omitempty"`
	// AppliedDigest is the SHA-256 over the canonical -auth policy last Served.
	// Present exactly when Mode is apikey.
	// +optional
	AppliedDigest string `json:"appliedDigest,omitempty"`
	// Verified records how much of the gateway the enforcement probe reached.
	// Present exactly when Mode is apikey.
	// +optional
	Verified *AuthVerification `json:"verified,omitempty"`
	// Transaction is the -auth transaction in flight, absent in steady state.
	// It is keyed on its target (TargetMode, plus TargetDigest for apikey),
	// never on the Agent's generation, so an edit that leaves the desired -auth
	// unchanged does not disturb it (design 03 §3.3).
	// +optional
	Transaction *AuthTransaction `json:"transaction,omitempty"`
	// RouteRefused says the last pass that got a report from the assayd Gateway
	// at the serving route's own generation found the route REFUSED, so
	// PolicyApplyIncomplete stands under ServingRouteNotAccepted. It is
	// design 03 A80's claim store, not a condition: a held pass must know
	// which claim is standing, and the only other record is a human-readable
	// message whose " | " separator two writers reuse, so a claim's extent in
	// it is ambiguous. Cleared only by an explicit tuple that is not broken, at
	// the route's current generation.
	// +optional
	RouteRefused bool `json:"routeRefused,omitempty"`
	// PolicyUnattached is RouteRefused's other half: the last report at the
	// served <agent>-auth's own generation found the Gateway's tuple for it
	// BROKEN, so PolicyApplyIncomplete and GovernanceSkipped stand under
	// AuthPolicyNotAttached (design 03 A80).
	//
	// Broken is four different answers and this flag is ONE BOOLEAN, so it
	// does not record which: the Gateway may have said it attached the policy
	// to nothing, or rejected it outright, or accepted only part of it while
	// reporting it ATTACHED. The field name predates that split and is API, so
	// it stays; read it as "the tuple was broken", never as "the Gateway says
	// it is unattached". The condition message names what the Gateway actually
	// said; a pass that re-derives nothing cannot, and says so (design 03 A83).
	// +optional
	PolicyUnattached bool `json:"policyUnattached,omitempty"`
	// KeySourceEmpty says the last pass whose live list of this Agent's API-key
	// source succeeded found no key there: no ConfigMap carrying the label its
	// <agent>-auth selects in the run namespace, or none holding an entry in
	// data. Entries under binaryData are not counted, because agentgateway
	// 1.8.1 does not read them (design 03 A89). PolicyApplyIncomplete then
	// stands under ApiKeySourceEmpty, and Ready is withheld (design 03 A86,
	// ADR-0034 Amendment 7). A list that fails leaves it as it stood; a list
	// that finds an entry in data clears it. It records a count of entries, not
	// a working key: an entry agentgateway rejects still counts.
	// +optional
	KeySourceEmpty bool `json:"keySourceEmpty,omitempty"`
}

// AuthVerification is how much of the gateway a passing -auth enforcement
// probe reached (design 03 §3.3.3, H2).
type AuthVerification struct {
	// ReplicasProbed is the number of gateway replicas the passing probe
	// reached.
	// +optional
	ReplicasProbed int32 `json:"replicasProbed,omitempty"`
	// ReplicasDeclared is the number of gateway replicas the install declares.
	// The design types it "int or unknown", and ABSENT MEANS UNKNOWN. That is
	// the slice's case: the declared replica count is not a prerequisite of the
	// slice, and no flag carries it. Under H2, a probe that passes with the
	// count unknown still means Ready=True, with an informational reason.
	// +optional
	ReplicasDeclared *int32 `json:"replicasDeclared,omitempty"`
}

// AuthTransaction is one -auth transaction's persisted state, so a restarted
// operator re-enters it where it stopped (design 03 §3.3, §3.3.3).
type AuthTransaction struct {
	// Kind is the transaction. The slice runs Create, Lock and Adopt, and an
	// Adopt only ever sits at stage Refused. Narrow and Loosen are design 03
	// §3.3's later scope: specified, not approved, and nothing can enter them.
	// They are in the enum anyway. The chart installs this CRD under crds/,
	// which helm upgrade never updates, so an enum naming only the slice's
	// kinds would make a later operator that writes Narrow against this CRD
	// lose its entire status write, the failure A52 withdrew a condition enum
	// for.
	// +kubebuilder:validation:Enum=Create;Lock;Narrow;Loosen;Adopt
	// +optional
	Kind string `json:"kind,omitempty"`
	// TargetMode is the mode being applied. A transaction is entered only for
	// a target that compiles (design 03 §3.3.1): none always does, and apikey
	// does when its canonical policy can be rendered. A refused Adopt applies
	// nothing and records no target.
	// +kubebuilder:validation:Enum=none;apikey
	// +optional
	TargetMode string `json:"targetMode,omitempty"`
	// TargetDigest is the SHA-256 of the canonical policy being applied.
	// Present exactly when TargetMode is apikey.
	// +optional
	TargetDigest string `json:"targetDigest,omitempty"`
	// Stage is one of design 03 §3.3's stage names that a transaction can sit
	// in: PreparingRoute, ProbingBefore, ApplyingPolicies, Converging,
	// ProbingAfter, Publishing, or Refused for an Adopt. Served is the chain's
	// terminal outcome and never a value here: the operator records it by
	// writing status.auth.mode and clearing this transaction.
	// +optional
	Stage string `json:"stage,omitempty"`
	// Written is set in the status update that ENTERS ApplyingPolicies, before
	// the policy write, so a crash between the two reads as written. Every
	// re-entry then repeats the write, which is idempotent (design 03 §3.3.3).
	// +optional
	Written bool `json:"written,omitempty"`
	// Deadline is when the current stage's deadline outcome fires. It is a
	// condition, not a timeout: past it the transaction raises
	// PolicyApplyIncomplete and stays in its stage (design 03 §3.3).
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// Probe holds the answers the probe last observed, never the keys.
	// +optional
	Probe *AuthProbe `json:"probe,omitempty"`
	// BeforeObserved is Lock's: its one before-answer was 200 with a recorded
	// card digest, so Served can say "transition observed".
	// +optional
	BeforeObserved bool `json:"beforeObserved,omitempty"`
	// BeforeRevision is Lock's: the revision the route's one backendRef named
	// when that answer came, whose recorded digest the card matched.
	// BeforeObserved counts only while the backendRef still names it, and a
	// promotion clears both.
	// +optional
	BeforeRevision string `json:"beforeRevision,omitempty"`
	// RefusedMode is Adopt's: the desired mode when the Agent was first
	// refused, kept on every later reconcile. An owner's later edit to apikey,
	// from a RefusedMode that is not apikey, is the consent that ends the
	// refusal (K2, design 03 §3.3.3). An Agent whose spec already said apikey
	// when it was refused records apikey, and stays refused.
	// +kubebuilder:validation:Enum=none;apikey;oauth
	// +optional
	RefusedMode string `json:"refusedMode,omitempty"`
}

// AuthProbe holds the anonymous answers an -auth probe last observed, as HTTP
// status codes. It never holds a key.
type AuthProbe struct {
	// Before is Lock's one before-answer: the status an anonymous request to
	// the Agent's card path got before the policy was written. Absent when no
	// answer came, including when the request timed out. The write never waits
	// on it.
	// +optional
	Before *int32 `json:"before,omitempty"`
	// After is the last anonymous answer after the policy was written. The
	// design trusts the policy only on a 401 (design 03 §3.3.3).
	// +optional
	After *int32 `json:"after,omitempty"`
}

// ToolPolicyStatus is design 30's publication coordinates: the route and policy
// namespace, names and UIDs; the Backend name and UID; the serving digest; the
// format marker and intent checksum. Used for cleanup after migration and to
// refuse publication when the read-back lacks coordinates.
type ToolPolicyStatus struct {
	// RouteNamespace is the Gateway namespace where the route and policy live.
	// +optional
	RouteNamespace string `json:"routeNamespace,omitempty"`
	// RouteName is the managed HTTPRoute's name in RouteNamespace.
	// +optional
	RouteName string `json:"routeName,omitempty"`
	// RouteUID is the managed HTTPRoute's UID.
	// +optional
	RouteUID types.UID `json:"routeUID,omitempty"`
	// PolicyName is the managed AgentgatewayPolicy's name in RouteNamespace.
	// +optional
	PolicyName string `json:"policyName,omitempty"`
	// PolicyUID is the managed AgentgatewayPolicy's UID.
	// +optional
	PolicyUID types.UID `json:"policyUID,omitempty"`
	// PolicySpecChecksum is the SHA-256 of the intended tool policy spec.
	// +optional
	PolicySpecChecksum string `json:"policySpecChecksum,omitempty"`
	// BackendName is the AgentgatewayBackend's name the route's backendRef names.
	// +optional
	BackendName string `json:"backendName,omitempty"`
	// BackendUID is the AgentgatewayBackend's UID when the route was published.
	// +optional
	BackendUID types.UID `json:"backendUID,omitempty"`
	// BackendSpecChecksum is the SHA-256 of the approved Backend spec.
	// +optional
	BackendSpecChecksum string `json:"backendSpecChecksum,omitempty"`
	// IntentFormat identifies the encoding used for the published tool intent.
	// +optional
	IntentFormat string `json:"intentFormat,omitempty"`
	// ServingDigest is the full revision digest whose tool intent is published.
	// +optional
	ServingDigest string `json:"servingDigest,omitempty"`
	// IntentChecksum is the SHA-256 of the tool intent ConfigMap's content.
	// +optional
	IntentChecksum string `json:"intentChecksum,omitempty"`
	// MaterialName is the tool intent ConfigMap's name in the run namespace.
	// +optional
	MaterialName string `json:"materialName,omitempty"`
}

// AgentCallersStatus records the route and the policy that let the listed Agents
// call this one (design 37). Both live in the Agent's run namespace. The
// operator withdraws the route when the live policy is not the recorded one.
type AgentCallersStatus struct {
	// RouteName is the HTTPRoute's name.
	// +optional
	RouteName string `json:"routeName,omitempty"`
	// RouteUID is the HTTPRoute's UID.
	// +optional
	RouteUID types.UID `json:"routeUID,omitempty"`
	// PolicyName is the AgentgatewayPolicy's name.
	// +optional
	PolicyName string `json:"policyName,omitempty"`
	// PolicyUID is the AgentgatewayPolicy's UID.
	// +optional
	PolicyUID types.UID `json:"policyUID,omitempty"`
	// PolicySpecChecksum is the SHA-256 of the policy's spec: the listed Agents
	// and the cluster's token keys.
	// +optional
	PolicySpecChecksum string `json:"policySpecChecksum,omitempty"`
}

// PrefixedToolPolicyStatus is the publication record of one tool binding that
// has a hostPrefix (design 35).
type PrefixedToolPolicyStatus struct {
	// HostPrefix is the binding's hostPrefix.
	HostPrefix string `json:"hostPrefix"`

	ToolPolicyStatus `json:",inline"`
}

// Agent names are capped so that `<name>-<revision>` — the workload name the
// operator derives — stays inside the 63-character DNS-1123 label limit. 52 + 1
// + 10 = 63 exactly. Without this an agent could be created and then fail at
// reconcile with an error about a name the user never wrote.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 52",message="an Agent name must be at most 52 characters: the operator appends a 10-character revision suffix to derive workload names, which must fit the 63-character Kubernetes label limit"
//
// The name must also be a DNS-1035 label (lowercase letters, digits and hyphens,
// starting with a letter and ending alphanumeric), because a Service name is a
// DNS-1035 label. See RFC 1035 §2.3.1. A DNS-subdomain name like `example.agent`
// is legal for a custom resource but would make the derived Service name invalid.
// This is a TRANSITION rule (optionalOldSelf=true) so an Agent stored before A83
// can still be finalized and deleted — metadata.name is immutable, so only
// creates are checked.
// +kubebuilder:validation:XValidation:rule="oldSelf.hasValue() || self.metadata.name.matches('^[a-z]([a-z0-9-]*[a-z0-9])?$')",message="Agent name must be a DNS-1035 label (lowercase, starts with letter, ends alphanumeric)",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="!has(self.spec.expose) || !has(self.spec.expose.a2a) || !has(self.spec.expose.a2a.agentCallers) || self.spec.expose.a2a.agentCallers.all(c, c.name != self.metadata.name)",message="spec.expose.a2a.agentCallers names other Agents: an Agent may not list itself"
// +kubebuilder:validation:XValidation:rule="!has(self.spec.agents) || self.spec.agents.all(a, a.name != self.metadata.name)",message="spec.agents names other Agents: an Agent may not list itself"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=ag
// Printer columns are design 02 §3.1's list (A14), and they are a contract: the
// case for a twenty-one-condition status rests on `kubectl get ag` answering the
// common questions without reading one.
//
// Candidate earns its column because Phase no longer implies it. Since A13 a
// rollout in flight renders as Phase=Ready — correctly, the agent IS serving —
// so without this column a candidate that never becomes available shows as a
// completely healthy agent, with Progressing=True visible only to someone who
// thinks to read conditions. Pinned by TestPrinterColumnsMatchTheDesign.
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Active",type=string,JSONPath=`.status.activeRevision`
// +kubebuilder:printcolumn:name="Candidate",type=string,JSONPath=`.status.candidateRevision`
// +kubebuilder:printcolumn:name="Eval",type=string,JSONPath=`.status.eval.score`
// +kubebuilder:printcolumn:name="Cost/Day",type=string,JSONPath=`.status.budget.usdSpentToday`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Agent is any container that speaks A2A and serves an Agent Card.
type Agent struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentSpec   `json:"spec"`
	Status AgentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

type AgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Agent `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Agent{}, &AgentList{})
}

// ConditionType is the closed condition vocabulary of design 02 §3.1, as a Go
// type. conditionSet.set takes one, so a misspelled condition is a COMPILE
// error rather than a runtime silence: `c.set("PolicyApplyIncompelete", …)`
// used to build, run, and leave every consumer watching the correct spelling
// quiet through the degradation it was meant to announce.
type ConditionType string

// designConditions is the closed condition vocabulary of design 02 §3.1. A
// []metav1.Condition accepts any string, so this list and its test are the only
// things standing between the vocabulary and drift.
func designConditions() []ConditionType {
	return []ConditionType{
		CondRegistered,
		CondCardUnsigned,
		CondIdentityIssued,
		CondIdPUnavailable,
		CondOnBehalfOfUnavailable,
		CondIdentityBootstrapIncomplete,
		CondKnowledgeBound,
		CondGatesPassed,
		CondGatesSkipped,
		CondGatesBypassed,
		CondActiveRevisionPassUnrecorded,
		CondSandboxDowngraded,
		CondTaskStateUnverified,
		CondScratchpadDegraded,
		CondBudgetExhausted,
		CondBudgetEnforcementDegraded,
		CondPricingStale,
		CondReceiptsDegraded,
		CondKilled,
		CondReady,
		CondDegraded,
		CondProgressing,
		CondPolicyCompileFailed,
		CondPolicyApplyIncomplete,
		CondPolicyInputDrifted,
		CondCapabilityUnavailable,
		CondRevisionRecordUnreadable,
		CondLLMFallbackUnavailable,
		CondGatewayIncompatible,
		CondModelDrifted,
		CondGovernanceSkipped,
		CondEnvSourceUnresolved,
		CondRevisionMaterialChanged,
		CondImageSignatureUnverified,
		CondEnvSourceProtectionUnavailable,
		CondRevisionHashCollision,
		CondRevisionMaterialCollision,
		CondRevisionRecordUnsupported,
		CondRevisionMaterialUnavailable,
		CondRunNamespaceUnavailable,
		CondToolPolicyApplied,
		CondAgentCallersApplied,
	}
}
