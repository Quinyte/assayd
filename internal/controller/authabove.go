// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/Quinyte/assayd/internal/compiler"
)

// Design 03 A75 (ADR-0034 Amendment 5, the human's L1): a policy on the
// assayd Gateway can answer an anonymous request on an Agent's route with 401
// before `<agent>-auth` exists (A74 case 7), and neither `Create`'s probe nor
// `Lock`'s attribution can tell that 401 from `<agent>-auth`'s. So at every
// ProbingAfter pass the operator reads the Gateway and the policies on it, and
// again after a 401 it would credit, and credits it only when nothing there
// counts. An Agent already served is reported, not held.

// harmlessPolicyFields are the `spec` fields of an AgentgatewayPolicy, as
// `<section>.<field>`, that cannot answer the probe, an anonymous GET of the
// card path, with a status they choose: they set no response status, refuse
// no GET, and hand the request to nothing that can. Every other field counts,
// so a field nothing has classified counts, and the rule errs toward holding.
// `strategy.inheritance` is decided by its value (classifyPolicy).
//
// Design 03 A75's field table is the source of this list, and
// TestTheFieldClassificationIsDesign03sTable pins the two together and
// against every field of the vendored 1.4.1 and 1.5.0 CRDs.
var harmlessPolicyFields = map[string]bool{
	"traffic.buffer":                true,
	"traffic.cors":                  true,
	"traffic.csrf":                  true,
	"traffic.delay":                 true,
	"traffic.hostRewrite":           true,
	"traffic.phase":                 true,
	"traffic.retry":                 true,
	"traffic.timeouts":              true,
	"backend.ai":                    true,
	"backend.health":                true,
	"backend.http":                  true,
	"backend.mcp":                   true,
	"backend.tcp":                   true,
	"backend.tls":                   true,
	"frontend.accessLog":            true,
	"frontend.connect":              true,
	"frontend.http":                 true,
	"frontend.metrics":              true,
	"frontend.networkAuthorization": true,
	"frontend.proxyProtocol":        true,
	"frontend.tcp":                  true,
	"frontend.tls":                  true,
	"frontend.tracing":              true,
}

// authenticationFields are the counting fields that a served Agent's own
// <agent>-auth replaces on its route: for A74 case 7's measured shape, the
// route's authentication replaces the Gateway's. A counting policy is only a
// note on a served Agent when every counting field it sets is one of these,
// its traffic.phase is unset or PostRouting, and it does not set Override.
// Every other counting policy could widen or bypass the route's
// authentication, and is W1's (ADR-0034 Amendment 5).
var authenticationFields = map[string]bool{
	"traffic.apiKeyAuthentication": true,
	"traffic.basicAuthentication":  true,
	"traffic.jwtAuthentication":    true,
}

// classifiedCountingFields are the fields explicitly classified in design 03's
// A75 field table as "counts" (not "counts, replaced" which is authenticationFields,
// nor "harmless"). If a field is not in this map, not in authenticationFields, and
// not in harmlessPolicyFields, it is unclassified: the message must say probe
// attribution CANNOT BE ESTABLISHED rather than asserting it can answer or widen.
// This is the COMPLETE set of plain "counts" rows from A75's table.
var classifiedCountingFields = map[string]bool{
	// traffic section: 7 fields
	"traffic.authorization":   true,
	"traffic.directResponse":  true,
	"traffic.extAuth":         true,
	"traffic.extProc":         true,
	"traffic.headerModifiers": true,
	"traffic.rateLimit":       true,
	"traffic.transformation":  true,
	// backend section: 4 fields
	"backend.auth":           true,
	"backend.extAuth":        true,
	"backend.transformation": true,
	"backend.tunnel":         true,
}

