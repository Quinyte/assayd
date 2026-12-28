// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Design 35: an Agent has several tool bindings, each with its own host, route,
// policy and publication record. A binding is known by its hostPrefix, and the
// one without a hostPrefix by "".

// toolRecord returns the publication record of one binding, or nil. The record
// is the one in status, not a copy.
func toolRecord(status *assaydv1alpha1.AgentStatus, hostPrefix string) *assaydv1alpha1.ToolPolicyStatus {
	if hostPrefix == "" {
		return status.ToolPolicy
	}
	for i := range status.ToolPolicies {
		if status.ToolPolicies[i].HostPrefix == hostPrefix {
			return &status.ToolPolicies[i].ToolPolicyStatus
		}
	}
	return nil
}

// setToolRecord replaces the publication record of one binding, or removes it
// when record is nil. The list stays sorted, so that a pass which changes
// nothing writes nothing.
func setToolRecord(status *assaydv1alpha1.AgentStatus, hostPrefix string, record *assaydv1alpha1.ToolPolicyStatus) {
	if hostPrefix == "" {
		status.ToolPolicy = record
		return
	}
	others := make([]assaydv1alpha1.PrefixedToolPolicyStatus, 0, len(status.ToolPolicies)+1)
	for _, entry := range status.ToolPolicies {
		if entry.HostPrefix != hostPrefix {
			others = append(others, entry)
		}
	}
	if record != nil {
		others = append(others, assaydv1alpha1.PrefixedToolPolicyStatus{HostPrefix: hostPrefix, ToolPolicyStatus: *record})
		slices.SortFunc(others, func(a, b assaydv1alpha1.PrefixedToolPolicyStatus) int {
			return strings.Compare(a.HostPrefix, b.HostPrefix)
		})
	}
	if len(others) == 0 {
		others = nil
	}
	status.ToolPolicies = others
}

// toolRecordPrefixes names every binding that has a publication record, whether
// or not the spec still has the binding.
func toolRecordPrefixes(status *assaydv1alpha1.AgentStatus) []string {
	var prefixes []string
	if status.ToolPolicy != nil {
		prefixes = append(prefixes, "")
	}
	for _, entry := range status.ToolPolicies {
		prefixes = append(prefixes, entry.HostPrefix)
	}
	return prefixes
}

// toolBindingFor returns the binding with this hostPrefix, or nil.
func toolBindingFor(bindings []assaydv1alpha1.ToolBinding, hostPrefix string) *assaydv1alpha1.ToolBinding {
	for i := range bindings {
		if bindings[i].HostPrefix == hostPrefix {
			return &bindings[i]
		}
	}
	return nil
}

// sortedToolBindings returns the bindings in hostPrefix order, the one without
// a hostPrefix first. List order means nothing (it is not in the revision
// digest), so nothing that is written may depend on it.
func sortedToolBindings(bindings []assaydv1alpha1.ToolBinding) []assaydv1alpha1.ToolBinding {
	sorted := slices.Clone(bindings)
	slices.SortFunc(sorted, func(a, b assaydv1alpha1.ToolBinding) int {
		return strings.Compare(a.HostPrefix, b.HostPrefix)
	})
	return sorted
}

// toolBindingComplete reports whether a binding can be compiled at all. The CRD
// allows an incomplete one only when it is alone and has no hostPrefix.
func toolBindingComplete(binding *assaydv1alpha1.ToolBinding) bool {
	return binding.BackendRef != nil && len(binding.AllowedTools) > 0 && !binding.RequiresApproval
}

// usesToolGateway reports whether an Agent names a tool Backend or still has a
// publication record: whether a change at the gateway can matter to its tools.
func usesToolGateway(agent *assaydv1alpha1.Agent) bool {
	return len(toolRecordPrefixes(&agent.Status)) > 0 ||
		slices.ContainsFunc(agent.Spec.Tools, func(b assaydv1alpha1.ToolBinding) bool { return b.BackendRef != nil })
}

// toolPass is one reconcile pass over an Agent's tool bindings. Each binding is
// checked, withdrawn and published by itself and reports on its own, so that
// one which fails cannot leave another's old policy in place.
type toolPass struct {
	agent *assaydv1alpha1.Agent
	// reports holds each binding's own ToolPolicyApplied.
	reports map[string]*conditionSet
	// failed holds the bindings whose recorded publication could not be
	// checked. Nothing is published over one of those.
	failed map[string]bool
	// replaced holds those of them whose route's name someone else's object
	// holds, so that nothing is known about where the host leads.
	replaced map[string]bool
}

func newToolPass(agent *assaydv1alpha1.Agent) *toolPass {
	return &toolPass{agent: agent, reports: map[string]*conditionSet{}, failed: map[string]bool{}, replaced: map[string]bool{}}
}

func (p *toolPass) report(hostPrefix string) *conditionSet {
	if p.reports[hostPrefix] == nil {
		p.reports[hostPrefix] = newConditionSet(p.agent.Generation)
	}
	return p.reports[hostPrefix]
}

