// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"testing"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// confirmWithdrawal runs the teardown pass that withdraws a deleted Agent's
// serving route (design 02 §3.7 step 1, A88), then writes what agentgateway
// writes once it has applied the withdrawal: Accepted and ResolvedRefs, True,
// at the route's new generation. envtest runs no gateway, so the test stands
// in for it. The caller's next pass confirms the withdrawal and goes on with
// teardown, as every teardown test written before A88 expected its first pass
// to.
func confirmWithdrawal(t *testing.T, r *controller.AgentReconciler, a *assaydv1alpha1.Agent) {
	t.Helper()
	reconcileOnce(t, r, a)
	if servingRoute(t, a.Namespace, a.Name) != nil {
		acceptRoute(t, a.Namespace, a.Name)
	}
}