// gatewayAuth is what one read of the Gateway found that makes a 401 on an
// Agent's route unattributable. Any one field set means it stands.
type gatewayAuth struct {
	// policies are the counting AgentgatewayPolicies on the Gateway, as
	// `<namespace>/<name>`.
	policies []string
	// widening are those of them that could widen or bypass a served route's
	// <agent>-auth (W1): every counting policy but one that sets
	// authentication alone (authenticationFields).
	widening []string
	// unclassifiedOnly maps policy keys to their unclassified fields: policies
	// that count ONLY because they set fields not in design 03's field table.
	// For these, the COUNTING message says probe attribution CANNOT BE
	// ESTABLISHED.
	unclassifiedOnly map[string][]string
	// unclassifiedWidening maps policy keys to their unclassified fields that
	// contribute to widening. Even if a policy has classified counting fields
	// (like authentication), if it widens due to unclassified fields, the
	// WIDENING message must be hedged. This is populated when len(unclassified)
	// > 0 AND the policy widens.
	unclassifiedWidening map[string][]string
	// classifiedWidening maps policy keys to their classified widening fields.
	// A policy may have both classified and unclassified widening fields (e.g.,
	// Override + compression). The message should name the known classified
	// cause AND hedge the unclassified fields' effect.
	classifiedWidening map[string][]string
	// unlisted says that the policy list failed: nothing on the Gateway is
	// ruled out, and on a served Agent GovernanceSkipped says so.
	unlisted bool
	// listeners says which ListenerSets the Gateway admits, when it admits
	// any.
	listeners string
	// unreadable says why the Gateway or its policies could not be read:
	// nothing on it can then be ruled out.
	unreadable string
	// gatewayErr and listErr are the errors behind unreadable, for clause 5's
	// hold (design 16 §1.1) to word by class. unreadable names it too (design
	// 03 A90), but quotes a Forbidden get and words NotFound and NoMatch.
	gatewayErr, listErr error
}

// stands reports whether a 401 on the route cannot be credited to
// `<agent>-auth`.
func (g gatewayAuth) stands() bool {
	return len(g.policies) > 0 || g.listeners != "" || g.unreadable != ""
}

// describe names every cause that stands, and what to do about each.
func (g gatewayAuth) describe(gw GatewayConfig) string {
	var parts []string
	if g.unreadable != "" {
		parts = append(parts, g.unreadable)
	}
	if len(g.policies) > 0 {
		// Split policies into those with classified counting fields and those
		// that count ONLY due to unclassified fields.
		var classified, unclassified []string
		for _, p := range g.policies {
			if fields, ok := g.unclassifiedOnly[p]; ok {
				unclassified = append(unclassified, fmt.Sprintf("%s (fields: %s)", p, strings.Join(fields, ", ")))
			} else {
				classified = append(classified, p)
			}
		}
		if len(classified) > 0 {
			parts = append(parts, fmt.Sprintf("the AgentgatewayPolicy %s targets Gateway %s/%s on a listener "+
				"that can take this Agent's traffic, and sets a field that can answer an anonymous request "+
				"with a status of its choosing, 401 included, or strategy.inheritance: Override. Remove it, "+
				"or scope it off that listener by a sectionName, or target the routes it is meant for",
				strings.Join(classified, ", "), gw.Namespace, gw.Name))
		}
		if len(unclassified) > 0 {
			parts = append(parts, fmt.Sprintf("the AgentgatewayPolicy %s targets Gateway %s/%s on a listener "+
				"that can take this Agent's traffic, and sets field(s) this release has not classified. "+
				"Whether the policy can answer an anonymous request with 401, or widen or bypass this route's "+
				"authentication, CANNOT BE ESTABLISHED. The hold is conservative: remove the policy, scope it "+
				"off that listener by a sectionName, target the routes it is meant for, or wait until a release "+
				"classifies the field",
				strings.Join(unclassified, ", "), gw.Namespace, gw.Name))
		}
	}
	if g.listeners != "" {
		parts = append(parts, fmt.Sprintf("Gateway %s/%s admits ListenerSets (spec.allowedListeners."+
			"namespaces.from: %s), whether or not any exists. A ListenerSet's listener can capture this "+
			"Agent's traffic, and this operator does not inspect ListenerSets. Set from: None, or wait "+
			"until the slice inspects ListenerSets", gw.Namespace, gw.Name, g.listeners))
	}
	return strings.Join(parts, "; and ")
}

