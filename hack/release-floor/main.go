// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-floor checks the Kubernetes floor of a trusted A3 consumer run.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Quinyte/assayd/internal/releaserow"
)

const (
	server      = "v1.32.11"
	nodeImage   = "kindest/node:v1.32.11@sha256:5fc52d52a7b9574015299724bd68f183702956aa4a2116ae75a63cb574b35af8"
	refusal     = "Error: INSTALLATION FAILED: chart requires kubeVersion: " + floor + " which is incompatible with Kubernetes " + server
	readTimeout = 30 * time.Second
	crdAPI      = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions"
	chartKinds  = "namespaces,deployments.apps,replicasets.apps,pods,serviceaccounts,configmaps,secrets," +
		"roles.rbac.authorization.k8s.io,rolebindings.rbac.authorization.k8s.io,poddisruptionbudgets.policy," +
		"clusterroles.rbac.authorization.k8s.io,clusterrolebindings.rbac.authorization.k8s.io," +
		"validatingadmissionpolicies.admissionregistration.k8s.io,validatingadmissionpolicybindings.admissionregistration.k8s.io"
	values = `gateway:
  enabled: true
  namespace: assayd-gateway
  servingUrl: http://assayd.assayd-gateway.svc.cluster.local:8080
  url: http://assayd.assayd-gateway.svc.cluster.local:8081
`
)

var (
	helmStorageName = regexp.MustCompile(`^sh\.helm\.release\.v1\.assayd\.v[1-9][0-9]*$`)
	errRetainRow    = errors.New("retaining private row directory")
)

type runner struct {
	env                         []string
	helm, kind, kubectl, docker string
	name, kubeconfig, workdir   string
	clusterCleanupUnproved      bool
	fixtureCleanupUnproved      bool
}

func localTool(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s must be a launcher executable on an absolute PATH", name)
	}
	return path, nil
}

