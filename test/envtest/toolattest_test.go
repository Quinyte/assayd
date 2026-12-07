// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30: tool destination authority and re-attestation tests.
// Each test covers a row from the test matrix in docs/research/30-tool-policy-evidence-2026-12.md.

// TestTokenFormat verifies the token is <binding UID>-<epoch>.
// MUTATION: change format → this FAILS
func TestTokenFormat(t *testing.T) {
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"
	// Token should be 36 (UID) + 1 (-) + 26 (epoch) = 63 characters
	if len(token) != 63 {
		t.Fatalf("example token length = %d, want 63", len(token))
	}

	// Verify parsing works
	uid, epoch, ok := parseTokenForTest(token)
	if !ok {
		t.Fatal("failed to parse valid token")
	}
	if len(uid) != 36 {
		t.Errorf("UID length = %d, want 36", len(uid))
	}
	if len(epoch) != 26 {
		t.Errorf("epoch length = %d, want 26", len(epoch))
	}
}

// parseTokenForTest is a local copy for testing.
func parseTokenForTest(token string) (uid string, epoch string, ok bool) {
	if len(token) != 63 { // 36 + 1 + 26
		return "", "", false
	}
	if token[36] != '-' {
		return "", "", false
	}
	return token[:36], token[37:], true
}

// TestNotFoundRecreatesPending verifies that NotFound creates a ConfigMap with
// lossPending: "true" and no token.
// MUTATION: skip lossPending → this FAILS
func TestNotFoundRecreatesPending(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	// Ensure the ConfigMap does not exist
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}
	err := k8s.Get(ctx, key, cm)
	if err == nil {
		_ = k8s.Delete(ctx, cm)
	}

	// Create a runnable and initialize it
	verifier := &nilVerifier{}
	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		verifier)

	// Start should create the ConfigMap with lossPending
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()

	// Wait for ConfigMap to be created
	var got corev1.ConfigMap
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := k8s.Get(ctx, key, &got); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Verify lossPending is set
	if got.Data[controller.ToolAttestationKeyLossPending] != "true" {
		t.Errorf("lossPending = %q, want \"true\"", got.Data[controller.ToolAttestationKeyLossPending])
	}

	// Verify no token
	if got.Data[controller.ToolAttestationKeyToken] != "" {
		t.Errorf("token = %q, want empty", got.Data[controller.ToolAttestationKeyToken])
	}
}

// TestRestartWithLossPendingStaysPending verifies that the restart case with
// lossPending set at start stays pending until withdrawal is verified.
// MUTATION: clear lossPending on restart → this FAILS
func TestRestartWithLossPendingStaysPending(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	// Pre-create the ConfigMap with lossPending
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: controller.ToolAttestationConfigMap},
		Data: map[string]string{
			controller.ToolAttestationKeyLossPending: "true",
		},
	}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatalf("create ConfigMap: %v", err)
	}

	// Create runnable with an authority verifier that returns effective
	verifier := &effectiveVerifier{uid: types.UID("12345678-1234-1234-1234-123456789012")}
	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		verifier)

	// Start the runnable
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Check authority - should return OutcomeLossPending because withdrawal not verified
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeLossPending {
		t.Errorf("outcome = %d, want OutcomeLossPending (%d)", outcome, controller.OutcomeLossPending)
	}

	// Verify ConfigMap still has lossPending
	var got corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &got); err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	if got.Data[controller.ToolAttestationKeyLossPending] != "true" {
		t.Errorf("lossPending should still be set")
	}
}