// holdMessage is why no answer of this pass is credited (A75). got401 says
// whether the probe's answer was the 401 that would otherwise be.
func (g gatewayAuth) holdMessage(gw GatewayConfig, runNS, policy string, got401 bool) string {
	// If ALL counting policies are unclassified-only, the lead is about
	// attribution (we cannot establish whether the 401 came from the policy).
	// If some are classified, the lead asserts capability (we know the policy
	// can answer).
	allUnclassified := len(g.policies) > 0 && len(g.policies) == len(g.unclassifiedOnly)
	for _, p := range g.policies {
		if _, ok := g.unclassifiedOnly[p]; !ok {
			allUnclassified = false
			break
		}
	}

	var lead string
	if allUnclassified {
		// Attribution lead: we cannot establish where the 401 came from.
		if got401 {
			lead = "the last anonymous probe got a 401, and it cannot be attributed to " + runNS + "/" +
				policy + " because"
		} else {
			lead = "no 401 can be attributed to " + runNS + "/" + policy + " while"
		}
		return fmt.Sprintf("%s a Gateway-level policy sets field(s) this release has not classified: %s "+
			"(design 03 §3.3.3, A75)", lead, g.describe(gw))
	}

	// Capability lead: we know the policy can answer.
	lead = "no 401 is credited to " + runNS + "/" + policy + " while"
	if got401 {
		lead = "the last anonymous probe got a 401, and it is not credited to " + runNS + "/" + policy +
			", because"
	}
	return fmt.Sprintf("%s something above the route could answer it whether or not %s has taken: %s "+
		"(design 03 §3.3.3, A75)", lead, policy, g.describe(gw))
}

// wideningMessage is W1's message, on GovernanceSkipped and
// PolicyApplyIncomplete, for an API-key Agent already served beside a policy
// that could widen its route (A75).
func (g gatewayAuth) wideningMessage(gw GatewayConfig) string {
	where := "on a listener that can take this Agent's traffic"
	if g.unreadable != "" {
		where = "on a listener that may take this Agent's traffic (" + g.unreadable + ", so no sectionName " +
			"or selector is taken as keeping it off this route)"
	}
	// Split widening policies into three categories:
	// 1. classifiedOnly: only classified widening fields (known cause)
	// 2. unclassifiedOnly: only unclassified fields (uncertainty message)
	// 3. both: has both classified AND unclassified widening fields (combined message)
	var classifiedOnly, unclassifiedOnly, both []string
	for _, p := range g.widening {
		hasClassified := len(g.classifiedWidening[p]) > 0
		unclassifiedFields := g.unclassifiedWidening[p]
		hasUnclassified := len(unclassifiedFields) > 0
		switch {
		case hasClassified && hasUnclassified:
			// Combined: preserve the known cause AND hedge the unclassified fields.
			both = append(both, fmt.Sprintf("%s sets %s, so it cannot be ruled out that it widens or bypasses "+
				"this route's <agent>-auth; it also sets %s, which this release has not classified, so its effect "+
				"CANNOT BE ESTABLISHED",
				p, strings.Join(g.classifiedWidening[p], ", "), strings.Join(unclassifiedFields, ", ")))
		case hasClassified:
			classifiedOnly = append(classifiedOnly, p)
		case hasUnclassified:
			unclassifiedOnly = append(unclassifiedOnly, fmt.Sprintf("%s (fields: %s)", p, strings.Join(unclassifiedFields, ", ")))
		}
	}
	var parts []string
	if len(classifiedOnly) > 0 {
		parts = append(parts, fmt.Sprintf("the AgentgatewayPolicy %s targets Gateway %s/%s %s, and sets more than "+
			"authentication alone, so it cannot be ruled out that it widens or bypasses this route's "+
			"<agent>-auth. Measured: a Gateway-level authorization rule merges with the route's and admitted a "+
			"group its <agent>-auth refuses, and strategy.inheritance: Override takes the route from "+
			"<agent>-auth. Unmeasured: any other field, a transformation, a header modifier, an external "+
			"processor or authorizer, or a PreRouting phase, could add a credential or answer for the route. "+
			"So this route may admit whatever the Gateway-level policy allows, beyond its own <agent>-auth, "+
			"until the policy is removed, or rescoped off the Gateway or off its serving listener %q",
			strings.Join(classifiedOnly, ", "), gw.Namespace, gw.Name, where, GatewayListenerName))
	}
	if len(both) > 0 {
		parts = append(parts, fmt.Sprintf("the AgentgatewayPolicy %s targets Gateway %s/%s %s. The hold is "+
			"conservative: remove the policy, or rescope it off the Gateway or off its serving listener %q",
			strings.Join(both, "; "), gw.Namespace, gw.Name, where, GatewayListenerName))
	}
	if len(unclassifiedOnly) > 0 {
		parts = append(parts, fmt.Sprintf("the AgentgatewayPolicy %s targets Gateway %s/%s %s, and sets "+
			"field(s) this release has not classified. Whether the policy can answer an anonymous request "+
			"with 401, or widen or bypass this route's authentication, CANNOT BE ESTABLISHED. The hold is "+
			"conservative: remove the policy, scope it off that listener by a sectionName, target the routes "+
			"it is meant for, or wait until a release classifies the field",
			strings.Join(unclassifiedOnly, ", "), gw.Namespace, gw.Name, where))
	}
	msg := strings.Join(parts, "; and ")
	if msg == "" {
		return ""
	}
	return msg + ". The route keeps serving and is not withdrawn (design 03 A75)"
}

