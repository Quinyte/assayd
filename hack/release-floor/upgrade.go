// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/Quinyte/assayd/internal/releaserow"
)

const (
	// Move both for each release series. TestTheUpgradeRowMatchesTheChangelog
	// fails while they differ from the newest release in CHANGELOG.md.
	upgradeSeries      = "v0.10.0"
	upgradeBaselineTag = "v0.9.0"
	upgradeServer      = "v1.35.0"
	upgradeNodeImage   = "kindest/node:v1.35.0@sha256:452d707d4862f52530247495d180205e029056831160e22870e37e3f6c1ac31f"
	upgradeOperator    = "assayd-agent-operator"
	upgradeImagePrefix = "ghcr.io/quinyte/assayd-operator@"
)

type upgradeInputs struct {
	baseline consumer
	auth     smokeAuth
	recipes  upgradeRecipes
}

// The launcher supplies both intact verified handoffs, in target/baseline
// order. It must select the previous published stable release before launch;
// baselineDir contains the output of verify_published_baseline, not a second
// target preflight or any tagged code. The v1.35.0 kubectl must be on its PATH.
func runUpgrade(ctx context.Context, dir, baselineDir, checkout, socket string, supervised bool) (string, error) {
	target, _, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	// The launcher selects and verifies the changelog predecessor. This row
	// has reviewed compatibility only for this release series and predecessor.
	if base, _, _ := strings.Cut(target.Record.Tag, "-rc."); base != upgradeSeries {
		return "", fmt.Errorf("upgrade supports the %s release series, got %s", upgradeSeries, target.Record.Tag)
	}
	baseline, err := readVerifiedArtifacts(baselineDir)
	if err != nil {
		return "", fmt.Errorf("read verified upgrade baseline: %w", err)
	}
	if baseline.Record.Tag != upgradeBaselineTag {
		return "", fmt.Errorf("upgrade baseline: expected %s, got %s", upgradeBaselineTag, baseline.Record.Tag)
	}
	p, err := target.readPathA()
	if err != nil {
		return "", err
	}
	var oldImage, oldAMD64, newImage, newAMD64 string
	if json.Unmarshal(baseline.Record.ImageDigest, &oldImage) != nil || !digest.MatchString(oldImage) ||
		json.Unmarshal(baseline.AMD64Digest, &oldAMD64) != nil || !digest.MatchString(oldAMD64) {
		return "", fmt.Errorf("missing or invalid verified baseline image descriptors")
	}
	if json.Unmarshal(target.Record.ImageDigest, &newImage) != nil || json.Unmarshal(target.AMD64Digest, &newAMD64) != nil ||
		baseline.Record.ChartDigest == target.Record.ChartDigest || baseline.ArchiveSHA == target.ArchiveSHA || oldImage == newImage || oldAMD64 == newAMD64 {
		return "", fmt.Errorf("upgrade requires distinct verified baseline and target chart and image artifacts")
	}
	recipes, err := target.readUpgradeRecipes()
	if err != nil {
		return "", err
	}
	if err := target.checkBackendSetup(p); err != nil {
		return "", err
	}
	a, err := target.readSmokeAuth()
	if err != nil {
		return "", err
	}
	tool, err := reviewedMCPToolAgent(a)
	if err != nil {
		return "", err
	}
	a.Agent = tool.agent.Name
	a.Request.Host = tool.agent.Name + "." + tool.agent.Namespace + ".assayd.internal"
	return runMCP(ctx, checkout, socket, supervised, &mcpFloorInstall{
		consumer: target, path: p, proxy: &tool, upgrade: &upgradeInputs{baseline, a, recipes},
	})
}

func (install mcpFloorInstall) exerciseUpgrade(ctx context.Context, r runner, nodeID, ref, config string) (string, error) {
	u, p := install.upgrade, install.path
	writer, err := r.readBackendWriter(ctx)
	if err != nil {
		return "", err
	}
	// One replica with the released local profile makes rollout completion
	// meaningful: only the leader is Ready. Keep these exact overrides for
	// the old install, target render and --reset-values target upgrade.
	values, err := reviewedInstallValues(p.GatewayValues, writer, "local")
	if err != nil {
		return "", fmt.Errorf("encode upgrade values: %w", err)
	}
	if err := r.setupPathA(ctx, p); err != nil {
		return "", err
	}
	args, err := r.installArgs(u.baseline, normalInstall(u.baseline.Archive), p.ReleaseNS, string(values))
	if err != nil {
		return "", err
	}
	if _, err := r.command(ctx, 6*time.Minute, r.helm, args...); err != nil {
		return "", fmt.Errorf("install verified baseline chart: %w", err)
	}
	if err := r.waitOperator(ctx, p.OperatorReady); err != nil {
		return "", err
	}
	old, err := install.upgradeOperatorIdentity(ctx, r, u.baseline)
	if err != nil {
		return "", err
	}
	return r.exerciseMCPDirect(ctx, p.GatewayValues.Namespace, ref, config, func(checkFixture func(context.Context) error) (string, error) {
		return install.exerciseUpgradeWitnesses(ctx, r, nodeID, old, checkFixture)
	})
}

func (install mcpFloorInstall) upgradeOperatorIdentity(ctx context.Context, r runner, c consumer) (releaserow.RefusalOperator, error) {
	ns := install.path.OperatorReady.Namespace
	kubeContext := "kind-" + r.name
	data, err := r.readOperatorIdentity(ctx, install.operator, c.dir, ns, true)
	if err != nil {
		return releaserow.RefusalOperator{}, fmt.Errorf("verify running upgrade operator for %s: %w", c.Record.Tag, err)
	}
	return c.admissionOperator(data, kubeContext, ns)
}

func newUpgradeOperator(before, after releaserow.RefusalOperator) bool {
	return before.DeploymentUID == after.DeploymentUID && before.Generation < after.Generation &&
		before.ReplicaSetUID != after.ReplicaSetUID && before.PodUID != after.PodUID && before.ImageID != after.ImageID
}
