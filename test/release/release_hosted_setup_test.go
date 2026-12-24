// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hostedSocketDir(t *testing.T) string {
	t.Helper()
	// Go's per-test directory can exceed the sockaddr path limit.
	dir, err := os.MkdirTemp("/tmp", "a3-setup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func listenHostedSocket(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
}

func stubHostedRealpath(t *testing.T, dir string) {
	t.Helper()
	// Emulate the runner's /var/run alias inside scratch. Everything else
	// follows the filesystem fixture, including real socket/file checks.
	writeReleaseFixture(t, dir, "realpath", `#!/bin/bash
set -eu
[[ $# == 2 && $1 == -e ]] || exit 64
path=$2
if [[ $path == /var/run/docker.sock ]]; then path="$SOCKET_DIR/var-run/docker.sock"; fi
[[ -e $path ]] || exit 1
if [[ -d $path ]]; then
  (cd -P -- "$path" && pwd -P)
else
  parent=$(cd -P -- "${path%/*}" && pwd -P)
  printf '%s/%s\n' "$parent" "${path##*/}"
  [[ "$SCENARIO" != docker-lookup-fails ]]
fi
`)
}

func TestHostedDockerSetupBindsCanonicalSocket(t *testing.T) {
	job := loadWorkflow(t, verifierWorkflowPath).Jobs["exercise"]
	s, at := releaseStep(t, job, "bind the local Docker socket and report versions")
	_, kit := releaseStep(t, job, "install BuildKit")
	if s.If != "" || at >= kit {
		t.Fatal("all rows must bind Docker before any BuildKit setup")
	}
	for _, tc := range []struct{ name, calls string }{
		{"success", "docker-platform\ndocker-version\nkind-version\nkubectl-version\n"},
		{"missing", ""}, {"not-socket", ""}, {"server-unreachable", "docker-platform\n"},
		{"wrong-platform", "docker-platform\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, sockets := releaseFixture(t), hostedSocketDir(t)
			physical := filepath.Join(sockets, "run")
			if err := os.Mkdir(physical, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(physical, filepath.Join(sockets, "var-run")); err != nil {
				t.Fatal(err)
			}
			socket := filepath.Join(physical, "docker.sock")
			switch tc.name {
			case "missing":
			case "not-socket":
				writeReleaseFixture(t, physical, "docker.sock", "not a socket")
			default:
				listenHostedSocket(t, socket)
			}
			stubHostedRealpath(t, dir)
			const tools = `#!/bin/bash
set -eu
[[ $DOCKER_HOST == "unix://$SOCKET_DIR/run/docker.sock" ]] || exit 64
case "${0##*/} $*" in
  'docker version --format {{.Server.Os}}/{{.Server.Arch}}')
    echo docker-platform >> "$STUB_DIR/calls"
    case "$SCENARIO" in
      server-unreachable) echo linux/amd64; exit 1 ;;
      wrong-platform) echo linux/arm64 ;;
      *) echo linux/amd64 ;;
    esac ;;
  'docker version') echo docker-version >> "$STUB_DIR/calls" ;;
  'kind version') echo kind-version >> "$STUB_DIR/calls" ;;
  'kubectl version --client') echo kubectl-version >> "$STUB_DIR/calls" ;;
  *) exit 64 ;;
esac
`
			for _, tool := range []string{"docker", "kind", "kubectl"} {
				writeReleaseFixture(t, dir, tool, tools)
			}
			writeReleaseFixture(t, dir, "calls", "")
			writeReleaseFixture(t, dir, "env", "")
			out, err := runRecordScript(t, dir, s.Run, "SCENARIO="+tc.name, "SOCKET_DIR="+sockets,
				"DOCKER_HOST=tcp://ambient.invalid:2375", "GITHUB_ENV="+filepath.Join(dir, "env"))
			got := readReleaseFixture(t, dir, "env")
			if tc.name == "success" {
				if err != nil || got != "DOCKER_HOST=unix://"+socket+"\n" {
					t.Fatalf("Docker setup did not export its verified physical socket: %v, env=%q\n%s", err, got, out)
				}
			} else if err == nil || got != "" {
				t.Fatalf("Docker setup did not refuse before exporting a socket: %v, env=%q\n%s", err, got, out)
			}
			if calls := readReleaseFixture(t, dir, "calls"); calls != tc.calls {
				t.Errorf("Docker setup: got calls %q, want %q", calls, tc.calls)
			}
		})
	}
}