// unlistedMessage is GovernanceSkipped=GatewayAuthPolicy's message on an
// API-key Agent already served when the Gateway's policies could not be
// listed. PolicyApplyIncomplete is not raised, so a transient API error does
// not page (A75).
func (g gatewayAuth) unlistedMessage() string {
	return g.unreadable + ". So it cannot be ruled out that a policy on the Gateway widens or bypasses " +
		"this route's <agent>-auth. The route keeps serving; PolicyApplyIncomplete is not raised for this, " +
		"so a transient error does not page (design 03 A75)"
}

// servedNote is what an Agent already served says on GovernanceSkipped's
// message while a cause stands and none overrides: it is reported, not held
// (A75). It claims about the route only what has been measured.
func (g gatewayAuth) servedNote(gw GatewayConfig, mode string) string {
	head := "What would hold a new -auth transaction stands: " + g.describe(gw) + ". This Agent is served " +
		"and is not held; a re-creation of its route or its policy is (design 03 A75)"
	if mode == string(compiler.AuthModeNone) {
		return head + ". Its route carries no <agent>-auth, so a Gateway-level policy can apply there: " +
			"A74 case 7 measured one refusing an anonymous request with 401 on a route with no -auth, so " +
			"callers may be refused although status says auth: none"
	}
	return head + ". No policy on the Gateway sets more than authentication alone, under inheritance " +
		"Default and a PostRouting phase. For API-key authentication, A74 case 7 measured <agent>-auth's " +
		"authentication replacing the Gateway's on this route; for basic and JWT authentication that " +
		"replacement is unmeasured"
}

