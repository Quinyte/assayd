// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
)

const (
	mcpDockerfile    = "test/mcpserver/Dockerfile"
	mcpPlatform      = "linux/amd64"
	mcpBuildKit      = "v0.27.1"
	mcpBuildRevision = "5fbebf9d177edcc7af06c36c78728fdd357bf964"
	mcpBuildPackage  = "github.com/moby/buildkit"
	mcpImageRepo     = "localhost/assayd-a3-mcpserver"
	mcpRunLabel      = "dev.assayd.a3.fixture-run"
	mcpOutputLimit   = 64 << 10
	mcpArchiveLimit  = 32 << 20
	mcpBuildDeadline = 8 * time.Minute
	mcpLoadDeadline  = 2 * time.Minute
	mcpSnapshotter   = "overlayfs"
)

const mcpVisibilityTimeout = 10 * time.Second

var errMCPImageNotVisible = errors.New("imported MCP fixture not yet visible to CRI")

type mcpBuildInput struct {
	Path string `json:"path"`
	SHA  string `json:"sha256"`
}

// Exact reviewed checkout bytes, not pins obtained from the tag, builder or
// caller. Dockerfile changes (including the two base digests) need review too.
var mcpInputs = [...]mcpBuildInput{
	{"go.mod", "sha256:6858bb2096292c1e300dd67f211bc20e2450d3a26c0613c528de8c105ea8523d"},
	{"go.sum", "sha256:9e01cf8eb03d1299e67d15deace78a4254ec80aba591e1958765954ca6f90fe4"},
	{mcpDockerfile, "sha256:ea13992c111702996ca9d5124cd9dd2d00b65251fc08d68f166d431448b767b8"},
	{"test/mcpserver/main.go", "sha256:c1e44295f99baedd7d2b2f19d89eb10cfd89367b7fbf83e8b909c13b181355d0"},
}

func mcpDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func canonicalLocalPath(path string) bool {
	if !filepath.IsAbs(path) || strings.ContainsFunc(path, unicode.IsControl) {
		return false
	}
	physical, err := filepath.EvalSymlinks(path)
	return err == nil && physical == path
}

func mcpContext(checkout, dest, ref string) error {
	if !canonicalLocalPath(checkout) {
		return fmt.Errorf("expected a canonical launcher checkout path")
	}
	src, err := os.OpenRoot(checkout)
	if err != nil {
		return fmt.Errorf("open canonical launcher checkout: %w", err)
	}
	defer func() { _ = src.Close() }()
	for _, dir := range []string{"test", "test/mcpserver"} {
		if info, err := src.Lstat(dir); err != nil || !info.IsDir() {
			return fmt.Errorf("expected a regular launcher fixture directory: %s", dir)
		}
	}
	if err := os.Mkdir(dest, 0o700); err != nil {
		return fmt.Errorf("create private MCP build context: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dest, "test/mcpserver"), 0o700); err != nil {
		return fmt.Errorf("create private MCP fixture directory: %w", err)
	}
	for _, input := range mcpInputs {
		data, err := readMCPInput(src, input)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dest, input.Path), data, 0o600); err != nil {
			return fmt.Errorf("write private MCP build input: %w", err)
		}
	}
	data, err := json.Marshal(struct {
		Platform  string          `json:"platform"`
		Reference string          `json:"reference"`
		Inputs    []mcpBuildInput `json:"inputs"`
	}{mcpPlatform, ref, mcpInputs[:]})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(filepath.Dir(dest), "mcp-build-inputs.json"), data, 0o600)
}

func readMCPInput(src *os.Root, input mcpBuildInput) ([]byte, error) {
	const inputLimit = 1 << 20
	info, err := src.Lstat(input.Path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected a regular launcher fixture input %s", input.Path)
	}
	f, err := src.OpenFile(input.Path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open launcher fixture input %s: %w", input.Path, err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("launcher fixture input changed while opening %s", input.Path)
	}
	data, err := io.ReadAll(io.LimitReader(f, inputLimit+1))
	if err != nil || len(data) > inputLimit {
		return nil, fmt.Errorf("read launcher fixture input within size limit: %s", input.Path)
	}
	if mcpDigest(data) != input.SHA {
		return nil, fmt.Errorf("does not match reviewed fixture hash: %s", input.Path)
	}
	return data, nil
}

