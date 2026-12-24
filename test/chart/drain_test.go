// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"strings"
	"testing"
)

// operator.drainDeadline reaches the binary as --drain-deadline, with design 02
// §3.7's default of 5 minutes. A value that stopped reaching the operator would
// leave every install on whatever the binary defaults to, and the e2e's short
// deadline would silently become 5 minutes.
func TestTheDrainDeadlineReachesTheOperator(t *testing.T) {
	if args := operatorArgs(t); !contains(args, "--drain-deadline=5m") {
		t.Errorf("the default install does not pass --drain-deadline=5m: %v", args)
	}
	if args := operatorArgs(t, "--set", "operator.drainDeadline=60s"); !contains(args, "--drain-deadline=60s") {
		t.Errorf("operator.drainDeadline=60s does not reach the operator: %v", args)
	}
	// 0 turns the wait off; a template that defaulted it would make it 5m.
	if args := operatorArgs(t, "--set", "operator.drainDeadline=0"); !contains(args, "--drain-deadline=0") {
		t.Errorf("operator.drainDeadline=0 does not reach the operator as 0: %v", args)
	}
	// Values reused from a chart before 0.8 have no drainDeadline. The flag is
	// left out, so the operator's own default applies, rather than rendered
	// empty, which the operator refuses to start on.
	for _, a := range operatorArgs(t, "--set", "operator.drainDeadline=null") {
		if strings.HasPrefix(a, "--drain-deadline") {
			t.Errorf("an absent operator.drainDeadline renders %q; it must leave the flag out", a)
		}
	}
}