// gatewayAuthPolicies is A75's read: the assayd Gateway, live, and every
// AgentgatewayPolicy in its namespace, live, uncached and paged, as §3.2's
// foreign detection lists. Only that namespace: a policy's targetRefs and
// targetSelectors are local to its own (§3.2). host is the Agent's hostname,
// which decides which of the Gateway's listeners can take its traffic.
//
// It never fails. A Gateway or a policy list it cannot read, for any reason,
// is a cause that stands, and says why: unlike foreignTrafficPolicies, a
// policy list the API server refuses is not read as empty. A Gateway it cannot
// read does not stop the list: every policy that targets it is then read as
// on a capturing listener, whatever its sectionName or selector, so that a
// policy that would widen a served route is still found (W1).
func (r gatewayPolicyReads) gatewayAuthPolicies(ctx context.Context, host string) gatewayAuth {
	gw := r.Gateway
	var out gatewayAuth
	var g gatewayv1.Gateway
	known := true
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: gw.Namespace, Name: gw.Name}, &g); err != nil {
		known = false
		out.gatewayErr = err
		var why string
		switch {
		case meta.IsNoMatchError(err):
			why = fmt.Sprintf("the Gateway API is not served, so Gateway %s/%s cannot be read", gw.Namespace, gw.Name)
		case apierrors.IsNotFound(err):
			why = fmt.Sprintf("Gateway %s/%s does not exist; create it, or correct --gateway-name and "+
				"--gateway-namespace", gw.Namespace, gw.Name)
		case apierrors.IsForbidden(err):
			why = fmt.Sprintf("the operator may not read Gateway %s/%s (%v); grant get on it, as the chart's "+
				"gateway-labels Role in %s does", gw.Namespace, gw.Name, err, gw.Namespace)
		default:
			// The class, which is stable from pass to pass where a transport
			// error's text is not, so a failure that persists writes status
			// once; the text goes to the log, on every pass, at info (design
			// 03 A90, §9 D9's (S1) and (L1′)).
			why = fmt.Sprintf("Gateway %s/%s could not be read (%s)", gw.Namespace, gw.Name, readErrorClass(err))
			log.FromContext(ctx).Info("the assayd Gateway could not be read; status names the error's class",
				"gateway", gw.Namespace+"/"+gw.Name, "error", err.Error())
		}
		out.unreadable = why + ", so its listeners, labels and allowedListeners are unknown"
	} else {
		out.listeners = admitsListenerSets(&g)
	}
	items, err := r.listPolicies(ctx, gw.Namespace, "a Gateway-level auth policy", false)
	if err != nil {
		// By class, as the Gateway get's default branch, with the text logged
		// (design 03 A90). A Forbidden list is named "(Forbidden)" too: its
		// identity and verb reach the log and no message.
		log.FromContext(ctx).Info("the AgentgatewayPolicies in the assayd Gateway's namespace could not be "+
			"listed; status names the error's class", "namespace", gw.Namespace, "error", err.Error())
		out.unreadable = joinCauses(out.unreadable, fmt.Sprintf("the AgentgatewayPolicies in %s could not be "+
			"listed (%s), so none on the Gateway can be ruled out", gw.Namespace, readErrorClass(err)))
		out.unlisted, out.listErr = true, err
		return out
	}
	var capture map[string]bool
	if known {
		capture = capturingListeners(&g, host)
	}
	for i := range items {
		p := &items[i]
		counts, widens, hasClassified, unclassified, classifiedWidening := classifyPolicy(p)
		if !counts || !targetsGateway(p, gw.Name, g.Labels, capture, known) {
			continue
		}
		key := p.GetNamespace() + "/" + p.GetName()
		out.policies = append(out.policies, key)
		if widens {
			out.widening = append(out.widening, key)
		}
		// Three maps for different message purposes:
		// - unclassifiedOnly: policies that count ONLY due to unclassified fields
		//   (no classified counting field set). The COUNTING message says probe
		//   attribution CANNOT BE ESTABLISHED.
		// - unclassifiedWidening: policies that WIDEN due to unclassified fields
		//   (even if they have classified counting fields like authentication).
		//   The WIDENING message must be hedged.
		// - classifiedWidening: policies with classified widening fields (Override,
		//   classifiedCountingFields, PreRouting). Used to preserve the known cause
		//   in the widening message even when unclassified fields are also set.
		if len(unclassified) > 0 {
			if !hasClassified {
				if out.unclassifiedOnly == nil {
					out.unclassifiedOnly = make(map[string][]string)
				}
				out.unclassifiedOnly[key] = unclassified
			}
			// Always track for widening if the policy widens due to unclassified.
			if widens {
				if out.unclassifiedWidening == nil {
					out.unclassifiedWidening = make(map[string][]string)
				}
				out.unclassifiedWidening[key] = unclassified
			}
		}
		// Track classified widening fields.
		if len(classifiedWidening) > 0 && widens {
			if out.classifiedWidening == nil {
				out.classifiedWidening = make(map[string][]string)
			}
			out.classifiedWidening[key] = classifiedWidening
		}
	}
	sort.Strings(out.policies)
	sort.Strings(out.widening)
	return out
}