// revoke is Hook A for every binding with a publication record. It returns
// whether the pass must be repeated.
func (p *toolPass) revoke(ctx context.Context, r *AgentReconciler, status *assaydv1alpha1.AgentStatus, conds *conditionSet) (retry bool) {
	for _, hostPrefix := range toolRecordPrefixes(status) {
		report := p.report(hostPrefix)
		if err := r.revokeTool(ctx, p.agent, hostPrefix, status, report); err != nil {
			log.FromContext(ctx).Error(err, "cannot check or withdraw recorded tool publication", "hostPrefix", hostPrefix)
			reason, message := ReasonToolPolicyUnverifiable, "cannot check or withdraw the recorded tool publication; see operator logs"
			var replaced *toolRouteReplacedError
			if errors.As(err, &replaced) {
				p.replaced[hostPrefix] = true
				reason, message = replaced.reason, replaced.Error()
			}
			report.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason, message)
			p.failed[hostPrefix] = true
			retry = true
		}
	}
	if len(toolRecordPrefixes(status)) > 0 && (!r.Gateway.Enabled || p.agent.Spec.Runtime == nil) {
		// No enabled tool watch is required to finish an old publication.
		retry = true
	}
	p.summarize(status, conds)
	return retry
}

// publish is Hook B for every binding in the spec, and for every binding that
// Hook A has just reported on. gated is whether this pass enforces the Agent's
// gate, which is when its candidate gets the hosts that no serving revision
// uses (design 39). It returns whether the pass must be repeated.
func (p *toolPass) publish(ctx context.Context, r *AgentReconciler, runNS string, gated bool, status *assaydv1alpha1.AgentStatus, conds *conditionSet) (retry bool) {
	for _, hostPrefix := range p.hostPrefixes() {
		if p.failed[hostPrefix] {
			continue
		}
		report := p.report(hostPrefix)
		again, err := r.reconcileTool(ctx, p.agent, hostPrefix, runNS, gated, status, report)
		if err != nil {
			log.FromContext(ctx).Error(err, "cannot reconcile tool publication", "hostPrefix", hostPrefix)
			report.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyUnverifiable,
				"cannot reconcile the tool publication; see operator logs")
		}
		retry = retry || again || err != nil
	}
	p.summarize(status, conds)
	return retry
}

// hostPrefixes names every binding this pass is about: those in the spec, and
// those only a record named. The one without a hostPrefix is first.
func (p *toolPass) hostPrefixes() []string {
	var prefixes []string
	for i := range p.agent.Spec.Tools {
		prefixes = append(prefixes, p.agent.Spec.Tools[i].HostPrefix)
	}
	for hostPrefix := range p.reports {
		prefixes = append(prefixes, hostPrefix)
	}
	slices.Sort(prefixes)
	return slices.Compact(prefixes)
}

// summarize makes one ToolPolicyApplied out of the bindings' own reports.
//
// It is True only when every binding is, one whose withdrawal has not finished
// included. Otherwise the reason is the first failing binding's. A lone binding
// without a hostPrefix is reported in its own words. When nothing failed and a
// binding in the spec has no report, because the Agent changed under the pass,
// nothing is asserted and the last condition stands.
func (p *toolPass) summarize(status *assaydv1alpha1.AgentStatus, conds *conditionSet) {
	conds.unset(assaydv1alpha1.CondToolPolicyApplied)
	var failing, applied *metav1.Condition
	var states []string
	lone, missing := true, false
	for _, hostPrefix := range p.hostPrefixes() {
		label := "without hostPrefix"
		if hostPrefix != "" {
			label = "hostPrefix " + hostPrefix
		}
		cond, reported := p.report(hostPrefix).get(assaydv1alpha1.CondToolPolicyApplied)
		if !reported {
			if toolBindingFor(p.agent.Spec.Tools, hostPrefix) == nil {
				continue // withdrawn, and gone from the spec
			}
			missing = true
			cond.Message = "not checked in this pass"
		}
		lone = lone && hostPrefix == ""
		state := label + ": " + cond.Message
		if tp := toolRecord(status, hostPrefix); tp != nil && cond.Status != metav1.ConditionTrue && !p.replaced[hostPrefix] &&
			cond.Reason != ReasonToolAdmissionUnverifiable {
			// The record is written before its Backend is forwarded to and removed
			// after that ends, so the host reaches this one or none. That is not said of a route
			// that the pass did not check.
			state += " (its host reaches Backend " + tp.BackendName + " or nothing)"
		}
		states = append(states, state)
		switch {
		case cond.Status == metav1.ConditionTrue:
			applied = &cond
		case reported && failing == nil:
			failing = &cond
		}
	}
	verdict := failing
	if verdict == nil && !missing {
		verdict = applied
	}
	if verdict == nil {
		return
	}
	message := verdict.Message
	if !lone {
		message = strings.Join(states, " | ")
	}
	conds.set(assaydv1alpha1.CondToolPolicyApplied, verdict.Status, verdict.Reason, message)
}