func localMCPSocket(path string) os.FileInfo {
	if !canonicalLocalPath(path) || strings.ContainsAny(path, "?#%") {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return nil
	}
	return info
}

func runMCPFixture(ctx context.Context, checkout, socket string, supervised bool) (string, error) {
	return runMCP(ctx, checkout, socket, supervised, nil)
}

func runMCP(ctx context.Context, checkout, socket string, supervised bool, install *mcpFloorInstall) (string, error) {
	buildSocket := localMCPSocket(socket)
	if buildSocket == nil {
		return "", fmt.Errorf("expected a canonical local BuildKit Unix socket")
	}
	dockerPath, ok := strings.CutPrefix(os.Getenv("DOCKER_HOST"), "unix://")
	dockerSocket := localMCPSocket(dockerPath)
	if !ok || dockerSocket == nil {
		return "", fmt.Errorf("MCP fixture requires an explicit launcher-owned Docker Unix socket")
	}
	if os.SameFile(dockerSocket, buildSocket) {
		return "", fmt.Errorf("MCP fixture requires distinct Docker and BuildKit sockets")
	}
	return withRunner(supervised, func(r *runner) (string, error) {
		buildContext := filepath.Join(r.workdir, "mcp-context")
		ref := mcpImageRepo + ":" + r.name
		if err := mcpContext(checkout, buildContext, ref); err != nil {
			return "", err
		}
		if install != nil {
			client := floorKubectl
			if install.upgrade != nil {
				client = upgradeServer
			}
			operator, err := r.preparePositiveInstall(ctx, client)
			if err != nil {
				return "", err
			}
			install.operator = operator
		} else if err := r.checkKind(ctx); err != nil {
			return "", err
		}
		buildctl, err := localTool("buildctl")
		if err != nil {
			return "", err
		}
		addr := "unix://" + socket
		if err := r.checkMCPBuilder(ctx, buildctl, addr); err != nil {
			return "", err
		}
		archive, err := r.buildMCPFixture(ctx, buildctl, addr, buildContext, ref)
		if err != nil {
			return "", err
		}
		identity, err := inspectMCPArchive(archive, ref, r.name)
		if err != nil {
			return "", err
		}
		return r.exerciseMCPImport(ctx, archive, ref, identity, install)
	})
}

func (r runner) checkMCPBuilder(ctx context.Context, buildctl, addr string) error {
	out, err := r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, r.docker, "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}")
	if err != nil {
		return fmt.Errorf("read MCP Docker server platform: %w", err)
	}
	if strings.TrimSpace(string(out)) != mcpPlatform {
		return fmt.Errorf("MCP fixture Docker server must be %s", mcpPlatform)
	}
	out, err = r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, buildctl, "--version")
	if err != nil {
		return fmt.Errorf("read buildctl version: %w", err)
	}
	version := strings.Fields(string(out))
	if len(version) != 4 || version[0] != "buildctl" || version[1] != mcpBuildPackage || version[2] != mcpBuildKit || version[3] != mcpBuildRevision {
		return fmt.Errorf("expected buildctl %s", mcpBuildKit)
	}
	out, err = r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, buildctl, "--addr", addr, "debug", "workers", "--format", "{{json .}}")
	if err != nil {
		return fmt.Errorf("read BuildKit workers: %w", err)
	}
	var workers []struct {
		ID              string            `json:"id"`
		Platforms       []mcpPlatformSpec `json:"platforms"`
		BuildkitVersion struct {
			Package  string `json:"package"`
			Version  string `json:"version"`
			Revision string `json:"revision"`
		} `json:"buildkitVersion"`
	}
	if err := json.Unmarshal(out, &workers); err != nil || len(workers) != 1 || workers[0].ID == "" ||
		len(workers[0].Platforms) == 0 || !workers[0].Platforms[0].amd64() ||
		workers[0].BuildkitVersion.Package != mcpBuildPackage || workers[0].BuildkitVersion.Version != mcpBuildKit ||
		workers[0].BuildkitVersion.Revision != mcpBuildRevision {
		return fmt.Errorf("expected one %s BuildKit %s worker", mcpPlatform, mcpBuildKit)
	}
	return nil
}