func joinCauses(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; and " + b
}

// admitsListenerSets is the Gateway's spec.allowedListeners.namespaces.from
// when it admits ListenerSets, or "". Absent at any level, `{}`, which the
// API server defaults to `from: None`, and `None` admit none. `Same`, `All`
// and every `Selector`, whatever it matches, admit.
func admitsListenerSets(g *gatewayv1.Gateway) string {
	al := g.Spec.AllowedListeners
	if al == nil || al.Namespaces == nil || al.Namespaces.From == nil ||
		*al.Namespaces.From == gatewayv1.NamespacesFromNone {
		return ""
	}
	return string(*al.Namespaces.From)
}

// classifyPolicy says whether a policy counts under A75, and whether it could
// widen or bypass a served route's authentication (W1). It counts when any
// field in any section of its spec is not harmless, or when it sets
// strategy.inheritance: Override, whatever else it sets. It widens unless
// every counting field it sets is in authenticationFields, its traffic.phase
// is unset or PostRouting, and it does not set Override.
//
// hasClassifiedCounting is true if any classified counting field (authentication
// or classifiedCountingFields or Override) is set. Used to determine if the
// policy counts for a known reason.
//
// unclassifiedFields returns ALL fields that are not in design 03's field table.
// The caller uses these for two purposes:
//   - unclassifiedOnly: if !hasClassifiedCounting (the policy counts ONLY due to
//     unclassified fields), the COUNTING message says probe attribution CANNOT BE
//     ESTABLISHED.
//   - unclassifiedWidening: if the policy widens and has unclassified fields, the
//     WIDENING message must be hedged (even if it has classified counting fields
//     like authentication that don't widen).
//
// classifiedWideningFields returns classified fields that widen (from
// classifiedCountingFields, Override, or PreRouting when authentication is set).
// PreRouting is recorded only when authentication fields are set, because
// per design 03 A75, phase changes WHEN a policy runs; it widens only when
// authentication runs at PreRouting (before route match). Used to preserve the
// known cause in the widening message when unclassified fields are also set.
func classifyPolicy(p *unstructured.Unstructured) (counts, widens, hasClassifiedCounting bool, unclassifiedFields, classifiedWideningFields []string) {
	spec, _, _ := unstructured.NestedMap(p.Object, "spec")
	preRouting := false
	hasAuth := false // whether any authenticationFields are set
	for section, v := range spec {
		if section == "targetRefs" || section == "targetSelectors" {
			continue
		}
		fields, ok := v.(map[string]any)
		if !ok {
			counts, widens = true, true
			hasClassifiedCounting = true
			continue
		}
		for f, fv := range fields {
			key := section + "." + f
			switch {
			case key == "strategy.inheritance":
				if s, _ := fv.(string); s != "Default" && s != "" {
					counts, widens = true, true
					hasClassifiedCounting = true
					classifiedWideningFields = append(classifiedWideningFields, "Override")
				}
			case key == "traffic.phase":
				if s, _ := fv.(string); s != "PostRouting" && s != "" {
					preRouting = true
				}
			case harmlessPolicyFields[key]:
				// Harmless: does not count.
			case authenticationFields[key]:
				// Authentication: counts but does not widen, and is classified.
				counts = true
				hasClassifiedCounting = true
				hasAuth = true
			case classifiedCountingFields[key]:
				// Classified as counting and widening in design 03's table.
				counts = true
				widens = true
				hasClassifiedCounting = true
				classifiedWideningFields = append(classifiedWideningFields, key)
			default:
				// Not in any table: unclassified. Counts and widens conservatively.
				counts = true
				widens = true
				unclassifiedFields = append(unclassifiedFields, key)
			}
		}
	}
	if counts && preRouting {
		widens = true
		// PreRouting is a classified widening cause ONLY when authentication is set.
		// Per design 03 A75, phase changes WHEN a policy runs; it widens only when
		// authentication runs at PreRouting (before route match) instead of
		// PostRouting (after). PreRouting + unclassified-only doesn't claim
		// PreRouting as a known cause.
		if hasAuth {
			classifiedWideningFields = append(classifiedWideningFields, "PreRouting")
		}
	}
	// Sort for deterministic output.
	sort.Strings(unclassifiedFields)
	sort.Strings(classifiedWideningFields)
	return counts, widens, hasClassifiedCounting, unclassifiedFields, classifiedWideningFields
}

