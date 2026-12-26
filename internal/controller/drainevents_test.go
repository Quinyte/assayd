// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	"k8s.io/apimachinery/pkg/types"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The memory of the Events sent for an Agent goes with that Agent alone,
// whatever comes after the UID in its key.
func TestForgetDrainEventsDropsEveryEventOfOneAgent(t *testing.T) {
	r := &AgentReconciler{}
	keys := map[string][]string{}
	for _, uid := range []string{"one", "two"} {
		a := &assaydv1alpha1.Agent{}
		a.UID = types.UID(uid)
		for _, reason := range []string{ReasonDrainDeadlineExceeded, ReasonToolNameCollision + "/ns/route"} {
			key := drainEventKey(a, reason)
			keys[uid] = append(keys[uid], key)
			r.drainEvents.Store(key, true)
		}
	}
	r.forgetDrainEvents("one")
	for uid, want := range map[string]bool{"one": false, "two": true} {
		for _, key := range keys[uid] {
			if _, kept := r.drainEvents.Load(key); kept != want {
				t.Errorf("%s: kept=%v, want %v", key, kept, want)
			}
		}
	}
}