const hostedBuildKitTools = `#!/bin/bash
set -euo pipefail
trace() { printf '%s\n' "$1" >> "$STUB_DIR/calls"; }
case "${0##*/}" in
  mktemp)
    trace allocate
    [[ $# == 2 && $1 == -d && $2 == "$SOCKET_DIR/run/assayd-buildkit.XXXXXXXX" ]] || exit 64
    exec "$REAL_MKTEMP" "$@" ;;
  curl)
    [[ $# == 8 && "$*" == '-qfsSL --connect-timeout 10 --max-time 120 https://github.com/moby/buildkit/releases/download/v0.27.1/buildkit-v0.27.1.linux-amd64.tar.gz -o '* ]] || exit 64
    [[ $8 == "$SOCKET_DIR/run/assayd-buildkit."*/buildkit.tar.gz ]] || exit 64
    trace download
    printf fixture > "$8" ;;
  sha256sum)
    [[ "$*" == '--check --strict' ]] || exit 64
    read -r digest archive
    [[ "$digest" == 6061f46ecaca327332e848f2282b1e7d5a217c42bf5fe100fdf2645b8a020baa && $(<"$archive") == fixture ]] || exit 64
    trace checksum
    [[ "$SCENARIO" != bad-checksum ]] ;;
  tar)
    dir=$4
    [[ $# == 6 && $1 == -xzf && $2 == "$dir/buildkit.tar.gz" && $3 == -C && "$5 $6" == 'bin/buildctl bin/buildkitd' ]] || exit 64
    trace extract
    mkdir -- "$dir/bin"
    cp -- "$STUB_DIR/buildctl-fixture" "$dir/bin/buildctl"
    printf '#!/bin/sh\nexit 64\n' > "$dir/bin/buildkitd"
    chmod +x "$dir/bin/buildkitd" ;;
  sudo)
    dir=${7%/bin/buildkitd}
    socket="$dir/buildkitd.sock"
    [[ "$dir" == "$SOCKET_DIR/run/assayd-buildkit."* && -x "$dir/bin/buildkitd" && -x "$dir/bin/buildctl" ]] || exit 64
    [[ "$*" == "systemd-run --quiet --unit=assayd-release-buildkit --service-type=notify --property=TimeoutStartSec=30s --property=RuntimeMaxSec=160m $dir/bin/buildkitd --config /dev/null --root $dir/state --addr unix://$socket --group $(id -g) --containerd-worker=false --oci-worker=true --oci-worker-binary $STUB_DIR/runc --oci-worker-platform linux/amd64" ]] || exit 64
    trace start
    case "$SCENARIO" in
      service-failure) exit 1 ;;
      missing-socket) exit 0 ;;
      not-socket) : > "$socket" ;;
      symlink) ln -s "$SOCKET_DIR/worker.sock" "$socket" ;;
      docker-alias) ln "$SOCKET_DIR/docker.sock" "$socket" ;;
      *) mv -- "$SOCKET_DIR/worker.sock" "$socket" ;;
    esac ;;
  timeout)
    [[ $# == 6 && $1 == 10s && $2 == "$SOCKET_DIR/run/assayd-buildkit."*/bin/buildctl && -x $2 ]] || exit 64
    shift
    exec "$@" ;;
  *) exit 64 ;;
esac
`