// capturingListeners are the names of the Gateway's listeners that can take
// the Agent's traffic: the serving listener, and any other on its port whose
// hostname is unset or matches host. A policy scoped by sectionName to one of
// them counts; one scoped to another, `tools` for one, does not.
func capturingListeners(g *gatewayv1.Gateway, host string) map[string]bool {
	out := map[string]bool{GatewayListenerName: true}
	var port gatewayv1.PortNumber
	for _, l := range g.Spec.Listeners {
		if string(l.Name) == GatewayListenerName {
			port = l.Port
		}
	}
	for _, l := range g.Spec.Listeners {
		if port != 0 && l.Port == port && (l.Hostname == nil || hostMatches(string(*l.Hostname), host)) {
			out[string(l.Name)] = true
		}
	}
	return out
}

// hostMatches is Gateway API's listener hostname match: exact, or a `*.`
// wildcard matching one or more leading labels.
func hostMatches(pattern, host string) bool {
	if pattern == "" || pattern == host {
		return true
	}
	if suffix, ok := strings.CutPrefix(pattern, "*"); ok {
		return strings.HasSuffix(host, suffix) && len(host) > len(suffix)
	}
	return false
}

// targetsGateway reports whether a policy in the Gateway's namespace targets
// the assayd Gateway on a listener that can take the Agent's traffic: a
// targetRefs entry naming it, or a targetSelectors entry of kind Gateway
// matching its labels, each with no sectionName or one in capture. When the
// Gateway could not be read (known false), its labels and listeners are
// unknown, so every sectionName captures and every Gateway selector matches.
func targetsGateway(p *unstructured.Unstructured, gwName string, gwLabels map[string]string,
	capture map[string]bool, known bool) bool {
	on := func(m map[string]any) bool {
		section, _ := m["sectionName"].(string)
		return section == "" || !known || capture[section]
	}
	refs, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
	for _, x := range refs {
		m, _ := x.(map[string]any)
		if name, _ := m["name"].(string); isGatewayRef(m) && name == gwName && on(m) {
			return true
		}
	}
	sels, _, _ := unstructured.NestedSlice(p.Object, "spec", "targetSelectors")
	for _, x := range sels {
		m, _ := x.(map[string]any)
		want, _ := m["matchLabels"].(map[string]any)
		if isGatewayRef(m) && on(m) && (!known || labelsMatch(want, gwLabels)) {
			return true
		}
	}
	return false
}

// isGatewayRef reports whether a target entry names a Gateway API Gateway.
// An empty group counts too, as isHTTPRouteRef reads it, toward holding.
func isGatewayRef(m map[string]any) bool {
	kind, _ := m["kind"].(string)
	group, _ := m["group"].(string)
	return kind == "Gateway" && (group == gatewayv1.GroupName || group == "")
}

func labelsMatch(want map[string]any, have map[string]string) bool {
	for k, v := range want {
		if s, _ := v.(string); have[k] != s {
			return false
		}
	}
	return true
}
