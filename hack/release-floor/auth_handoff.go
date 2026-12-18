// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	json "encoding/json/v2"
	"fmt"
)

type smokeFixture struct {
	Path     string `json:"path"`
	Manifest string `json:"manifest"`
}

type smokeWhoami struct {
	Kind       string `json:"kind"`
	APIVersion string `json:"api_version"`
}

type smokeKeySet struct {
	Namespace    string `json:"namespace"`
	Name         string `json:"name"`
	AllowedGroup string `json:"allowed_group"`
	WrongGroup   string `json:"wrong_group"`
}

type smokeClient struct {
	Pod             string `json:"pod"`
	Image           string `json:"image"`
	CredentialInput string `json:"credential_input"`
}

type smokeRequest struct {
	Host       string `json:"host"`
	Path       string `json:"path"`
	A2AVersion string `json:"a2a_version"`
	Text       string `json:"text"`
}

type smokeWitness struct {
	Credential string `json:"credential"`
	HTTPStatus int    `json:"http_status"`
	TaskState  string `json:"task_state,omitempty"`
	Echo       string `json:"echo,omitempty"`
}

type smokeAuth struct {
	ContextSlot string          `json:"context_slot"`
	Namespace   string          `json:"namespace"`
	Agent       string          `json:"agent"`
	Fixtures    [2]smokeFixture `json:"fixtures"`
	Whoami      smokeWhoami     `json:"whoami"`
	KeySet      smokeKeySet     `json:"key_set"`
	Client      smokeClient     `json:"client"`
	Request     smokeRequest    `json:"request"`
	Expect      [3]smokeWitness `json:"expect"`
}

// Pin the producer's entire contract independently of the handoff. Only the
// local projections cross the write boundary, in suite-before-Agent order.
func (c consumer) readSmokeAuth() (smokeAuth, error) {
	want := smokeAuth{
		ContextSlot: "CONTEXT", Namespace: "demo", Agent: "echo",
		Fixtures: [2]smokeFixture{
			{"examples/echo-suite.yaml", `apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: echo-suite
spec:
  dataset:
    cases:
      - id: echo-hello
        message: "hello"
        expect:
          contains: "echo: hello"
`},
			{"examples/echo-agent.yaml", `apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: echo
spec:
  runtime:
    image: ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21
    env:
      - name: AGENT_NAME
        value: echo
  gates:
    - evalSuiteRef: echo-suite
`},
		},
		Whoami:  smokeWhoami{"SelfSubjectReview", "authentication.k8s.io/v1"},
		KeySet:  smokeKeySet{"assayd-run-demo", "demo-api-keys", "demo", "other"},
		Client:  smokeClient{"assayd-auth-probe", "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69", "curl_config_stdin"},
		Request: smokeRequest{"echo.demo.assayd.internal", "/message:send", "1.0", "hello"},
		Expect: [3]smokeWitness{
			{Credential: "none", HTTPStatus: 401},
			{Credential: "allowed", HTTPStatus: 200, TaskState: "TASK_STATE_COMPLETED", Echo: "echo: hello"},
			{Credential: "wrong_group", HTTPStatus: 403},
		},
	}
	var got smokeAuth
	if err := json.Unmarshal(c.SmokeAuth, &got, json.RejectUnknownMembers(true)); err != nil || got != want {
		return smokeAuth{}, fmt.Errorf("invalid smoke_auth: expected the exact reviewed fixtures and expectations")
	}
	return want, nil
}