func (r *runner) buildMCPFixture(ctx context.Context, buildctl, addr, buildContext, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// An explicit Unix address and OCI stdout export do not provision a
	// builder, install a host image reference, or push. In particular there is
	// no Buildx default-driver or default-output fallback.
	out, buildErr := r.mcpCommand(ctx, mcpBuildDeadline, mcpArchiveLimit, nil, buildctl, "--addr", addr,
		"build", "--progress", "plain", "--no-cache", "--frontend", "dockerfile.v0",
		"--local", "context="+buildContext, "--local", "dockerfile="+buildContext,
		"--opt", "filename="+mcpDockerfile, "--opt", "platform="+mcpPlatform,
		"--opt", "label:"+mcpRunLabel+"="+r.name,
		"--output", "type=oci,tar=true,dest=-,name="+ref)
	if buildErr != nil {
		// The failed or interrupted client does not settle the daemon's solve.
		r.fixtureCleanupUnproved = true
		buildErr = fmt.Errorf("build MCP fixture: %w", buildErr)
	}
	saveErr := os.WriteFile(filepath.Join(r.workdir, "mcp-fixture.oci.tar"), out, 0o600)
	if saveErr != nil {
		saveErr = fmt.Errorf("save private MCP fixture archive: %w", saveErr)
	}
	return out, errors.Join(buildErr, saveErr)
}

