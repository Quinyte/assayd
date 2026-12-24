// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// Design 02 §3.7 step 2 (A88): a prepared route confirms withdrawal only when
// the agentgateway controller's own entry for the declared Gateway reports
// Accepted AND ResolvedRefs, both with status True, at the route's current
// generation. Every other answer leaves the workload in place.
//
// Mutations, each of which this table must fail: accept any controllerName;
// count Unknown as holding (routeReport's reading); ignore the generation;
// confirm on Accepted alone.
func TestWithdrawalConfirmsOnlyOnTheControllersOwnTrueReport(t *testing.T) {
	gw := GatewayConfig{Name: "assayd", Namespace: "assayd-gateway"}
	cond := func(t string, s metav1.ConditionStatus, gen int64) metav1.Condition {
		return metav1.Condition{Type: t, Status: s, ObservedGeneration: gen, Reason: "R"}
	}
	entry := func(ctrlName, gwName string, conds ...metav1.Condition) gatewayv1.RouteParentStatus {
		ns := gatewayv1.Namespace("assayd-gateway")
		return gatewayv1.RouteParentStatus{
			ParentRef:      gatewayv1.ParentReference{Name: gatewayv1.ObjectName(gwName), Namespace: &ns},
			ControllerName: gatewayv1.GatewayController(ctrlName),
			Conditions:     conds,
		}
	}
	route := func(parents ...gatewayv1.RouteParentStatus) *gatewayv1.HTTPRoute {
		return &gatewayv1.HTTPRoute{
			ObjectMeta: metav1.ObjectMeta{Name: "a-serving", Namespace: "assayd-run-x", Generation: 4},
			Status:     gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: parents}},
		}
	}
	ours := AgentgatewayControllerName
	for _, c := range []struct {
		name      string
		rt        *gatewayv1.HTTPRoute
		confirmed bool
		says      string
	}{
		{"both True at the generation", route(entry(ours, "assayd",
			cond("Accepted", metav1.ConditionTrue, 4), cond("ResolvedRefs", metav1.ConditionTrue, 4))), true, ""},
		{"no status at all", route(), false, "has not reported"},
		{"another controller's True", route(entry("example.com/other", "assayd",
			cond("Accepted", metav1.ConditionTrue, 4), cond("ResolvedRefs", metav1.ConditionTrue, 4))), false, "has not reported"},
		{"another Gateway's True", route(entry(ours, "elsewhere",
			cond("Accepted", metav1.ConditionTrue, 4), cond("ResolvedRefs", metav1.ConditionTrue, 4))), false, "has not reported"},
		{"Unknown", route(entry(ours, "assayd",
			cond("Accepted", metav1.ConditionUnknown, 4), cond("ResolvedRefs", metav1.ConditionTrue, 4))), false, "has not reported"},
		{"an older generation", route(entry(ours, "assayd",
			cond("Accepted", metav1.ConditionTrue, 3), cond("ResolvedRefs", metav1.ConditionTrue, 3))), false, "has not reported"},
		{"Accepted alone", route(entry(ours, "assayd",
			cond("Accepted", metav1.ConditionTrue, 4))), false, "has not reported"},
		{"Accepted=False is a stall", route(entry(ours, "assayd",
			cond("Accepted", metav1.ConditionFalse, 4), cond("ResolvedRefs", metav1.ConditionTrue, 4))), false, "Accepted=False"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := withdrawalReport(c.rt, gw)
			if w.confirmed != c.confirmed {
				t.Fatalf("confirmed = %v, want %v (%s)", w.confirmed, c.confirmed, w.waiting)
			}
			if !c.confirmed && !strings.Contains(w.waiting, c.says) {
				t.Fatalf("waiting = %q, want it to contain %q", w.waiting, c.says)
			}
		})
	}
}

// The flag's bounds (design 02 §3.7): a Go duration from 0 to 1h.
func TestTheDrainDeadlineIsBoundedFromZeroToAnHour(t *testing.T) {
	for _, ok := range []time.Duration{0, time.Second, DefaultDrainDeadline, time.Hour} {
		if err := ValidateDrainDeadline(ok); err != nil {
			t.Errorf("ValidateDrainDeadline(%s) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []time.Duration{-time.Second, time.Hour + time.Second} {
		if err := ValidateDrainDeadline(bad); err == nil {
			t.Errorf("ValidateDrainDeadline(%s) = nil, want a refusal", bad)
		}
	}
}

// The pod template's grace is the deadline plus 30 seconds, rounded up, so the
// kubelet never ends a Pod before the operator's deadline.
func TestThePodGraceIsTheDeadlinePlusThirtySeconds(t *testing.T) {
	for in, want := range map[time.Duration]int64{
		0:                       30,
		5 * time.Minute:         330,
		1500 * time.Millisecond: 32,
	} {
		if got := PodGraceSeconds(in); got != want {
			t.Errorf("PodGraceSeconds(%s) = %d, want %d", in, got, want)
		}
	}
}