func TestHostedBuildKitSetupExportsOnlyVerifiedSocket(t *testing.T) {
	job := loadWorkflow(t, verifierWorkflowPath).Jobs["exercise"]
	s, at := releaseStep(t, job, "install BuildKit")
	_, row := releaseStep(t, job, "exercise row")
	if at >= row {
		t.Fatal("required rows must not launch before BuildKit setup")
	}
	const started = "allocate\ndownload\nchecksum\nextract\nstart\n"
	for _, tc := range []struct{ name, calls string }{
		{"success", started + "buildctl-version\nworkers\n"}, {"missing-temp", ""},
		{"missing-docker", ""}, {"non-socket-docker", ""}, {"noncanonical-docker", ""},
		{"docker-non-unix", ""}, {"docker-lookup-fails", ""},
		{"bad-checksum", "allocate\ndownload\nchecksum\n"}, {"service-failure", started},
		{"missing-socket", started}, {"not-socket", started}, {"symlink", started}, {"docker-alias", started},
		{"worker-probe-fails", started + "buildctl-version\nworkers\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, sockets := releaseFixture(t), hostedSocketDir(t)
			runDir := filepath.Join(sockets, "run")
			if err := os.Mkdir(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(sockets, "run-alias")
			if err := os.Symlink(runDir, alias); err != nil {
				t.Fatal(err)
			}
			docker := filepath.Join(sockets, "docker.sock")
			listenHostedSocket(t, filepath.Join(sockets, "worker.sock"))
			switch tc.name {
			case "missing-docker":
			case "non-socket-docker":
				writeReleaseFixture(t, sockets, "docker.sock", "not a socket")
			default:
				listenHostedSocket(t, docker)
			}
			if tc.name == "noncanonical-docker" {
				docker = runDir + "/../docker.sock"
			}
			dockerHost := "unix://" + docker
			if tc.name == "docker-non-unix" {
				dockerHost = docker
			}
			if tc.name == "missing-temp" {
				alias = filepath.Join(sockets, "absent")
			}
			stubHostedRealpath(t, dir)
			for _, tool := range []string{"mktemp", "curl", "sha256sum", "tar", "sudo", "timeout"} {
				writeReleaseFixture(t, dir, tool, hostedBuildKitTools)
			}
			writeReleaseFixture(t, dir, "runc", "#!/bin/sh\nexit 64\n")
			writeReleaseFixture(t, dir, "buildctl-fixture", `#!/bin/bash
set -euo pipefail
socket=${0%/bin/buildctl}/buildkitd.sock
case "$*" in
  --version) echo buildctl-version >> "$STUB_DIR/calls" ;;
  "--addr unix://$socket debug workers")
    [[ -S "$socket" ]] || exit 64
    echo workers >> "$STUB_DIR/calls"
    [[ "$SCENARIO" != worker-probe-fails ]] ;;
  *) exit 64 ;;
esac
`)
			for _, file := range []string{"env", "path", "calls"} {
				writeReleaseFixture(t, dir, file, "")
			}
			out, err := runRecordScript(t, dir, s.Run, "SCENARIO="+tc.name, "SOCKET_DIR="+sockets, "RUNNER_TEMP="+alias,
				"REAL_MKTEMP=/usr/bin/mktemp", "DOCKER_HOST="+dockerHost,
				"GITHUB_ENV="+filepath.Join(dir, "env"), "GITHUB_PATH="+filepath.Join(dir, "path"))
			gotEnv, gotPath := readReleaseFixture(t, dir, "env"), readReleaseFixture(t, dir, "path")
			if tc.name == "success" {
				created, globErr := filepath.Glob(filepath.Join(runDir, "assayd-buildkit.*", "buildkitd.sock"))
				if err != nil || globErr != nil || len(created) != 1 {
					t.Fatalf("expected one provisioned worker socket: %v, %v, %v\n%s", err, globErr, created, out)
				}
				socket := created[0]
				if gotEnv != "ASSAYD_RELEASE_BUILDKIT_SOCKET="+socket+"\n" || gotPath != filepath.Join(filepath.Dir(socket), "bin")+"\n" {
					t.Fatalf("no canonical worker handoff: env=%q path=%q", gotEnv, gotPath)
				}
			} else if err == nil || gotEnv != "" || gotPath != "" {
				t.Fatalf("BuildKit setup did not refuse before exporting tools or a socket: %v, env=%q path=%q\n%s", err, gotEnv, gotPath, out)
			}
			if calls := readReleaseFixture(t, dir, "calls"); calls != tc.calls {
				t.Errorf("BuildKit setup: got calls %q, want %q (out %q)", calls, tc.calls, out)
			}
		})
	}
}