func (r *runner) exerciseMCPImport(ctx context.Context, archive []byte, ref string, image mcpArchiveIdentity, install *mcpFloorInstall) (string, error) {
	var nodeID string
	archiveSHA := mcpDigest(archive)
	fullSmoke := install != nil && install.smoke != nil
	upgrading := install != nil && install.upgrade != nil
	nodeImage := floorImage
	if upgrading {
		nodeImage = upgradeNodeImage
	}
	exactDisposal := fullSmoke || upgrading
	evidence, err := r.withClusterDisposal(ctx, nodeImage, func() error {
		// The exact private export is retained on an unproved disposal. Import
		// streams the already validated bytes, not a later open of this file.
		if err := checkSavedMCPArchive(filepath.Join(r.workdir, "mcp-fixture.oci.tar"), archiveSHA); err != nil {
			return err
		}
		if install != nil {
			if err := install.consumer.checkArchive(); err != nil {
				return err
			}
			if upgrading {
				if err := install.upgrade.baseline.checkArchive(); err != nil {
					return err
				}
			}
		}
		return r.checkMCPNetwork(ctx)
	}, func(id string) (string, error) {
		var installed, authEval string
		var op floorSmokeOperator
		if upgrading {
			if _, err := r.kindAPITarget(ctx, id); err != nil {
				return "", err
			}
			if err := r.checkServer(ctx, upgradeServer); err != nil {
				return "", err
			}
		} else if install != nil {
			target, err := r.checkFloorCluster(ctx, id)
			if err != nil {
				return "", err
			}
			var writer string
			if install.proxy != nil {
				writer, err = r.readBackendWriter(ctx)
				if err != nil {
					return "", err
				}
			}
			receipt, err := r.installVerifiedOperator(ctx, install.consumer, install.path, install.argv, install.operator, writer, fullSmoke)
			if err != nil {
				return "", err
			}
			if fullSmoke {
				op, err = install.smokeOperator(*r, target, receipt)
				if err != nil {
					return "", err
				}
				defer op.api.Close()
				authEval, err = install.smokeAuthEval(ctx, *r, op)
				if err != nil {
					return "", err
				}
				// The tracked receipt includes private per-container metadata.
				installed = fmt.Sprintf("release floor: installed %s %s on %s; Gateway rolled out; verified original operator container\n",
					install.consumer.Record.Tag, install.consumer.Record.ChartDigest, floorServer)
			} else {
				installed = floorInstallEvidence(install.consumer, receipt)
			}
		}
		nodeID = id
		if err := os.WriteFile(filepath.Join(r.workdir, "mcp-node-id"), []byte(id+"\n"), 0o600); err != nil {
			return "", fmt.Errorf("record MCP fixture node ID: %w", err)
		}
		if err := r.importMCPFixture(ctx, id, ref, image, archive); err != nil {
			return "", err
		}
		if upgrading {
			return install.exerciseUpgrade(ctx, *r, id, ref, image.config)
		}
		var direct string
		if install != nil {
			var afterDirect func(func(context.Context) error) (string, error)
			if install.proxy != nil {
				afterDirect = func(checkFixture func(context.Context) error) (string, error) {
					if fullSmoke {
						if err := op.check(ctx); err != nil {
							return "", err
						}
					}
					return r.exerciseMCPProxy(ctx, install.path, id, *install.proxy, fullSmoke, checkFixture)
				}
			}
			var err error
			direct, err = r.exerciseMCPDirect(ctx, install.path.GatewayValues.Namespace, ref, image.config, afterDirect)
			if err != nil {
				return "", err
			}
		}
		var admission string
		if fullSmoke {
			var err error
			admission, err = op.admission(ctx)
			if err != nil {
				return "", err
			}
		}
		var report strings.Builder
		report.WriteString(installed)
		report.WriteString(authEval)
		fmt.Fprintf(&report, "release floor: MCP fixture import observed; owned node disposed: %s %s %s\n", mcpPlatform, ref, id)
		fmt.Fprintf(&report, "release floor: archive=%s manifest=%s config=%s\n", archiveSHA, image.manifest, image.config)
		for _, input := range mcpInputs {
			fmt.Fprintf(&report, "release floor: %s=%s\n", input.Path, input.SHA)
		}
		report.WriteString(direct)
		report.WriteString(admission)
		return report.String(), nil
	}, exactDisposal)
	if !exactDisposal && nodeID != "" {
		// An empty cluster-label query alone cannot attest absence of the
		// exact container that received (or may still be importing) the tar.
		out, probeErr := r.mcpCommand(context.Background(), readTimeout, mcpOutputLimit, nil, r.docker,
			"container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "id="+nodeID)
		if probeErr != nil || len(bytes.TrimSpace(out)) != 0 {
			r.fixtureCleanupUnproved = true
			err = errors.Join(err, fmt.Errorf("verify absence of MCP fixture node %s", nodeID))
		}
	}
	if exactDisposal && err == nil {
		evidence += fmt.Sprintf("release floor: confirmed kind cluster %s and original node absent after cleanup\n", r.name)
	}
	return evidence, err
}

// kind v0.31.0 creates a missing default network and deletes duplicates.
// On the reserved daemon, admit only the case where it does neither.
func (r runner) checkMCPNetwork(ctx context.Context) error {
	out, err := r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, r.docker,
		"network", "ls", "--no-trunc", "--filter=name=^kind$", "--format={{.ID}}")
	if err != nil {
		return fmt.Errorf("read existing kind network: %w", err)
	}
	if !containerID.MatchString(strings.TrimSuffix(string(out), "\n")) {
		return fmt.Errorf("MCP fixture requires exactly one existing kind network")
	}
	return nil
}

func checkSavedMCPArchive(path, want string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open private MCP fixture archive: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("expected private MCP fixture archive")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, mcpArchiveLimit+1))
	if err != nil || n > mcpArchiveLimit || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != want {
		return fmt.Errorf("private MCP fixture archive changed")
	}
	return nil
}

