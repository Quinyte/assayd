// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"time"

	"github.com/Quinyte/assayd/internal/releaserow"
)

type floorSmokeInputs struct {
	auth      smokeAuth
	candidate smokeFixture
}

func runFloorSmoke(ctx context.Context, dir, checkout, socket string, supervised bool) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	p, err := c.readPathA()
	if err != nil {
		return "", err
	}
	if err := c.checkBackendSetup(p); err != nil {
		return "", err
	}
	auth, err := c.readSmokeAuth()
	if err != nil {
		return "", err
	}
	candidate, err := c.readEvalHold()
	if err != nil {
		return "", err
	}
	tool, err := reviewedMCPToolAgent(auth)
	if err != nil {
		return "", err
	}
	return runMCP(ctx, checkout, socket, supervised, &mcpFloorInstall{
		consumer: c, path: p, argv: argv, proxy: &tool, smoke: &floorSmokeInputs{auth: auth, candidate: candidate},
	})
}

type floorSmokeOperator struct {
	identity releaserow.RefusalOperator
	api      *releaserow.KindAPI
}

func (install mcpFloorInstall) smokeOperator(r runner, target releaserow.KindAPITarget, receipt []byte) (floorSmokeOperator, error) {
	op, err := install.consumer.admissionOperator(receipt, "kind-"+r.name, install.path.OperatorReady.Namespace)
	if err != nil {
		return floorSmokeOperator{}, err
	}
	api, err := target.Open()
	return floorSmokeOperator{identity: op, api: api}, err
}

func (op floorSmokeOperator) check(ctx context.Context) error {
	return releaserow.CheckFloorOperator(ctx, op.identity, op.api.Request)
}

func (install mcpFloorInstall) smokeAuthEval(ctx context.Context, r runner, op floorSmokeOperator) (string, error) {
	if err := op.check(ctx); err != nil {
		return "", err
	}
	a := install.smoke.auth
	evidence, err := r.exerciseAuth(ctx, install.path.GatewayValues, a, 2*time.Minute, func(probeAllowed func(context.Context) error) (string, error) {
		return r.exerciseEval(ctx, a, install.smoke.candidate, install.proxy.eval, probeAllowed)
	})
	if err != nil {
		return "", err
	}
	// The auth key set and Pod have both been proved absent before lending
	// demo and its suite to the distinct MCP Agent. Keep the same receipt.
	return evidence, op.check(ctx)
}

func (op floorSmokeOperator) admission(ctx context.Context) (string, error) {
	witness, err := releaserow.ExerciseFloorAdmission(ctx, op.identity, op.api.Request)
	if err != nil {
		return "", err
	}
	return floorAdmissionEvidence(witness), nil
}