const hostedKindNetworkDocker = `#!/bin/bash
set -euo pipefail
trace() { printf '%s\n' "$1" >> "$STUB_DIR/calls"; }
if ! [[ ${BOUNDED_CALL:-} == 1 && -z ${DOCKER_CONTEXT+x} && "$1 $2" == "--host unix://$SOCKET_DIR/docker.sock" ]]; then
  trace unbound
  exit 64
fi
shift 2
case "$*" in
  'network ls --no-trunc --filter=name=^kind$ --format={{.ID}}')
    trace list
    if [[ -e "$STUB_DIR/created" ]]; then
      case "$SCENARIO" in
        lost-network) : ;;
        replaced-network) printf '%s\n' "$OTHER_ID" ;;
        duplicate-after-create) printf '%s\n%s\n' "$ID" "$OTHER_ID" ;;
        malformed-after-create) printf '%s\n\n' "$ID" ;;
        post-list-failed) printf '%s\n' "$ID"; exit 1 ;;
        *) printf '%s\n' "$ID" ;;
      esac
    elif [[ "$SCENARIO" == occupied-after-error && -e "$STUB_DIR/attempted" ]]; then
      printf '%s\n' "$OTHER_ID"
    else
      case "$SCENARIO" in
        pre-existing) printf '%s\n' "$ID" ;;
        duplicate) printf '%s\n%s\n' "$ID" "$OTHER_ID" ;;
        malformed-list) printf '\n' ;;
        list-failed) exit 1 ;;
      esac
    fi ;;
  'network inspect bridge --format={{ index .Options "com.docker.network.driver.mtu" }}')
    trace mtu
    case "$SCENARIO" in
      default-mtu) printf '\n' ;;
      bad-mtu) printf 'auto\n' ;;
      mtu-lookup-failed) printf '1500\n'; exit 1 ;;
      *) printf '1500\n' ;;
    esac ;;
  'network create '*)
    [[ "$3 $4 $5" == '-d=bridge -o com.docker.network.bridge.enable_ip_masquerade=true' ]] || exit 64
    if [[ ${6:-} != '--ipv4=true' ]]; then
      trace missing-explicit-ipv4
      exit 64
    fi
    shift 6
    mtu='1500'
    if [[ "$SCENARIO" == default-mtu ]]; then
      mtu=''
    else
      if [[ "$1 $2" != '-o com.docker.network.driver.mtu=1500' ]]; then
        trace invalid-mtu-option
        exit 64
      fi
      shift 2
    fi
    subnet=''
    if [[ "$1" == --ipv6 ]]; then
      [[ $# == 4 && $2 == --subnet ]] || exit 64
      subnet=$3
      shift 3
    fi
    [[ $# == 1 && $1 == kind ]] || exit 64
    trace "create $subnet"
    if [[ ! -e "$STUB_DIR/attempted" ]]; then
      : > "$STUB_DIR/attempted"
      case "$SCENARIO" in
        ipv6-unavailable|occupied-after-error|ipv4-error)
          printf 'Error response from daemon: Cannot read IPv6 setup for bridge\n' >&2; exit 1 ;;
        ipv6-nat-error)
          printf 'Error response from daemon: Failed to Setup IP tables: Unable to enable NAT rule:  (iptables failed: ip6tables\n' >&2; exit 1 ;;
        ipv6-policy-error)
          printf 'Error response from daemon: setting default policy to DROP in FORWARD chain failed:  (iptables failed: ip6tables\n' >&2; exit 1 ;;
        pool-overlap|noninitial-ipv6-error)
          printf 'Error response from daemon: Pool overlaps with other one on this address space\n' >&2; exit 1 ;;
        create-timeout)
          printf 'Error response from daemon: Cannot read IPv6 setup for bridge\n' >&2; exit 137 ;;
        unsupported-ipv4-flag)
          printf 'unknown flag: --ipv4\n' >&2; exit 1 ;;
        create-error-with-id)
          printf '%s\n' "$ID"; printf 'Error response from daemon: Cannot read IPv6 setup for bridge\n' >&2; exit 1 ;;
        unexpected-create-error) printf 'permission denied\n' >&2; exit 1 ;;
      esac
    fi
    case "$SCENARIO" in
      pool-exhausted)
        printf 'Error response from daemon: networks have overlapping IPv6 address pools\n' >&2; exit 1 ;;
      noninitial-ipv6-error)
        printf 'Error response from daemon: Cannot read IPv6 setup for bridge\n' >&2; exit 1 ;;
      ipv4-error)
        if [[ ! -e "$STUB_DIR/ipv4-failed" ]]; then
          : > "$STUB_DIR/ipv4-failed"
          printf 'Error response from daemon: Cannot read IPv6 setup for bridge\n' >&2; exit 1
        fi ;;
    esac
    : > "$STUB_DIR/created"
    printf '%s\n' "$subnet" > "$STUB_DIR/subnet"
    printf '%s\n' "$mtu" > "$STUB_DIR/mtu"
    case "$SCENARIO" in
      malformed-id) printf 'deadbeef\n' ;;
      malformed-create-output) printf '%s\n\n' "$ID" ;;
      *) printf '%s\n' "$ID" ;;
    esac ;;
  "network inspect $ID")
    trace inspect
    [[ -e "$STUB_DIR/created" ]] || exit 64
    subnet=$(<"$STUB_DIR/subnet")
    mtu=$(<"$STUB_DIR/mtu")
    ipv6=false
    [[ -z "$subnet" ]] || ipv6=true
    case "$SCENARIO" in
      wrong-name) name=not-kind ;;
      *) name=kind ;;
    esac
    id=$ID driver=bridge scope=local internal=false masquerade=true endpoints='{}'
    ipv4='"EnableIPv4":true,' ipv4Subnet=172.19.0.0/16
    case "$SCENARIO" in
      wrong-inspected-id) id=$OTHER_ID ;;
      wrong-driver) driver=overlay ;;
      wrong-scope) scope=swarm ;;
      internal-network) internal=true ;;
      wrong-masquerade) masquerade=false ;;
      attached-network) endpoints='{"existing":{}}' ;;
      malformed-endpoints) endpoints=false ;;
      wrong-mtu) mtu=9000 ;;
      wrong-subnet) subnet=fc00:1::/64 ;;
      wrong-ipv6) ipv6=false ;;
      ipv6-only) ipv4='"EnableIPv4":false,'; ipv4Subnet='' ;;
      ipv4-disabled) ipv4='"EnableIPv4":false,' ;;
      ipv4-absent) ipv4='' ;;
      ipv4-string) ipv4='"EnableIPv4":"true",' ;;
      ipv4-no-pool) ipv4Subnet='' ;;
      ipv4-mapped-pool) ipv4Subnet='::ffff:172.19.0.0/112' ;;
    esac
    # The explicit IPv6 pool is listed before the auto-allocated IPv4 pool.
    pools=()
    [[ -z "$subnet" ]] || pools+=("$(printf '{"Subnet":"%s"}' "$subnet")")
    [[ -z "$ipv4Subnet" ]] || pools+=("$(printf '{"Subnet":"%s"}' "$ipv4Subnet")")
    printf '[{"Id":"%s","Name":"%s","Driver":"%s","Scope":"%s","Internal":%s,%s"EnableIPv6":%s,"Containers":%s,"Options":{"com.docker.network.bridge.enable_ip_masquerade":"%s","com.docker.network.driver.mtu":"%s"},"IPAM":{"Config":[%s]}}]\n' \
      "$id" "$name" "$driver" "$scope" "$internal" "$ipv4" "$ipv6" "$endpoints" "$masquerade" "$mtu" "$(IFS=,; echo "${pools[*]}")"
    [[ "$SCENARIO" != malformed-inspect ]] || printf '{}\n'
    [[ "$SCENARIO" != inspect-failed ]] ;;
  *) exit 64 ;;
esac
`

