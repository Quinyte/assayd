// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

// Offline only. The candidate edits the Agent in smoke_auth's context and
// namespace, under the same suite and key set. It is not an eval verdict.
type evalHoldData struct {
	Candidate smokeFixture `json:"candidate"`
}

func compileEvalHold(root string) (evalHoldData, error) {
	const path = "examples/bad-revision.yaml"
	const pin = "0fc1d1c9ac96e27fbdb1f9a89a379b9630ebe69e0c430e597ec93c33a715c7f4"
	file := filepath.Join(root, path)
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return evalHoldData{}, fmt.Errorf("%s: expected a regular eval-hold fixture", path)
	}
	if info.Size() > 4096 {
		return evalHoldData{}, fmt.Errorf("%s: eval-hold fixture exceeds 4096 bytes", path)
	}
	source, err := os.ReadFile(file)
	if err != nil {
		return evalHoldData{}, fmt.Errorf("%s: read eval-hold fixture: %w", path, err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(source)) != pin {
		return evalHoldData{}, fmt.Errorf("%s: differs from reviewed eval-hold fixture", path)
	}
	// As with smoke_auth, the exact pin covers the complete tagged bytes, but
	// the handoff carries a trusted projection, never parsed or copied YAML.
	return evalHoldData{Candidate: smokeFixture{Path: path, Manifest: `apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: echo
spec:
  runtime:
    image: ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21
    env:
      - name: AGENT_NAME
        value: echo
      - name: ANSWER_PREFIX
        value: "wrong: "
  gates:
    - evalSuiteRef: echo-suite
`}}, nil
}