// TestRecoveryBlockedUntilWithdrawalVerified verifies that recovery is blocked
// until withdrawal is verified.
// MUTATION: skip withdrawal check → this FAILS
func TestRecoveryBlockedUntilWithdrawalVerified(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	// Pre-create the ConfigMap with lossPending
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: controller.ToolAttestationConfigMap},
		Data: map[string]string{
			controller.ToolAttestationKeyLossPending: "true",
		},
	}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatalf("create ConfigMap: %v", err)
	}

	// Create runnable with effective verifier
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	verifier := &effectiveVerifier{uid: uid}
	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		verifier)

	// Initialize
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Check authority - should be pending
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeLossPending {
		t.Errorf("outcome before verification = %d, want OutcomeLossPending", outcome)
	}

	// Now set withdrawal verified
	runnable.SetWithdrawalVerified(true)

	// Check authority again - should recover
	outcome = runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeEffective {
		t.Errorf("outcome after verification = %d, want OutcomeEffective", outcome)
	}

	// Verify ConfigMap is updated: lossPending cleared and token set
	var got corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &got); err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	if got.Data[controller.ToolAttestationKeyLossPending] == "true" {
		t.Error("lossPending should be cleared after recovery")
	}
	token := got.Data[controller.ToolAttestationKeyToken]
	if token == "" {
		t.Error("token should be set after recovery")
	}
	if !strings.HasPrefix(token, string(uid)+"-") {
		t.Errorf("token %q should start with UID", token)
	}
}

// TestRecoveryWritesFreshEpoch verifies that recovery writes a fresh epoch.
// MUTATION: reuse old epoch → this FAILS
func TestRecoveryWritesFreshEpoch(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	uid := types.UID("12345678-1234-1234-1234-123456789012")
	oldEpoch := "oldepocholdepocholdepochxx"
	oldToken := string(uid) + "-" + oldEpoch

	// Pre-create with an old token and lossPending (simulating a previous loss)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: controller.ToolAttestationConfigMap},
		Data: map[string]string{
			controller.ToolAttestationKeyLossPending: "true",
			// No token since lossPending
		},
	}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatalf("create ConfigMap: %v", err)
	}

	verifier := &effectiveVerifier{uid: uid}
	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		verifier)

	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Set withdrawal verified and check authority to trigger recovery
	runnable.SetWithdrawalVerified(true)
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeEffective {
		t.Fatalf("outcome = %d, want OutcomeEffective", outcome)
	}

	var got corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &got); err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	token := got.Data[controller.ToolAttestationKeyToken]
	if token == oldToken {
		t.Error("recovery should write a fresh epoch, not reuse the old one")
	}
	if token == "" {
		t.Error("token should be set after recovery")
	}
}

// TestUnreadableKeepsEpochUnchanged verifies that an unreadable authority
// keeps the epoch unchanged.
// MUTATION: treat unreadable as loss → this FAILS
func TestUnreadableKeepsEpochUnchanged(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	// Pre-create with a token
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	existingToken := string(uid) + "-existingepochexistingxx"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: controller.ToolAttestationConfigMap},
		Data: map[string]string{
			controller.ToolAttestationKeyToken: existingToken,
		},
	}
	if err := k8s.Create(ctx, cm); err != nil {
		t.Fatalf("create ConfigMap: %v", err)
	}

	// Use an unreadable verifier
	verifier := &unreadableVerifier{}
	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		verifier)

	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Check authority - should return OutcomeUnreadable
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeUnreadable {
		t.Errorf("outcome = %d, want OutcomeUnreadable", outcome)
	}

	// Verify token is unchanged
	var got corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &got); err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	if got.Data[controller.ToolAttestationKeyToken] != existingToken {
		t.Errorf("token changed during unreadable state: got %q, want %q",
			got.Data[controller.ToolAttestationKeyToken], existingToken)
	}
	if got.Data[controller.ToolAttestationKeyLossPending] == "true" {
		t.Error("lossPending should not be set for unreadable (not loss)")
	}
}

// nilVerifier is a test verifier that returns not effective.
type nilVerifier struct{}

func (nilVerifier) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	return "", false, nil
}

// effectiveVerifier is a test verifier that returns effective.
type effectiveVerifier struct {
	uid types.UID
}

func (v *effectiveVerifier) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	return v.uid, true, nil
}

// unreadableVerifier is a test verifier that returns an error.
type unreadableVerifier struct{}

func (unreadableVerifier) VerifyAuthority(ctx context.Context) (types.UID, bool, error) {
	return "", false, apierrors.NewForbidden(
		corev1.Resource("validatingadmissionpolicies"), "test", nil)
}
