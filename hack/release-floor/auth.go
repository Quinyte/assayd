// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	floorSystemWriterGroup = "system:masters"
	floorKindWriterGroup   = "kubeadm:cluster-admins"
)

func runFloorAuth(ctx context.Context, dir string, supervised bool) (string, error) {
	return runFloorAuthWithin(ctx, dir, supervised, 2*time.Minute)
}

func runFloorAuthWithin(ctx context.Context, dir string, supervised bool, probeWindow time.Duration) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	path, err := c.readPathA()
	if err != nil {
		return "", err
	}
	auth, err := c.readSmokeAuth()
	if err != nil {
		return "", err
	}
	return runOnFloor(ctx, c, path, argv, supervised, floorInstallStages{afterInstall: func(r runner) (string, error) {
		return r.exerciseAuth(ctx, path.GatewayValues, auth, probeWindow, nil)
	}})
}

// Never return raw stdout, stderr or parser errors in credential-sensitive
// diagnostics. Even a failing subprocess may echo a key or attestation token.
func (r runner) authKube(ctx context.Context, stage string, timeout time.Duration, stdin io.Reader, args ...string) ([]byte, error) {
	out, err := r.commandWithInput(ctx, timeout, stdin, r.kubectl, append(r.kubeArgs(timeout.String()), args...)...)
	if err == nil {
		return out, nil
	}
	var exit *exec.ExitError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return nil, fmt.Errorf("%s: %w", stage, err)
	case errors.As(err, &exit):
		return nil, fmt.Errorf("%s: exit %d", stage, exit.ExitCode())
	default:
		return nil, fmt.Errorf("%s: kubectl command failed", stage)
	}
}

