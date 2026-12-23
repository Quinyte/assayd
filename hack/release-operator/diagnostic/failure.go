// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package diagnostic defines the failure line shared by the trusted A3 row tools.
package diagnostic

import "bytes"

const Prefix = "operator identity: "

// Failure names the check that refused evidence. The empty value means none.
type Failure string

const (
	ConsumerHandoff       Failure = "consumer-handoff"
	Target                Failure = "operator-target"
	Scratch               Failure = "operator-scratch"
	DeploymentRead        Failure = "deployment-read"
	DeploymentGeneration  Failure = "deployment-generation"
	DeploymentImage       Failure = "deployment-operator-image"
	DeploymentSelector    Failure = "deployment-selector"
	ReplicaSetsRead       Failure = "replicasets-read"
	CurrentReplicaSet     Failure = "current-replicaset"
	ReplicaSetSelector    Failure = "current-replicaset-selector"
	ReplicaSetHash        Failure = "current-replicaset-hash"
	PodsRead              Failure = "pods-read"
	PodMetadata           Failure = "operator-pod-metadata"
	PodOwner              Failure = "operator-pod-owner"
	StalePod              Failure = "stale-operator-pod"
	PodSelector           Failure = "operator-pod-selector"
	PodReplicaSetSelector Failure = "operator-pod-replicaset-selector"
	PodImage              Failure = "pod-operator-image"
	PullSecret            Failure = "operator-pull-secret"
	ServiceAccount        Failure = "operator-service-account"
	ServiceAccountRead    Failure = "operator-service-account-read"
	Node                  Failure = "operator-node"
	NodeRead              Failure = "operator-node-read"
	NodePlatform          Failure = "operator-node-platform"
	ContainerStatus       Failure = "operator-container-status"
	ImageID               Failure = "operator-image-id"
	PodReady              Failure = "operator-pod-ready"
	ContainerIdentity     Failure = "operator-container-identity"
	NoReadyOperator       Failure = "no-ready-operator"
	DeploymentChanged     Failure = "deployment-changed"
	EvidenceWrite         Failure = "operator-evidence-write"
)

// ParseStderr accepts only one complete allowlisted line, never a prefix or
// a diagnostic embedded in other output.
func ParseStderr(stderr []byte) (Failure, bool) {
	line, ok := bytes.CutPrefix(stderr, []byte(Prefix))
	if !ok {
		return "", false
	}
	line, ok = bytes.CutSuffix(line, []byte("\n"))
	if !ok {
		return "", false
	}
	switch f := Failure(line); f {
	case ConsumerHandoff, Target, Scratch, DeploymentRead, DeploymentGeneration, DeploymentImage, DeploymentSelector,
		ReplicaSetsRead, CurrentReplicaSet, ReplicaSetSelector, ReplicaSetHash, PodsRead, PodMetadata, PodOwner,
		StalePod, PodSelector, PodReplicaSetSelector, PodImage, PullSecret, ServiceAccount, ServiceAccountRead,
		Node, NodeRead, NodePlatform, ContainerStatus, ImageID, PodReady, ContainerIdentity, NoReadyOperator,
		DeploymentChanged, EvidenceWrite:
		return f, true
	default:
		return "", false
	}
}