func TestHostedKindNetworkOwnsFreshBridge(t *testing.T) {
	s, _ := releaseStep(t, loadWorkflow(t, verifierWorkflowPath).Jobs["exercise"], "provision the hosted kind network")
	const id = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const otherID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const prepare = "list\nmtu\n"
	const create = "create fc00:308f:f853:ccd::/64\n"
	const inspect = prepare + create + "list\ninspect\n"
	type scenario struct {
		name, calls string
		success     bool
	}
	tests := []scenario{
		{"fresh", inspect, true},
		{"default-mtu", inspect, true},
		{"ipv6-unavailable", prepare + create + "list\ncreate \nlist\ninspect\n", true},
		{"ipv6-nat-error", prepare + create + "list\ncreate \nlist\ninspect\n", true},
		{"ipv6-policy-error", prepare + create + "list\ncreate \nlist\ninspect\n", true},
		{"pool-overlap", prepare + create + "list\ncreate fc00:5ac0:8866:27d0::/64\nlist\ninspect\n", true},
		{"noninitial-ipv6-error", prepare + create + "list\ncreate fc00:5ac0:8866:27d0::/64\n", false},
		{"ipv4-error", prepare + create + "list\ncreate \n", false},
		{"pool-exhausted", prepare + create + "list\ncreate fc00:5ac0:8866:27d0::/64\nlist\ncreate fc00:da22:ddd9:fcae::/64\nlist\ncreate fc00:c3cf:aa7c:42e1::/64\nlist\ncreate fc00:54c4:3131:6ea8::/64\n", false},
		{"occupied-after-error", prepare + create + "list\n", false},
		{"create-error-with-id", prepare + create, false},
		{"create-timeout", prepare + create, false},
		{"unsupported-ipv4-flag", prepare + create, false},
		{"unexpected-create-error", prepare + create, false},
		{"pre-existing", "list\n", false}, {"duplicate", "list\n", false},
		{"malformed-list", "list\n", false}, {"list-failed", "list\n", false},
		{"bad-mtu", prepare, false}, {"mtu-lookup-failed", prepare, false},
		{"missing-host", "", false}, {"non-unix-host", "", false},
		{"no-socket", "", false}, {"aliased-host", "", false},
		{"malformed-id", prepare + create, false}, {"malformed-create-output", prepare + create, false},
		{"replaced-network", prepare + create + "list\n", false}, {"lost-network", prepare + create + "list\n", false},
		{"duplicate-after-create", prepare + create + "list\n", false}, {"malformed-after-create", prepare + create + "list\n", false},
		{"post-list-failed", prepare + create + "list\n", false},
	}
	for _, bad := range []string{"wrong-name", "wrong-inspected-id", "wrong-driver", "wrong-scope", "internal-network", "wrong-masquerade",
		"attached-network", "malformed-endpoints", "wrong-mtu", "wrong-subnet", "wrong-ipv6", "malformed-inspect", "inspect-failed",
		"ipv6-only", "ipv4-disabled", "ipv4-absent", "ipv4-string", "ipv4-no-pool", "ipv4-mapped-pool"} {
		tests = append(tests, scenario{bad, inspect, false})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, sockets := releaseFixture(t), hostedSocketDir(t)
			socket := filepath.Join(sockets, "docker.sock")
			if tc.name == "no-socket" {
				writeReleaseFixture(t, sockets, "docker.sock", "not a socket")
			} else {
				listenHostedSocket(t, socket)
			}
			host := "unix://" + socket
			switch tc.name {
			case "missing-host":
				host = ""
			case "non-unix-host":
				host = socket
			case "aliased-host":
				host = "unix://" + sockets + "/./docker.sock"
			}
			stubHostedRealpath(t, dir)
			writeReleaseFixture(t, dir, "docker", hostedKindNetworkDocker)
			writeReleaseFixture(t, dir, "timeout", `#!/bin/bash
set -eu
[[ "$1 $2 $3" == '--signal=KILL 15s docker' ]] || exit 64
shift 2
BOUNDED_CALL=1 exec "$@"
`)
			writeReleaseFixture(t, dir, "calls", "")
			out, err := runRecordScript(t, dir, s.Run, "SCENARIO="+tc.name, "SOCKET_DIR="+sockets,
				"DOCKER_HOST="+host, "DOCKER_CONTEXT=ambient", "RUNNER_TEMP="+dir, "ID="+id, "OTHER_ID="+otherID)
			if tc.success {
				if err != nil || out != "Verified hosted kind network "+id+"\n" {
					t.Errorf("wanted success for the inspected creation ID: %v, out=%q", err, out)
				}
			} else if err == nil || strings.Contains(out, "Verified hosted kind network") {
				t.Errorf("unsafe setup must refuse without a verdict: %v, out=%q", err, out)
			}
			if tc.name == "pool-exhausted" && !strings.Contains(out, "could not create the hosted kind network (Docker exit 1)") {
				t.Error("subnet exhaustion must report a Docker create failure, not a shell indexing error")
			}
			if calls := readReleaseFixture(t, dir, "calls"); calls != tc.calls {
				t.Errorf("kind network calls = %q, want %q", calls, tc.calls)
			}
		})
	}
}