func (r runner) exerciseAuth(ctx context.Context, gateway gatewayValues, a smokeAuth, probeWindow time.Duration,
	afterAuth func(probeAllowed func(context.Context) error) (string, error),
) (evidence string, err error) {
	if _, err := r.authKube(ctx, "create demo namespace", readTimeout, nil, "create", "namespace", a.Namespace); err != nil {
		return "", err
	}
	for _, fixture := range a.Fixtures {
		if _, err := r.authKube(ctx, "apply "+fixture.Path, readTimeout, strings.NewReader(fixture.Manifest), "-n", a.Namespace, "apply", "-f", "-"); err != nil {
			return "", err
		}
	}
	agent := "agent/" + a.Agent
	if err := r.waitAuth(ctx, "wait for Agent API-key mode", a.Namespace, agent, "jsonpath={.status.auth.mode}=apikey", 600); err != nil {
		return "", err
	}
	if err := r.waitAuth(ctx, "wait for Registered Agent", a.Namespace, agent, "condition=Registered", 120); err != nil {
		return "", err
	}
	if err := r.checkKeyWriter(ctx, a.Whoami); err != nil {
		return "", err
	}
	service, err := r.authService(ctx, gateway, a)
	if err != nil {
		return "", err
	}
	var allowed, other [32]byte
	rand.Read(allowed[:])
	rand.Read(other[:])
	if allowed == other {
		return "", fmt.Errorf("generate two distinct API keys")
	}
	keys := [3]string{"", fmt.Sprintf("%x", allowed), fmt.Sprintf("%x", other)}
	body, err := a.hashKeySet(keys[1], keys[2])
	if err != nil {
		return "", err
	}
	// A lost CREATE response need not mean the write failed. Attempt both
	// named deletes from here even on interruption, before cluster disposal.
	defer func() {
		cleanup := context.WithoutCancel(ctx)
		keyErr := r.deleteAuthObject(cleanup, "key set", a.KeySet.Namespace, "configmap/"+a.KeySet.Name, 20)
		podErr := r.deleteAuthObject(cleanup, "client Pod", a.Namespace, "pod/"+a.Client.Pod, 60)
		err = errors.Join(err, keyErr, podErr)
	}()
	if _, err := r.authKube(ctx, "create key set", readTimeout, bytes.NewReader(body), "create", "-f", "-"); err != nil {
		return "", err
	}
	if err := r.waitAuth(ctx, "wait for Ready Agent", a.Namespace, agent, "condition=Ready", 120); err != nil {
		return "", err
	}
	clientLifetime := "300"
	if afterAuth != nil {
		clientLifetime = "600" // accommodate the additional bounded eval stage
	}
	if _, err := r.authKube(ctx, "create client Pod", readTimeout, nil, "-n", a.Namespace, "run", a.Client.Pod, "--restart=Never", "--image="+a.Client.Image, "--command", "--", "sleep", clientLifetime); err != nil {
		return "", err
	}
	if err := r.waitAuth(ctx, "wait for Ready client Pod", a.Namespace, "pod/"+a.Client.Pod, "condition=Ready", 120); err != nil {
		return "", err
	}
	url := "http://" + service + "." + gateway.Namespace + ".svc.cluster.local:8080" + a.Request.Path
	authEvidence, err := r.probeAuth(ctx, a, url, keys, probeWindow)
	if err != nil || afterAuth == nil {
		return authEvidence, err
	}
	// The continuation can only make the same permitted request through the
	// same client and route. It never receives the URL, bearer or nonce.
	continued, err := afterAuth(func(ctx context.Context) error {
		want := a.Expect[1]
		code, err := r.authProbe(ctx, a, url, keys[1], want)
		if err != nil {
			return err
		}
		if code != want.HTTPStatus {
			return fmt.Errorf("HTTP %d, want %d", code, want.HTTPStatus)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return authEvidence + continued, nil
}

func (r runner) deleteAuthObject(ctx context.Context, stage, ns, object string, seconds int) error {
	if _, err := r.authKube(ctx, "delete "+stage, readTimeout, nil, "-n", ns, "delete", object, "--wait=false", "--ignore-not-found"); err != nil {
		return err
	}
	// kubectl delete's implicit wait suppresses Forbidden. The separate
	// named wait treats NotFound as deleted but propagates other failures.
	return r.waitAuth(ctx, "prove "+stage+" deletion", ns, object, "delete", seconds)
}

func (r runner) waitAuth(ctx context.Context, stage, ns, object, predicate string, seconds int) error {
	timeout := fmt.Sprintf("%ds", seconds)
	// A watch may outlive the ordinary read deadline. The process deadline
	// also bounds discovery before kubectl starts its --timeout clock.
	wall := time.Duration(seconds+10) * time.Second
	_, err := r.authKube(ctx, stage, wall, nil, "-n", ns, "wait", object, "--for="+predicate, "--timeout="+timeout)
	return err
}

func (r runner) checkKeyWriter(ctx context.Context, want smokeWhoami) error {
	const stage = "check API-key writer"
	out, err := r.authKube(ctx, stage, readTimeout, nil, "auth", "whoami", "-o", "json")
	if err != nil {
		return err
	}
	var review authv1.SelfSubjectReview
	if json.Unmarshal(out, &review) != nil || review.Kind != want.Kind || review.APIVersion != want.APIVersion || strings.TrimSpace(review.Status.UserInfo.Username) == "" {
		return fmt.Errorf("%s: invalid SelfSubjectReview", stage)
	}
	member := false
	for _, group := range review.Status.UserInfo.Groups {
		if strings.TrimSpace(group) == "" {
			return fmt.Errorf("%s: invalid SelfSubjectReview", stage)
		}
		member = member || group == floorSystemWriterGroup || group == floorKindWriterGroup
	}
	if !member {
		return fmt.Errorf("%s: identity does not belong to a configured kind writer group", stage)
	}
	return nil
}

func (r runner) authService(ctx context.Context, g gatewayValues, a smokeAuth) (string, error) {
	const runStage = "discover Agent run namespace"
	out, err := r.authKube(ctx, runStage, readTimeout, nil, "get", "ns", "-l", "assayd.dev/agent-namespace="+a.Namespace, "-o", "json")
	if err != nil {
		return "", err
	}
	var namespaces objectList
	if json.Unmarshal(out, &namespaces) != nil || namespaces.Kind != "List" || len(namespaces.Items) != 1 || namespaces.Items[0].Metadata.Name != a.KeySet.Namespace {
		return "", fmt.Errorf("%s: expected one reviewed run namespace", runStage)
	}
	const serviceStage = "discover serving Gateway Service"
	out, err = r.authKube(ctx, serviceStage, readTimeout, nil, "-n", g.Namespace, "get", "svc", "-l", "gateway.networking.k8s.io/gateway-name="+g.Name, "-o", "json")
	if err != nil {
		return "", err
	}
	var services objectList
	if json.Unmarshal(out, &services) == nil && services.Kind == "List" && len(services.Items) == 1 {
		m := services.Items[0].Metadata
		if m.Namespace == g.Namespace && len(validation.IsDNS1035Label(m.Name)) == 0 {
			return m.Name, nil
		}
	}
	return "", fmt.Errorf("%s: expected one valid Service in the Gateway namespace", serviceStage)
}

func (a smokeAuth) hashKeySet(allowed, other string) ([]byte, error) {
	data := make(map[string]string, 2)
	for _, key := range []struct{ name, value, group string }{
		{"demo-client", allowed, a.KeySet.AllowedGroup}, {"other-client", other, a.KeySet.WrongGroup},
	} {
		// Hex keys and validated constant group names cannot change the JSON shape.
		data[key.name] = fmt.Sprintf(`{"keyHash":"sha256:%x","metadata":{"group":%q}}`, sha256.Sum256([]byte(key.value)), key.group)
	}
	body, err := json.Marshal(corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: a.KeySet.Name, Namespace: a.KeySet.Namespace, Labels: map[string]string{"assayd.dev/api-keys": "true"}},
		Data:       data,
	})
	if err != nil {
		return nil, fmt.Errorf("encode hashed key set")
	}
	return body, nil
}

const maxSmokeBody = 16 << 10

func (r runner) authProbe(ctx context.Context, a smokeAuth, url, key string, want smokeWitness) (int, error) {
	stage := "auth probe " + want.Credential
	msg := fmt.Sprintf(`{"message":{"messageId":"floor-auth-%x","role":"ROLE_USER","parts":[{"text":%q}]}}`, randBytes16(), a.Request.Text)
	// A body can end in a forged trailer if the exec stdout stream loses
	// curl's write-out. Keep the marker independent of all HTTP inputs.
	nonce := fmt.Sprintf("%x", randBytes16())
	// Send the write-out marker through stdin too: exec arguments can be
	// visible in an API audit or to another process, not just to curl.
	config := "write-out = " + strconv.Quote(`\nassayd-smoke:`+nonce+`:%{http_code}:%{exitcode}`) + "\n"
	if key != "" {
		config += "header = \"Authorization: Bearer " + key + "\"\n"
	}
	raw, err := r.authKube(ctx, stage, 25*time.Second, strings.NewReader(config), "-n", a.Namespace, "exec", "-i", a.Client.Pod, "--",
		"curl", "-q", "--config", "-", "--noproxy", "*", "-sS", "--max-time", "8", "--max-filesize", strconv.Itoa(maxSmokeBody),
		"-H", "Host: "+a.Request.Host, "-H", "A2A-Version: "+a.Request.A2AVersion, "-H", "Content-Type: application/json", "--data", msg, url)
	if err != nil {
		return 0, err
	}
	body, code, curlExit, ok := parseAuthTransfer(raw, nonce)
	if !ok {
		return 0, fmt.Errorf("%s: invalid HTTP framing", stage)
	}
	// Exec transport can lose the remote exit status after delivering stdout.
	// Trust neither a successful kubectl exit alone nor a plausible HTTP body.
	if curlExit != 0 {
		return 0, fmt.Errorf("%s: curl exit %d (HTTP %03d)", stage, curlExit, code)
	}
	if code == 0 {
		return 0, fmt.Errorf("%s: invalid HTTP framing", stage)
	}
	// agentgateway 1.8.1's HTTP ProxyError responses have these plain-text
	// bodies. A backend/RPC error with a matching status is not a control
	// witness or a reason to retry.
	var gatewayError string
	switch code {
	case 401:
		gatewayError = "authentication failed"
	case 403:
		gatewayError = "authorization failed"
	case 404:
		gatewayError = "route not found"
	}
	if gatewayError != "" && string(body) != gatewayError {
		return 0, fmt.Errorf("%s: HTTP %d without the expected Gateway response", stage, code)
	}
	if want.TaskState != "" && code == want.HTTPStatus && !completedEcho(body, a.Agent, want) {
		return 0, fmt.Errorf("%s: invalid completed A2A echo", stage)
	}
	return code, nil
}

// Require this attempt's marker followed by curl 8.11.1's three-digit HTTP
// code (000 if none) and canonical decimal exit code, with no trailing newline.
func parseAuthTransfer(raw []byte, nonce string) (body []byte, code int, exitCode uint64, ok bool) {
	at := bytes.LastIndexByte(raw, '\n')
	if at < 0 || at > maxSmokeBody {
		return nil, 0, 0, false
	}
	trailer, ok := strings.CutPrefix(string(raw[at+1:]), "assayd-smoke:"+nonce+":")
	status, result, separated := strings.Cut(trailer, ":")
	if !ok || !separated || len(status) != 3 {
		return nil, 0, 0, false
	}
	code, err := strconv.Atoi(status)
	exitCode, exitErr := strconv.ParseUint(result, 10, 8)
	if err != nil || (status != "000" && (code < 100 || code > 599)) || exitErr != nil || strconv.FormatUint(exitCode, 10) != result {
		return nil, 0, 0, false
	}
	return raw[:at], code, exitCode, true
}

func randBytes16() [16]byte {
	var id [16]byte
	rand.Read(id[:])
	return id
}

// Deliberately accept only the task variant and the pinned responder's text
// artifact shape. JSON v2 rejects duplicate members and trailing values.
func completedEcho(body []byte, agent string, want smokeWitness) bool {
	var response struct {
		Task struct {
			ID        string `json:"id"`
			ContextID string `json:"contextId"`
			Status    struct {
				State string `json:"state"`
			} `json:"status"`
			Metadata  map[string]any `json:"metadata"`
			Artifacts []struct {
				ID    string `json:"artifactId"`
				Name  string `json:"name"`
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"artifacts"`
		} `json:"task"`
	}
	if json.Unmarshal(body, &response, json.RejectUnknownMembers(true)) != nil {
		return false
	}
	t := response.Task
	if strings.TrimSpace(t.ID) == "" || strings.TrimSpace(t.ContextID) == "" || t.Status.State != want.TaskState || t.Metadata["agent"] != agent || len(t.Artifacts) != 1 {
		return false
	}
	a := t.Artifacts[0]
	return strings.TrimSpace(a.ID) != "" && len(a.Parts) == 1 && a.Parts[0].Text == want.Echo
}

func (r runner) probeAuth(ctx context.Context, a smokeAuth, url string, keys [3]string, probeWindow time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeWindow)
	defer cancel()
	var codes [3]int
	routeSeen := false
	for {
		var retryStage string
		var retryCode int
		for i, want := range a.Expect {
			code, err := r.authProbe(ctx, a, url, keys[i], want)
			if err != nil {
				return "", err
			}
			if code == want.HTTPStatus {
				codes[i] = code
				if i == 0 {
					routeSeen = true
				}
				continue
			}
			// Tolerate a missing route only before observing anonymous enforcement,
			// and an unknown allowed key only before the single successful echo.
			// Restart at the anonymous control so the final three are one sequence.
			converging := (i == 0 && !routeSeen && code == 404) || (i == 1 && code == 401)
			if !converging {
				return "", fmt.Errorf("auth probe %s: HTTP %d, want %d", want.Credential, code, want.HTTPStatus)
			}
			retryStage, retryCode = want.Credential, code
			break
		}
		if retryStage == "" {
			return fmt.Sprintf("auth smoke %s%s: none=%d allowed=%d wrong_group=%d; %s %s: %s\n",
				a.Request.Host, a.Request.Path, codes[0], codes[1], codes[2], a.Agent, a.Expect[1].TaskState, a.Expect[1].Echo), nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("auth probe %s: HTTP %d while waiting for convergence: %w", retryStage, retryCode, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}