func (r runner) importMCPFixture(ctx context.Context, id, ref string, image mcpArchiveIdentity, archive []byte) error {
	ctr := []string{"container", "exec", id, "ctr", "--namespace=k8s.io", "images"}
	out, err := r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, r.docker,
		append(slices.Clone(ctr), "ls", "--quiet", "name=="+ref)...)
	if err != nil {
		return fmt.Errorf("read MCP fixture reference baseline: %w", err)
	}
	if len(bytes.TrimSpace(out)) != 0 {
		return fmt.Errorf("MCP fixture reference already exists on owned node")
	}
	// kind's Docker provider imports by name; use its pinned ctr mechanism
	// with the checked immutable ID so a same-name replacement is not a target.
	if err := r.checkMCPNode(ctx, id); err != nil {
		return err
	}
	snapshotter, err := r.mcpNodeSnapshotter(ctx, id)
	if err != nil {
		return err
	}
	if _, err := r.mcpCommand(ctx, mcpLoadDeadline, mcpOutputLimit, bytes.NewReader(archive), r.docker,
		"container", "exec", "--interactive", id, "ctr", "--namespace=k8s.io", "images", "import",
		"--platform="+mcpPlatform, "--snapshotter="+snapshotter, "--base-name="+mcpImageRepo, "-"); err != nil {
		return fmt.Errorf("import MCP fixture: %w", err)
	}
	out, err = r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, r.docker, append(slices.Clone(ctr), "ls", "name=="+ref)...)
	if err != nil {
		return fmt.Errorf("read imported MCP fixture manifest: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 || !slices.Equal(strings.Fields(lines[0]), []string{"REF", "TYPE", "DIGEST", "SIZE", "PLATFORMS", "LABELS"}) {
		return fmt.Errorf("unexpected imported MCP fixture manifest identity")
	}
	fields := strings.Fields(lines[1])
	if len(fields) < 6 || fields[0] != ref || fields[1] != mcpOCIManifest || fields[2] != image.manifest {
		return fmt.Errorf("unexpected imported MCP fixture manifest identity")
	}
	if err := r.waitMCPImage(ctx, id, ref, image.config); err != nil {
		return err
	}
	return r.checkMCPNode(ctx, id)
}

func (r runner) mcpNodeSnapshotter(ctx context.Context, id string) (string, error) {
	out, err := r.mcpCommand(ctx, readTimeout, mcpOutputLimit, nil, r.docker,
		"container", "exec", id, "containerd", "config", "dump")
	if err != nil {
		return "", fmt.Errorf("read effective MCP fixture snapshotter: %w", err)
	}
	if !mcpOverlaySnapshotter(string(out)) {
		return "", fmt.Errorf("expected effective MCP fixture snapshotter overlayfs")
	}
	return mcpSnapshotter, nil
}

