// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	"github.com/Quinyte/assayd/internal/releaserow"
)

func runFloorAdmission(ctx context.Context, dir string, supervised bool) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	p, err := c.readPathA()
	if err != nil {
		return "", err
	}
	return withRunner(supervised, func(r *runner) (string, error) {
		return r.exerciseFloorAdmission(ctx, c, p, argv)
	})
}

func (r *runner) exerciseFloorAdmission(ctx context.Context, c consumer, p pathA, argv []string) (string, error) {
	checker, err := r.prepareFloorInstall(ctx)
	if err != nil {
		return "", err
	}
	evidence, err := r.withClusterDisposal(ctx, floorImage, c.checkArchive, func(id string) (string, error) {
		target, err := r.kindAPITarget(ctx, id)
		if err != nil {
			return "", err
		}
		if err := r.checkServer(ctx, floorServer); err != nil {
			return "", err
		}
		result, err := r.installVerifiedOperator(ctx, c, p, argv, checker, "", true)
		if err != nil {
			return "", err
		}
		op, err := c.admissionOperator(result, "kind-"+r.name, p.OperatorReady.Namespace)
		if err != nil {
			return "", err
		}
		api, err := target.Open()
		if err != nil {
			return "", err
		}
		defer api.Close()
		witness, err := releaserow.ExerciseFloorAdmission(ctx, op, api.Request)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("release floor: installed %s %s on %s; verified original operator container\n",
			c.Record.Tag, c.Record.ChartDigest, floorServer) + floorAdmissionEvidence(witness), nil
	}, true)
	if err != nil {
		return "", err
	}
	return evidence + fmt.Sprintf("release floor: confirmed kind cluster %s and original node absent after cleanup\n", r.name), nil
}

func floorAdmissionEvidence(witness releaserow.WorkloadRefusalEvidence) string {
	return fmt.Sprintf("release floor: paired admission dry runs, named workload refusal and retry, stable status for %s, both admission objects absent, same Agent recovered with Available Deployment\n", witness.StableFor)
}

func (c consumer) admissionOperator(data []byte, kubeContext, namespace string) (releaserow.RefusalOperator, error) {
	var receipt struct {
		Tag           string    `json:"tag"`
		Commit        string    `json:"commit"`
		ChartDigest   string    `json:"chart_digest"`
		ImageDigest   string    `json:"image_digest"`
		Context       string    `json:"context"`
		Namespace     string    `json:"namespace"`
		DeploymentUID types.UID `json:"deployment_uid"`
		ReplicaSetUID types.UID `json:"replica_set_uid"`
		Generation    int64     `json:"generation"`
		Pods          []struct {
			Name        string                                `json:"name"`
			UID         types.UID                             `json:"uid"`
			Node        string                                `json:"node"`
			ImageID     string                                `json:"image_id"`
			Ready       bool                                  `json:"ready"`
			Terminating bool                                  `json:"terminating"`
			Container   *releaserow.OperatorContainerIdentity `json:"container"`
		} `json:"pods"`
	}
	var image, amd64 string
	const repository = "ghcr.io/quinyte/assayd-operator@"
	if json.Unmarshal(data, &receipt, json.RejectUnknownMembers(true)) != nil ||
		json.Unmarshal(c.Record.ImageDigest, &image) != nil || json.Unmarshal(c.AMD64Digest, &amd64) != nil ||
		receipt.Tag != c.Record.Tag || receipt.Commit != c.Record.Commit || receipt.ChartDigest != c.Record.ChartDigest ||
		receipt.ImageDigest != image || receipt.Context != kubeContext || receipt.Namespace != namespace {
		return releaserow.RefusalOperator{}, fmt.Errorf("invalid operator identity receipt for admission")
	}
	var op releaserow.RefusalOperator
	for _, pod := range receipt.Pods {
		if !pod.Ready || pod.Terminating {
			continue
		}
		if op.PodUID != "" || pod.UID == "" || pod.Container == nil || !pod.Container.Valid() ||
			(pod.ImageID != repository+image && pod.ImageID != repository+amd64) {
			return releaserow.RefusalOperator{}, fmt.Errorf("expected one verified Ready operator container for admission")
		}
		op = releaserow.RefusalOperator{DeploymentUID: receipt.DeploymentUID, ReplicaSetUID: receipt.ReplicaSetUID,
			Generation: receipt.Generation, PodUID: pod.UID, Pod: pod.Name, Node: pod.Node, Image: repository + image,
			ImageID: pod.ImageID, Container: *pod.Container}
	}
	if op.PodUID == "" {
		return releaserow.RefusalOperator{}, fmt.Errorf("expected one verified Ready operator container for admission")
	}
	return op, nil
}
