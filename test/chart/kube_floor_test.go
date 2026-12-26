// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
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

// The floor jobs must hand the floor to what they run: the e2e job passes
// FLOOR_K3S_IMAGE as K3S_IMAGE and FLOOR_K8S_MINOR as EXPECT_SERVER_MINOR to
// hack/e2e.sh, and the envtest job resolves its assets from FLOOR_K8S_MINOR.
// Without the handoff, the jobs would run k3d's or setup-envtest's defaults
// under a name that says 1.33.
func TestTheFloorJobsRunAtTheFloor(t *testing.T) {
	jobs, _ := readCI(t)
	assertE2EHandoff(t, jobs, "e2e-floor", map[string]string{
		"DISTRO":              "k3d",
		"K3S_IMAGE":           "${{ env.FLOOR_K3S_IMAGE }}",
		"EXPECT_SERVER_MINOR": "${{ env.FLOOR_K8S_MINOR }}",
	})
	assertInstallsKubectl(t, jobs, "e2e-floor", "FLOOR")

	env, ok := jobs["envtest-floor"]
	if !ok {
		t.Fatal("ci.yml has no envtest-floor job")
	}
	resolves := false
	for _, st := range env.Steps {
		if strings.Contains(st.Run, `use "${FLOOR_K8S_MINOR}.x" -p path`) &&
			strings.Contains(st.Run, `KUBEBUILDER_ASSETS="${assets}" go test ./test/envtest/...`) {
			resolves = true
		}
	}
	if !resolves {
		t.Error("envtest-floor does not run ./test/envtest/... on assets resolved from FLOOR_K8S_MINOR")
	}
}

// #384: the e2e also runs on the highest Kubernetes minor CI tests. The job's
// name, its k3s image, its kubectl and the compatibility page each say which
// minor that is, and here they must all say the same one. The server guard in
// hack/e2e.sh checks the running cluster against EXPECT_SERVER_MINOR.
func TestTheUpperE2EJobRunsTheMinorTheCompatibilityPageNames(t *testing.T) {
	jobs, env := readCI(t)
	minor := env["UPPER_K8S_MINOR"]
	if !regexp.MustCompile(`^1\.\d+$`).MatchString(minor) {
		t.Fatalf("ci.yml's UPPER_K8S_MINOR is %q, want a Kubernetes minor", minor)
	}
	q := regexp.QuoteMeta(minor)
	for name, form := range map[string]string{
		"UPPER_K3S_IMAGE":       `^rancher/k3s:v` + q + `\.\d+-k3s\d+@sha256:[0-9a-f]{64}$`,
		"UPPER_KUBECTL_VERSION": `^v` + q + `\.\d+$`,
		"UPPER_KUBECTL_SHA256":  `^[0-9a-f]{64}$`,
	} {
		if !regexp.MustCompile(form).MatchString(env[name]) {
			t.Errorf("ci.yml's %s is %q, which is not a pinned Kubernetes %s", name, env[name], minor)
		}
	}

	name := "e2e (k3d, Kubernetes " + minor + ")"
	if got := jobs["e2e-upper"].Name; got != name {
		t.Errorf("e2e-upper is named %q, want %q", got, name)
	}
	assertE2EHandoff(t, jobs, "e2e-upper", map[string]string{
		"DISTRO":              "k3d",
		"K3S_IMAGE":           "${{ env.UPPER_K3S_IMAGE }}",
		"EXPECT_SERVER_MINOR": "${{ env.UPPER_K8S_MINOR }}",
	})
	assertInstallsKubectl(t, jobs, "e2e-upper", "UPPER")

	page, err := os.ReadFile("../../docs/compatibility.md")
	if err != nil {
		t.Fatal(err)
	}
	row := regexp.MustCompile(`(?m)^\| Kubernetes \|.*$`).Find(page)
	if row == nil {
		t.Fatal("docs/compatibility.md has no Kubernetes row")
	}
	for _, want := range []string{"`" + name + "`", "**" + minor + ".x**"} {
		if !strings.Contains(string(row), want) {
			t.Errorf("docs/compatibility.md's Kubernetes row does not name %s", want)
		}
	}
}

type ciJob struct {
	Name  string `json:"name"`
	Steps []struct {
		Name string            `json:"name"`
		Run  string            `json:"run"`
		Env  map[string]string `json:"env"`
	} `json:"steps"`
}

func readCI(t *testing.T) (map[string]ciJob, map[string]string) {
	t.Helper()
	raw, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Env  map[string]string `json:"env"`
		Jobs map[string]ciJob  `json:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse ci.yml: %v", err)
	}
	return wf.Jobs, wf.Env
}

// assertE2EHandoff fails unless job has a step that runs `make e2e`, and every
// such step sets the environment in want.
func assertE2EHandoff(t *testing.T, jobs map[string]ciJob, job string, want map[string]string) {
	t.Helper()
	found := false
	for _, st := range jobs[job].Steps {
		if !regexp.MustCompile(`(?m)^\s*make e2e\b`).MatchString(st.Run) {
			continue
		}
		found = true
		for k, v := range want {
			if st.Env[k] != v {
				t.Errorf("%s's `make e2e` step sets %s=%q, want %q", job, k, st.Env[k], v)
			}
		}
	}
	if !found {
		t.Errorf("ci.yml has no %s job with a step that runs `make e2e`", job)
	}
}

// assertInstallsKubectl fails unless a step of job downloads the kubectl that
// ci.yml pins under prefix and checks it against that pin's checksum.
func assertInstallsKubectl(t *testing.T, jobs map[string]ciJob, job, prefix string) {
	t.Helper()
	for _, st := range jobs[job].Steps {
		if strings.Contains(st.Run, "https://dl.k8s.io/release/${"+prefix+"_KUBECTL_VERSION}/bin/") &&
			strings.Contains(st.Run, `echo "${`+prefix+`_KUBECTL_SHA256}  /tmp/kubectl" | sha256sum --check --strict`) {
			return
		}
	}
	t.Errorf("%s has no step that installs the kubectl pinned as %s_KUBECTL_VERSION and %s_KUBECTL_SHA256", job, prefix, prefix)
}