// Match kind v0.31.0's v2/v3 paths in containerd's generated dump, not arbitrary
// TOML files. The pinned encoder writes table headers and single-line values
// for these fields. A runtime override away from overlayfs is not admissible.
func mcpOverlaySnapshotter(dump string) bool {
	const (
		v2Plugin = "plugins.'io.containerd.grpc.v1.cri'"
		v2Images = v2Plugin + ".containerd"
		v3Images = "plugins.'io.containerd.cri.v1.images'"
		v3Run    = "plugins.'io.containerd.cri.v1.runtime'"
	)
	var section, version, found string
	for line := range strings.SplitSeq(dump, "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, `"""`) || strings.Contains(line, `'''`) {
			return false
		}
		if strings.HasPrefix(line, "[") {
			name, closed := strings.CutSuffix(line[1:], "]")
			if !closed || name == "" {
				return false
			}
			section = strings.ReplaceAll(name, `"`, `'`)
			continue
		}
		key, value, _ := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		// The dump encoder uses bare keys here; do not ignore alternate
		// spellings that would hide a conflicting value.
		switch key {
		case `'version'`, `"version"`, `'snapshotter'`, `"snapshotter"`:
			return false
		}
		if section == "" && key == "version" {
			if version != "" || (value != "2" && value != "3") {
				return false
			}
			version = value
		}
		if key != "snapshotter" {
			continue
		}
		overlay := value == "'"+mcpSnapshotter+"'" || value == `"`+mcpSnapshotter+`"`
		switch section {
		case v2Images, v3Images:
			if !overlay || found != "" {
				return false
			}
			found = section
		default:
			if (strings.HasPrefix(section, v2Images+".") || strings.HasPrefix(section, v3Images+".") || strings.HasPrefix(section, v3Run+".")) &&
				!overlay && value != "''" && value != `""` {
				return false
			}
		}
	}
	return (version == "2" && found == v2Images) || (version == "3" && found == v3Images)
}

func (r runner) waitMCPImage(ctx context.Context, id, ref, config string) error {
	window, cancel := context.WithTimeout(ctx, mcpVisibilityTimeout)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := r.readMCPImage(window, id, ref, config)
		if errors.Is(window.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("wait for imported MCP fixture CRI visibility: %w", window.Err())
		}
		if !errors.Is(err, errMCPImageNotVisible) {
			return err
		}
		select {
		case <-window.Done():
			return fmt.Errorf("wait for imported MCP fixture CRI visibility: %w", window.Err())
		case <-ticker.C:
		}
	}
}

func (r runner) readMCPImage(ctx context.Context, id, ref, config string) error {
	stderr := &mcpCapture{limit: mcpOutputLimit}
	out, err := r.mcpCommandOutput(ctx, readTimeout, mcpOutputLimit, nil, stderr, r.docker,
		"container", "exec", id, "crictl", "--config=/dev/null", "--image-endpoint=unix:///run/containerd/containerd.sock",
		"inspecti", "--output=json", "--quiet", ref)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 && mcpCRINotFound(stderr.buf.String(), ref) {
			return errMCPImageNotVisible
		}
		return fmt.Errorf("read imported MCP fixture CRI status: %w", err)
	}
	var observed struct {
		Status struct {
			ID   string   `json:"id"`
			Tags []string `json:"repoTags"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &observed); err != nil || observed.Status.ID != config || !slices.Contains(observed.Status.Tags, ref) {
		return fmt.Errorf("unexpected imported MCP fixture CRI identity")
	}
	return nil
}

// crictl v1.33.0 emits this single logrus record when ImageStatus succeeds
// with a nil image. RPC errors and messages for other refs are terminal.
func mcpCRINotFound(stderr, ref string) bool {
	tail, ok := strings.CutPrefix(stderr, `time="`)
	if !ok {
		return false
	}
	stamp, tail, ok := strings.Cut(tail, `" `)
	if !ok || tail != fmt.Sprintf("level=fatal msg=%q\n", fmt.Sprintf("no such image %q present", ref)) {
		return false
	}
	_, err := time.Parse(time.RFC3339, stamp)
	return err == nil
}

func (r runner) checkMCPNode(ctx context.Context, id string) error {
	ids, err := r.ownedNodes(ctx)
	if err != nil {
		return err
	}
	if len(ids) != 1 || ids[0] != id {
		return fmt.Errorf("MCP fixture node changed since ownership check")
	}
	return nil
}

func (r runner) mcpCommand(ctx context.Context, timeout time.Duration, limit int, stdin io.Reader, binary string, args ...string) ([]byte, error) {
	return r.mcpCommandOutput(ctx, timeout, limit, stdin, nil, binary, args...)
}

func (r runner) mcpCommandOutput(ctx context.Context, timeout time.Duration, limit int, stdin io.Reader, stderr *mcpCapture, binary string, args ...string) ([]byte, error) {
	cmd, ctx, cancel := r.toolCommand(ctx, timeout, stdin, binary, args...)
	defer cancel()
	out := &mcpCapture{limit: limit}
	cmd.Stdout = out
	if stderr != nil {
		cmd.Stderr = stderr // Inspect privately, never relay node stderr.
	}
	err := cmd.Run()
	if out.exceeded || (stderr != nil && stderr.exceeded) {
		err = fmt.Errorf("MCP fixture output exceeds %d bytes", limit)
	} else if ctx.Err() != nil {
		err = ctx.Err()
	}
	return out.buf.Bytes(), err
}

type mcpCapture struct {
	buf      bytes.Buffer // Do not promote ReadFrom: io.Copy would bypass Write.
	limit    int
	exceeded bool
}

func (c *mcpCapture) Write(data []byte) (int, error) {
	if remaining := c.limit - c.buf.Len(); len(data) > remaining {
		c.exceeded = true
		n, _ := c.buf.Write(data[:remaining])
		return n, fmt.Errorf("MCP fixture subprocess output exceeds limit")
	}
	return c.buf.Write(data)
}
