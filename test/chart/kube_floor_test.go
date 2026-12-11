// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// ADR-0037: the chart's Kubernetes floor is 1.33, and CI's floor lanes run at
// that floor. Helm enforces the floor; this pins the declared floor to the
// version the lanes measure, so the floor cannot move without the lane moving
// with it, and the reverse.
func TestTheDeclaredKubernetesFloorIsTheOneCIMeasures(t *testing.T) {
	chart, err := os.ReadFile(chartPath + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^kubeVersion:\s*">=(\d+\.\d+)\.0-0"\s*$`).FindSubmatch(chart)
	if m == nil {
		t.Fatalf("Chart.yaml has no kubeVersion of the form \">=X.Y.0-0\"; this test reads the floor there")
	}
	floor := string(m[1])
	if floor != "1.33" {
		t.Errorf("Chart.yaml declares a Kubernetes floor of %s; ADR-0037 sets 1.33, and moving it needs a new ADR", floor)
	}

	ci, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	lane := regexp.MustCompile(`(?m)^\s+FLOOR_K8S_MINOR:\s*"(\d+\.\d+)"\s*$`).FindSubmatch(ci)
	if lane == nil {
		t.Fatalf("ci.yml sets no FLOOR_K8S_MINOR; the floor lanes read it")
	}
	if string(lane[1]) != floor {
		t.Errorf("ci.yml's floor lanes run Kubernetes %s, and Chart.yaml's floor is %s", lane[1], floor)
	}
	img := regexp.MustCompile(`(?m)^\s+FLOOR_K3S_IMAGE:\s*rancher/k3s:v(\d+\.\d+)\.\d+-k3s\d+@sha256:[0-9a-f]{64}\s*$`).FindSubmatch(ci)
	if img == nil {
		t.Fatalf("ci.yml's FLOOR_K3S_IMAGE is not a digest-pinned rancher/k3s image")
	}
	if string(img[1]) != floor {
		t.Errorf("ci.yml's FLOOR_K3S_IMAGE runs Kubernetes %s, and Chart.yaml's floor is %s", img[1], floor)
	}

	// Helm itself refuses the minor below the floor and admits the floor.
	if _, err := helmTemplate(t, "--kube-version", "1.32.99"); err == nil ||
		!strings.Contains(err.Error(), "kubeVersion") {
		t.Errorf("helm template on Kubernetes 1.32 was not refused for the chart's kubeVersion: %v", err)
	}
	if _, err := helmTemplate(t, "--kube-version", "1.33.0"); err != nil {
		t.Errorf("helm template on Kubernetes 1.33.0, the floor, was refused: %v", err)
	}
}