func newRunner() (runner, error) {
	var r runner
	var err error
	r.helm, err = localTool("helm")
	if err != nil {
		return r, err
	}
	r.kind, err = localTool("kind")
	if err != nil {
		return r, err
	}
	r.kubectl, err = localTool("kubectl")
	if err != nil {
		return r, err
	}
	r.docker, err = localTool("docker")
	if err != nil {
		return r, err
	}
	host := os.Getenv("DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	if path, ok := strings.CutPrefix(host, "unix://"); !ok || !filepath.IsAbs(path) || strings.ContainsFunc(path, unicode.IsControl) {
		return r, fmt.Errorf("release floor requires a launcher-owned local Docker socket")
	}
	r.name = "a3-floor-" + strings.ToLower(rand.Text())
	r.workdir, err = os.MkdirTemp("", r.name+".")
	if err != nil {
		return r, fmt.Errorf("allocate private row directory: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(r.workdir)
	if err != nil || !filepath.IsAbs(canonical) || strings.Contains(canonical, ":") || strings.ContainsFunc(canonical, unicode.IsControl) {
		return r, fmt.Errorf("private row path is not suitable for a kind Docker bind mount")
	}
	r.workdir = canonical
	r.kubeconfig = filepath.Join(r.workdir, "kubeconfig")
	tools := filepath.Join(r.workdir, "bin")
	if err := os.Mkdir(tools, 0o700); err != nil {
		return r, err
	}
	if err := os.Symlink(r.docker, filepath.Join(tools, "docker")); err != nil {
		return r, err
	}
	// Resolve the tools before clearing the environment. kind can find Docker,
	// but none of the clients can discover an ambient registry credential helper.
	r.env = []string{"PATH=" + tools, "LC_ALL=C", "HOME=" + r.workdir, "KUBECONFIG=" + r.kubeconfig,
		"KUBECTL_KUBERC=false", "KIND_EXPERIMENTAL_PROVIDER=docker", "DOCKER_HOST=" + host,
		"DOCKER_CONFIG=" + filepath.Join(r.workdir, "docker"), "HELM_REGISTRY_CONFIG=" + filepath.Join(r.workdir, "registry.json"),
		"XDG_CONFIG_HOME=" + filepath.Join(r.workdir, "config"), "XDG_CACHE_HOME=" + filepath.Join(r.workdir, "cache"),
		"XDG_DATA_HOME=" + filepath.Join(r.workdir, "data")}
	return r, nil
}

func (r runner) command(ctx context.Context, timeout time.Duration, binary string, args ...string) ([]byte, error) {
	return r.commandWithInput(ctx, timeout, nil, binary, args...)
}

func (r runner) commandWithInput(ctx context.Context, timeout time.Duration, stdin io.Reader, binary string, args ...string) ([]byte, error) {
	cmd, ctx, cancel := r.toolCommand(ctx, timeout, stdin, binary, args...)
	defer cancel()
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

func (r runner) toolCommand(ctx context.Context, timeout time.Duration, stdin io.Reader, binary string, args ...string) (*exec.Cmd, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = r.env
	cmd.Stdin = stdin
	cmd.Dir = r.workdir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd, ctx, cancel
}

func (r runner) kube(ctx context.Context, args ...string) ([]byte, error) {
	return r.command(ctx, readTimeout, r.kubectl, append(r.kubeArgs("20s"), args...)...)
}

func (r runner) kubeArgs(requestTimeout string) []string {
	return []string{"--kubeconfig", r.kubeconfig, "--context", "kind-" + r.name, "--request-timeout=" + requestTimeout}
}

func (r runner) hasCluster(ctx context.Context) (bool, error) {
	out, err := r.command(ctx, readTimeout, r.kind, "get", "clusters")
	return slices.Contains(strings.Fields(string(out)), r.name), err
}

func (r runner) checkServer(ctx context.Context, server string) error {
	data, err := r.kube(ctx, "get", "--raw", "/version")
	if err != nil {
		return fmt.Errorf("read Kubernetes version: %w", err)
	}
	var version struct {
		GitVersion string `json:"gitVersion"`
	}
	if err := json.Unmarshal(data, &version); err != nil || version.GitVersion != server {
		return fmt.Errorf("expected Kubernetes %s, got %q", server, version.GitVersion)
	}
	if _, err := r.command(ctx, 100*time.Second, r.kubectl, append(r.kubeArgs("90s"),
		"wait", "--for=condition=Ready", "node", "--all", "--timeout=90s")...); err != nil {
		return fmt.Errorf("wait for Ready node: %w", err)
	}
	ready, err := r.kube(ctx, "get", "--raw", "/readyz")
	if err != nil {
		return fmt.Errorf("read API readiness: %w", err)
	}
	if string(bytes.TrimSpace(ready)) != "ok" {
		return fmt.Errorf("API readiness check did not report ok")
	}
	return nil
}

type objectList struct {
	Kind  string `json:"kind"`
	Items []struct {
		Kind     string `json:"kind"`
		Type     string `json:"type"`
		Metadata struct {
			Name      string            `json:"name"`
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
	} `json:"items"`
}

func (r runner) snapshot(ctx context.Context) (map[string]bool, error) {
	releases, err := r.command(ctx, readTimeout, r.helm, "--kube-context", "kind-"+r.name,
		"list", "--all-namespaces", "--all", "--filter", "^assayd$", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("read Helm releases: %w", err)
	}
	var list []struct{}
	if err := json.Unmarshal(releases, &list); err != nil || list == nil {
		return nil, fmt.Errorf("invalid Helm release list")
	}
	if len(list) != 0 {
		return nil, fmt.Errorf("assayd Helm release exists")
	}
	objects, err := r.kube(ctx, "get", chartKinds, "-A", "-o", "json")
	if err != nil {
		return nil, fmt.Errorf("read Kubernetes objects: %w", err)
	}
	var observed objectList
	if err := json.Unmarshal(objects, &observed); err != nil || observed.Kind != "List" || observed.Items == nil {
		return nil, fmt.Errorf("invalid Kubernetes object list")
	}
	defaultNS := false
	for _, item := range observed.Items {
		m := item.Metadata
		if m.Name == "" || item.Kind == "" {
			return nil, fmt.Errorf("invalid Kubernetes object list entry")
		}
		if item.Kind == "Namespace" && m.Name == "default" {
			defaultNS = true
		}
		// Helm 3.19.4's --all excludes unknown states, and a revision
		// lookup uses the storage key without checking labels.
		if item.Kind == "Secret" && item.Type == "helm.sh/release.v1" && helmStorageName.MatchString(m.Name) {
			return nil, fmt.Errorf("found assayd Helm storage Secret %s/%s", m.Namespace, m.Name)
		}
		if assaydName(m.Name) || assaydName(m.Namespace) || m.Labels["app.kubernetes.io/instance"] == "assayd" ||
			m.Labels["app.kubernetes.io/component"] == "agent-operator" {
			return nil, fmt.Errorf("found assayd %s %s", item.Kind, m.Name)
		}
	}
	if !defaultNS {
		return nil, fmt.Errorf("expected default release namespace in the Kubernetes object list")
	}
	crds, err := r.kube(ctx, "get", "--raw", crdAPI)
	if err != nil {
		return nil, fmt.Errorf("read live CRDs: %w", err)
	}
	var live objectList
	if err := json.Unmarshal(crds, &live); err != nil || live.Kind != "CustomResourceDefinitionList" || live.Items == nil {
		return nil, fmt.Errorf("invalid live CRD list")
	}
	names := make(map[string]bool)
	for _, entry := range live.Items {
		name := entry.Metadata.Name
		if len(validation.IsDNS1123Subdomain(name)) != 0 || names[name] {
			return nil, fmt.Errorf("invalid live CRD list entry: %q", name)
		}
		names[name] = true
	}
	return names, nil
}

func assaydName(name string) bool {
	return name == "assayd" || strings.HasPrefix(name, "assayd-")
}

func (r runner) installArgs(c consumer, argv []string, namespace, values string) ([]string, error) {
	valuesFile := filepath.Join(r.workdir, "values.yaml")
	if err := os.WriteFile(valuesFile, []byte(values), 0o600); err != nil {
		return nil, fmt.Errorf("write private install values: %w", err)
	}
	argv = slices.Clone(argv)
	for i, arg := range argv {
		switch arg {
		case "{CONTEXT}":
			argv[i] = "kind-" + r.name
		case "{RELEASE_NS}":
			argv[i] = namespace
		case "{VALUES_FILE}":
			argv[i] = valuesFile
		}
	}
	if err := c.checkArchive(); err != nil {
		return nil, err
	}
	return argv[1:], nil
}

func (r runner) installBelowFloor(ctx context.Context, c consumer, argv []string) error {
	args, err := r.installArgs(c, argv, "default", values)
	if err != nil {
		return err
	}
	stdout, err := r.command(ctx, 6*time.Minute, r.helm, args...)
	if err == nil {
		return fmt.Errorf("unexpected success from Helm install below the Kubernetes floor")
	}
	var exit *exec.ExitError
	// Do not accept a substring of a different failure, or print arbitrary
	// cluster-tool stderr. This is the complete pinned Helm 3.19.4 diagnostic.
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(stdout) != 0 || string(exit.Stderr) != refusal+"\n" {
		return fmt.Errorf("not the exact kubeVersion refusal from Helm install (%w)", err)
	}
	return nil
}

func runFloor(ctx context.Context, dir string, supervised bool) (evidence string, err error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	return withRunner(supervised, func(r *runner) (string, error) {
		return r.exerciseBelowFloor(ctx, c, argv)
	})
}

func withRunner(supervised bool, exercise func(*runner) (string, error)) (evidence string, err error) {
	r, err := newRunner()
	if r.workdir != "" {
		defer func() {
			if r.clusterCleanupUnproved {
				err = errors.Join(err, fmt.Errorf("docker daemon-side cleanup unproven; %w: %s", errRetainRow, r.workdir))
			}
			if r.fixtureCleanupUnproved {
				err = errors.Join(err, fmt.Errorf("MCP fixture disposal unproven; %w: %s", errRetainRow, r.workdir))
			}
			if errors.Is(err, errRetainRow) {
				return
			}
			// Once supervised, only the waiting launcher can release custody.
			// A forced death before acknowledgment must not lose the marker.
			if supervised {
				return
			}
			if cleanupErr := os.RemoveAll(r.workdir); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("remove private row directory: %w", cleanupErr))
			}
		}()
	}
	if err != nil {
		return "", err
	}
	return exercise(&r)
}

func (r runner) checkTools(ctx context.Context) error {
	helmVersion, err := r.command(ctx, readTimeout, r.helm, "version", "--template", "{{.Version}}")
	if err != nil {
		return fmt.Errorf("read Helm version: %w", err)
	}
	if string(helmVersion) != "v3.19.4" {
		return fmt.Errorf("expected Helm v3.19.4")
	}
	return r.checkKind(ctx)
}

func (r runner) checkKind(ctx context.Context) error {
	kindVersion, err := r.command(ctx, readTimeout, r.kind, "version")
	if err != nil {
		return fmt.Errorf("read kind version: %w", err)
	}
	if !strings.HasPrefix(string(kindVersion), "kind v0.31.0 ") {
		return fmt.Errorf("expected kind v0.31.0")
	}
	return nil
}

func (r *runner) exerciseBelowFloor(ctx context.Context, c consumer, argv []string) (string, error) {
	if err := r.checkTools(ctx); err != nil {
		return "", err
	}
	if err := c.checkArchive(); err != nil {
		return "", err
	}
	data, err := r.command(ctx, readTimeout, r.helm, "show", "crds", c.Archive)
	if err != nil {
		return "", fmt.Errorf("read bundled CRDs: %w", err)
	}
	bundled, err := bundledCRDs(data)
	if err != nil {
		return "", err
	}
	return r.withCluster(ctx, nodeImage, c.checkArchive, func(_ string) (string, error) {
		return r.belowFloorInstall(ctx, c, argv, bundled)
	})
}

func (r *runner) withCluster(ctx context.Context, image string, checkInput func() error, exercise func(nodeID string) (string, error)) (string, error) {
	return r.withClusterDisposal(ctx, image, checkInput, exercise, false)
}

func (r *runner) withClusterDisposal(ctx context.Context, image string, checkInput func() error, exercise func(nodeID string) (string, error), proveNodeIDs bool) (evidence string, err error) {
	exists, err := r.hasCluster(ctx)
	if err != nil {
		return "", fmt.Errorf("check fresh kind cluster name: %w", err)
	}
	if exists {
		return "", fmt.Errorf("kind cluster %s already exists", r.name)
	}
	config, err := r.writeKindConfig()
	if err != nil {
		return "", err
	}
	if err := checkInput(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Let kind finish within the hard deadline even on interruption. --retain
	// disables kind's by-name failed-create cleanup; only the runner may clean
	// up, and only after proving ownership of the entire labeled set.
	r.clusterCleanupUnproved = true
	createSettled, createSucceeded := false, false
	var observedIDs []string
	defer func() {
		cleanup := context.Background()
		cleanupIDs, cleanupErr := r.deleteOwnedCluster(cleanup)
		if proveNodeIDs {
			// Cancellation can prevent the first ownership read, and a label
			// disappearing cannot discharge an ID that either read verified.
			ids := append(observedIDs, cleanupIDs...)
			if createSucceeded && len(ids) == 0 {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("no verified node ID after successful kind create for %s", r.name))
			}
			cleanupErr = errors.Join(cleanupErr, r.proveKindNodesAbsent(cleanup, ids))
		}
		if createSettled && cleanupErr == nil {
			r.clusterCleanupUnproved = false
		}
		err = errors.Join(err, cleanupErr)
	}()
	if _, err := r.command(context.WithoutCancel(ctx), 8*time.Minute, r.kind, "create", "cluster", "--name", r.name,
		"--kubeconfig", r.kubeconfig, "--image", image, "--wait", "5m", "--config", config, "--retain"); err != nil {
		var exit *exec.ExitError
		// Killing or timing out the client does not settle an in-flight
		// Docker request, even if a subsequent list currently shows nothing.
		if !errors.As(err, &exit) || exit.ExitCode() < 0 {
			return "", fmt.Errorf("kind create did not report normal termination for %s: %w", r.name, err)
		}
		createSettled = true
		return "", fmt.Errorf("create kind cluster %s: %w", r.name, err)
	}
	createSettled, createSucceeded = true, true
	observedIDs, err = r.ownedNodes(ctx)
	if err != nil {
		return "", err
	}
	if len(observedIDs) != 1 {
		return "", fmt.Errorf("expected one owned kind control plane for %s, found %d", r.name, len(observedIDs))
	}
	if !privateFile(r.kubeconfig) {
		return "", fmt.Errorf("kind did not create a private kubeconfig for %s", r.name)
	}
	return exercise(observedIDs[0])
}

func (r runner) belowFloorInstall(ctx context.Context, c consumer, argv []string, bundled map[string]bool) (string, error) {
	if err := r.checkServer(ctx, server); err != nil {
		return "", err
	}
	before, err := r.snapshot(ctx)
	if err != nil {
		return "", fmt.Errorf("before install: %w", err)
	}
	for name := range before {
		if strings.HasSuffix(name, "."+assaydGroup) {
			return "", fmt.Errorf("pre-existing assayd CRD: %s", name)
		}
	}
	if err := r.installBelowFloor(ctx, c, argv); err != nil {
		return "", err
	}
	after, err := r.snapshot(ctx)
	if err != nil {
		return "", fmt.Errorf("after install: %w", err)
	}
	want := maps.Clone(before)
	maps.Copy(want, bundled)
	if !maps.Equal(after, want) {
		return "", fmt.Errorf("CRD inventory differs after refusal: before=%v bundled=%v after=%v",
			slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(bundled)), slices.Sorted(maps.Keys(after)))
	}
	return fmt.Sprintf("release floor: %s %s on %s\n%s\nrelease floor: no assayd release or scoped workload before or after; created CRDs: %s\nrelease floor: confirmed kind cluster %s absent after cleanup\n",
		c.Record.Tag, c.Record.ChartDigest, server, refusal, strings.Join(slices.Sorted(maps.Keys(bundled)), ", "), r.name), nil
}

func main() {
	rows := map[string]func(context.Context, string, bool) (string, error){
		"below-floor": runFloor, "floor-install": runFloorInstall, "floor-auth": runFloorAuth, "floor-eval": runFloorEval, "floor-backend": runFloorBackend,
		"floor-admission": runFloorAdmission,
	}
	fixture := len(os.Args) == 4 && os.Args[1] == "mcp-fixture"
	direct := len(os.Args) == 5 && os.Args[1] == "floor-mcp-direct"
	proxy := len(os.Args) == 5 && os.Args[1] == "floor-mcp"
	smoke := len(os.Args) == 5 && os.Args[1] == "floor-smoke"
	upgrade := len(os.Args) == 6 && os.Args[1] == "upgrade"
	if !fixture && !direct && !proxy && !smoke && !upgrade && (len(os.Args) != 3 || rows[os.Args[1]] == nil) {
		fmt.Fprintln(os.Stderr, "usage: release-floor {below-floor|floor-install|floor-auth|floor-eval|floor-backend|floor-admission} VERIFIED_DIR\n       release-floor mcp-fixture LAUNCHER_CHECKOUT BUILDKIT_SOCKET\n       release-floor {floor-mcp-direct|floor-mcp|floor-smoke} VERIFIED_DIR LAUNCHER_CHECKOUT BUILDKIT_SOCKET\n       release-floor upgrade VERIFIED_DIR BASELINE_VERIFIED_DIR LAUNCHER_CHECKOUT BUILDKIT_SOCKET")
		os.Exit(2)
	}
	acknowledge, err := releaserow.DisposalReceipt()
	if err != nil {
		fmt.Fprintf(os.Stderr, "release floor: %v\n", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var evidence string
	switch {
	case fixture:
		evidence, err = runMCPFixture(ctx, os.Args[2], os.Args[3], acknowledge != nil)
	case upgrade:
		evidence, err = runUpgrade(ctx, os.Args[2], os.Args[3], os.Args[4], os.Args[5], acknowledge != nil)
	case smoke:
		evidence, err = runFloorSmoke(ctx, os.Args[2], os.Args[3], os.Args[4], acknowledge != nil)
	case proxy:
		evidence, err = runFloorMCPProxy(ctx, os.Args[2], os.Args[3], os.Args[4], acknowledge != nil)
	case direct:
		evidence, err = runFloorMCPDirect(ctx, os.Args[2], os.Args[3], os.Args[4], acknowledge != nil)
	default:
		evidence, err = rows[os.Args[1]](ctx, os.Args[2], acknowledge != nil)
	}
	// A row with unproved daemon-side disposal must retain its private inputs.
	// withRunner attaches errRetainRow before the receipt can be acknowledged.
	if acknowledge != nil && !errors.Is(err, errRetainRow) {
		if proofErr := acknowledge(); proofErr != nil {
			err = errors.Join(err, fmt.Errorf("acknowledge row disposal: %w", proofErr))
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		// Get an EPIPE write error (and report it) instead of dying on stdout.
		signal.Ignore(syscall.SIGPIPE)
		if fixture {
			if _, writeErr := fmt.Fprint(os.Stdout, evidence); writeErr != nil {
				err = fmt.Errorf("write fixture evidence to stdout: %w", writeErr)
			}
		} else {
			err = writeVerdict(os.Stdout, evidence, os.Args[1])
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "release floor: %v\n", err)
		os.Exit(1)
	}
}

func writeVerdict(stdout io.Writer, evidence, row string) error {
	if _, err := fmt.Fprint(stdout, evidence); err != nil {
		return fmt.Errorf("write evidence to stdout: %w", err)
	}
	if _, err := fmt.Fprintln(stdout, "PASS a3:"+row); err != nil {
		return fmt.Errorf("write PASS verdict to stdout: %w", err)
	}
	return nil
}
