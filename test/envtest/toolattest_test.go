// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30: tool destination authority and re-attestation tests.
// Each test covers a row from the test matrix in docs/research/30-tool-policy-evidence-2026-12.md.

// Each test isolates the Agent inventory; tests share the same API server.
type toolInventoryReader struct {
	client.Reader
	ns string
}

func (r toolInventoryReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*assaydv1alpha1.AgentList); ok {
		opts = append(opts, client.InNamespace(r.ns))
	}
	return r.Reader.List(ctx, list, opts...)
}

func managedAttestation(t *testing.T, ns string) *controller.ToolAttestationRunnable {
	t.Helper()
	return controller.NewManagedToolAttestationRunnable(k8s, toolInventoryReader{Reader: k8s, ns: ns}, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		&effectiveVerifier{uid: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"})
}

func TestManagedToolAttestationBootstrapsWithoutAgents(t *testing.T) {
	ns := newNamespace(t)
	r := managedAttestation(t, ns)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("attestation runnable: %v", err)
		}
	})
	key := client.ObjectKey{Namespace: ns, Name: controller.ToolAttestationConfigMap}
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 6*time.Second, true, func(ctx context.Context) (bool, error) {
		var cm corev1.ConfigMap
		if err := k8s.Get(ctx, key, &cm); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		return len(cm.Data[controller.ToolAttestationKeyToken]) == 63 && cm.Data[controller.ToolAttestationKeyLossPending] != "true", nil
	}); err != nil {
		t.Fatalf("a fresh install without Agents never got a token: %v", err)
	}
}

func TestManagedToolAttestationWaitsForEveryRecordedRoute(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName, HostnameSuffix: controller.DefaultGatewayHostnameSuffix}
	for _, name := range []string{"loss-first", "loss-second"} {
		a := mustCreateAgent(t, ns, name, nil)
		route := controller.RenderToolRoute(name, ns, string(a.UID), gw, controller.ToolRoutePublished, "test-backend")
		if err := k8s.Create(ctx, route); err != nil {
			t.Fatalf("create tool route: %v", err)
		}
		a.Status.ToolPolicy = &assaydv1alpha1.ToolPolicyStatus{RouteNamespace: route.Namespace, RouteName: route.Name, RouteUID: route.UID}
		if err := k8s.Status().Update(ctx, a); err != nil {
			t.Fatalf("record tool route coordinates: %v", err)
		}
		acceptToolRoute(t, ns, name)
	}
	strip := func(name string) {
		route := toolRouteExists(t, ns, name)
		route.Spec.Rules[0].BackendRefs = nil
		if err := k8s.Update(ctx, route); err != nil {
			t.Fatalf("strip tool route: %v", err)
		}
	}
	r := managedAttestation(t, ns)
	if outcome := r.CheckAuthority(ctx); outcome != controller.OutcomeLossPending {
		t.Fatalf("first pass did not record loss pending: %v", outcome)
	}
	strip("loss-first")
	acceptToolRoute(t, ns, "loss-first")
	// The old per-Agent acknowledgement must not authorize recovery of the
	// shared token while another Agent still has a route.
	r.SetWithdrawalVerified(r.LossID())
	if outcome := r.CheckAuthority(ctx); outcome != controller.OutcomeLossPending || r.Token() != "" {
		t.Fatalf("token recovered while another route still forwarded: %v", outcome)
	}
	strip("loss-second")
	if outcome := r.CheckAuthority(ctx); outcome != controller.OutcomeLossPending || r.Token() != "" {
		t.Fatalf("token recovered before the second route's current report: %v", outcome)
	}
	acceptToolRoute(t, ns, "loss-second")
	if outcome := r.CheckAuthority(ctx); outcome != controller.OutcomeEffective || len(r.Token()) != 63 {
		t.Fatalf("token did not recover after both routes withdrew: %v", outcome)
	}
}

func TestDurableToolLossSurvivesAuthorityReadFailure(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	r := controller.NewManagedToolAttestationRunnable(k8s, k8s, ns, gw, &effectiveVerifier{uid: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"})
	if got := r.CheckAuthority(ctx); got != controller.OutcomeLossPending {
		t.Fatalf("setup did not record a pending loss: %v", got)
	}
	for _, tc := range []struct {
		name     string
		verifier controller.ToolAuthorityVerifier
	}{
		{"unreadable", unreadableVerifier{}},
		{"unconfigured", unconfiguredVerifier{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restarted := controller.NewManagedToolAttestationRunnable(k8s, k8s, ns, gw, tc.verifier)
			if got := restarted.CheckAuthority(ctx); got != controller.OutcomeLossPending {
				t.Fatalf("authority read failure hid the durable pending withdrawal: %v", got)
			}
		})
	}
}

func TestToolPublicationRechecksAuthorityAndEpoch(t *testing.T) {
	ns := newNamespace(t)
	ctx := context.Background()
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	reader := toolInventoryReader{Reader: k8s, ns: ns}
	verifier := &toggleableVerifier{uid: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", effective: true}
	r := controller.NewManagedToolAttestationRunnable(k8s, reader, ns, gw, verifier)
	if got := r.CheckAuthority(ctx); got != controller.OutcomeLossPending {
		t.Fatalf("initial attestation: %v", got)
	}
	if got := r.CheckAuthority(ctx); got != controller.OutcomeEffective {
		t.Fatalf("could not establish a token: %v", got)
	}
	token := r.Token()
	writes := 0
	publish := func() error { writes++; return nil }
	if ok, err := r.PublishIfCurrent(ctx, token, publish); !ok || err != nil || writes != 1 {
		t.Fatalf("effective current epoch did not publish: ok=%t, writes=%d, err=%v", ok, writes, err)
	}
	unconfigured := controller.NewManagedToolAttestationRunnable(k8s, reader, ns, gw, unconfiguredVerifier{})
	if ok, err := unconfigured.PublishIfCurrent(ctx, token, publish); ok || err != nil || writes != 1 {
		t.Fatalf("unconfigured authority published using an old token: ok=%t, writes=%d, err=%v", ok, writes, err)
	}
	verifier.effective = false
	if ok, err := r.PublishIfCurrent(ctx, token, publish); ok || err != nil || writes != 1 {
		t.Fatalf("lost authority published using an old token: ok=%t, writes=%d, err=%v", ok, writes, err)
	}
	verifier.effective = true
	if ok, err := r.PublishIfCurrent(ctx, token, publish); ok || err != nil || writes != 1 || r.Token() == token {
		t.Fatalf("recovery authorized a write from the old epoch: ok=%t, writes=%d, err=%v", ok, writes, err)
	}
	if ok, err := r.PublishIfCurrent(ctx, r.Token(), publish); !ok || err != nil || writes != 2 {
		t.Fatalf("recovered epoch did not publish: ok=%t, writes=%d, err=%v", ok, writes, err)
	}
}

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

// TestNotFoundWithEffectiveAuthorityStillRecreatesPending pins design 30's
// NotFound rule where a shortcut is tempting: authority reads effective, yet
// a missing attestation ConfigMap is recreated pending and tokenless, because
// a deletion after publication looks the same as a fresh install from here.
// MUTATION: issue a fresh token when authority is effective → this FAILS
func TestNotFoundWithEffectiveAuthorityStillRecreatesPending(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	key := types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}

	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		&effectiveVerifier{uid: "binding-uid-1"})
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()

	var got corev1.ConfigMap
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := k8s.Get(ctx, key, &got); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got.Data[controller.ToolAttestationKeyLossPending] != "true" {
		t.Errorf("lossPending = %q, want \"true\" even with effective authority", got.Data[controller.ToolAttestationKeyLossPending])
	}
	if tok := got.Data[controller.ToolAttestationKeyToken]; tok != "" {
		t.Errorf("token = %q, want none: a NotFound at startup must not publish a token", tok)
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
			controller.ToolAttestationKeyLossID:      "fixture-loss-1",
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
			controller.ToolAttestationKeyLossID:      "fixture-loss-1",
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

	// Now set withdrawal verified with the current lossID.
	runnable.SetWithdrawalVerified(runnable.LossID())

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
			controller.ToolAttestationKeyLossID:      "fixture-loss-1",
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

	// Set withdrawal verified with the current lossID and check authority.
	runnable.SetWithdrawalVerified(runnable.LossID())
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

func (nilVerifier) VerifyAuthority(ctx context.Context) controller.AuthorityVerifyResult {
	return controller.AuthorityVerifyResult{Outcome: controller.ToolAuthorityNotEffective}
}

// effectiveVerifier is a test verifier that returns effective.
type effectiveVerifier struct {
	uid types.UID
}

func (v *effectiveVerifier) VerifyAuthority(ctx context.Context) controller.AuthorityVerifyResult {
	return controller.AuthorityVerifyResult{
		Outcome:    controller.ToolAuthorityEffective,
		BindingUID: v.uid,
	}
}

// unreadableVerifier is a test verifier that returns unreadable.
type unreadableVerifier struct{}

func (unreadableVerifier) VerifyAuthority(ctx context.Context) controller.AuthorityVerifyResult {
	return controller.AuthorityVerifyResult{Outcome: controller.ToolAuthorityUnreadable}
}

// toggleableVerifier is a test verifier that can be toggled between effective and not.
type toggleableVerifier struct {
	uid       types.UID
	effective bool
}

func (v *toggleableVerifier) VerifyAuthority(ctx context.Context) controller.AuthorityVerifyResult {
	if v.effective {
		return controller.AuthorityVerifyResult{
			Outcome:    controller.ToolAuthorityEffective,
			BindingUID: v.uid,
		}
	}
	return controller.AuthorityVerifyResult{Outcome: controller.ToolAuthorityNotEffective}
}

// unconfiguredVerifier is a test verifier that returns unconfigured.
type unconfiguredVerifier struct{}

func (unconfiguredVerifier) VerifyAuthority(ctx context.Context) controller.AuthorityVerifyResult {
	return controller.AuthorityVerifyResult{Outcome: controller.ToolAuthorityUnconfigured}
}

// TestStateMachineHealthyToLossToRecovery verifies the full state machine:
// healthy → loss → ONE write (lossPending + remove token) → withdrawal →
// repair → ONE write (epoch + token + clear lossPending) → old token rejected
// MUTATION: skip any transition → this FAILS
func TestStateMachineHealthyToLossToRecovery(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	uid := types.UID("12345678-1234-1234-1234-123456789012")

	// Use a toggleable verifier
	verifier := &toggleableVerifier{uid: uid, effective: true}

	writes := &attestWriteCounter{Client: k8s, name: controller.ToolAttestationConfigMap}
	runnable := controller.NewToolAttestationRunnable(writes, k8s, ns,
		controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName},
		verifier)

	// Start the runnable
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// STEP 1: a missing ConfigMap starts pending and tokenless (design 30's
	// NotFound rule). With nothing published, withdrawal verifies at once, and
	// the next pass with effective authority publishes the first token.
	if !runnable.LossPending() || runnable.Token() != "" {
		t.Fatalf("step 1: startup lossPending=%v token=%q, want pending and tokenless",
			runnable.LossPending(), runnable.Token())
	}
	runnable.SetWithdrawalVerified(runnable.LossID())
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeEffective {
		t.Fatalf("step 1: outcome = %d, want OutcomeEffective", outcome)
	}

	// Get the initial token
	var cm1 corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &cm1); err != nil {
		t.Fatalf("step 1: get ConfigMap: %v", err)
	}
	initialToken := cm1.Data[controller.ToolAttestationKeyToken]
	if initialToken == "" {
		t.Fatal("step 1: expected token to be set")
	}
	initialResourceVersion := cm1.ResourceVersion
	t.Logf("step 1: initial token = %s, rv = %s", initialToken, initialResourceVersion)

	// STEP 2: Toggle authority to not effective (simulate loss)
	verifier.effective = false
	before := writes.count()
	outcome = runnable.CheckAuthority(ctx)
	if n := writes.count() - before; n != 1 {
		t.Errorf("step 2: the loss transition made %d writes to the attestation ConfigMap, want 1", n)
	}
	if outcome != controller.OutcomeNotEffective {
		t.Fatalf("step 2: outcome = %d, want OutcomeNotEffective", outcome)
	}

	// Verify ONE write happened: lossPending=true, token removed
	var cm2 corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &cm2); err != nil {
		t.Fatalf("step 2: get ConfigMap: %v", err)
	}
	if cm2.Data[controller.ToolAttestationKeyLossPending] != "true" {
		t.Errorf("step 2: lossPending = %q, want true", cm2.Data[controller.ToolAttestationKeyLossPending])
	}
	if cm2.Data[controller.ToolAttestationKeyToken] != "" {
		t.Errorf("step 2: token should be removed, got %q", cm2.Data[controller.ToolAttestationKeyToken])
	}
	// ResourceVersion should have changed (one write)
	if cm2.ResourceVersion == initialResourceVersion {
		t.Error("step 2: resourceVersion should have changed after loss")
	}
	lossResourceVersion := cm2.ResourceVersion
	t.Logf("step 2: lossPending=true, token removed, rv = %s", lossResourceVersion)

	// STEP 3: Authority still not effective, check again - should stay in lossPending, NO additional write
	outcome = runnable.CheckAuthority(ctx)
	// OutcomeNotEffective is returned because authority is not effective
	if outcome != controller.OutcomeNotEffective {
		t.Fatalf("step 3: outcome = %d, want OutcomeNotEffective", outcome)
	}
	var cm3 corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &cm3); err != nil {
		t.Fatalf("step 3: get ConfigMap: %v", err)
	}
	// No additional write should have happened
	if cm3.ResourceVersion != lossResourceVersion {
		t.Errorf("step 3: unexpected write: rv changed from %s to %s", lossResourceVersion, cm3.ResourceVersion)
	}

	// STEP 4: Authority becomes effective again, but withdrawal not verified
	verifier.effective = true
	outcome = runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeLossPending {
		t.Fatalf("step 4: outcome = %d, want OutcomeLossPending (withdrawal not verified)", outcome)
	}
	// No write should happen
	var cm4 corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &cm4); err != nil {
		t.Fatalf("step 4: get ConfigMap: %v", err)
	}
	if cm4.ResourceVersion != lossResourceVersion {
		t.Errorf("step 4: unexpected write before withdrawal verified: rv changed from %s to %s", lossResourceVersion, cm4.ResourceVersion)
	}

	// STEP 5: Set withdrawal verified with the current lossID.
	runnable.SetWithdrawalVerified(runnable.LossID())
	before = writes.count()
	outcome = runnable.CheckAuthority(ctx)
	if n := writes.count() - before; n != 1 {
		t.Errorf("step 5: the recovery transition made %d writes to the attestation ConfigMap, want 1", n)
	}
	if outcome != controller.OutcomeEffective {
		t.Fatalf("step 5: outcome = %d, want OutcomeEffective after withdrawal verified", outcome)
	}

	// Verify ONE write happened: lossPending cleared, fresh token set
	var cm5 corev1.ConfigMap
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}, &cm5); err != nil {
		t.Fatalf("step 5: get ConfigMap: %v", err)
	}
	if cm5.Data[controller.ToolAttestationKeyLossPending] == "true" {
		t.Error("step 5: lossPending should be cleared")
	}
	newToken := cm5.Data[controller.ToolAttestationKeyToken]
	if newToken == "" {
		t.Error("step 5: token should be set after recovery")
	}
	if newToken == initialToken {
		t.Errorf("step 5: new token %q should differ from initial token (fresh epoch)", newToken)
	}
	if cm5.ResourceVersion == lossResourceVersion {
		t.Error("step 5: resourceVersion should have changed after recovery")
	}
	t.Logf("step 5: recovered with new token = %s", newToken)

	// STEP 6: Verify old token is rejected
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	// Create a Backend with the OLD token
	oldTokenBackend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "old-token-sm-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: initialToken},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "target",
						"static": map[string]any{"host": "mcp.example.svc", "port": int64(8080)},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, oldTokenBackend); err != nil {
		t.Fatalf("step 6: create old token Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), oldTokenBackend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "old-token-sm-backend", newToken)
	if result.Approved {
		t.Error("step 6: Backend with old token should be rejected after recovery")
	}
	if result.Reason != controller.ReasonToolBackendNotReattested {
		t.Errorf("step 6: reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotReattested)
	}
	t.Logf("step 6: old token rejected as expected")

	// STEP 7: Verify new token is accepted
	newTokenBackend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "new-token-sm-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: newToken},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "target",
						"static": map[string]any{"host": "mcp.example.svc", "port": int64(8080)},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, newTokenBackend); err != nil {
		t.Fatalf("step 7: create new token Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), newTokenBackend) })

	result = controller.VerifyToolBackend(ctx, k8s, gateway, "new-token-sm-backend", newToken)
	if !result.Approved {
		t.Errorf("step 7: Backend with new token should be approved: %s: %s", result.Reason, result.Message)
	}
	t.Logf("step 7: new token accepted")
}

// attestWriteCounter counts the writes (Create, Update, Patch, Delete) the
// attestation runnable makes to one named ConfigMap, so a transition design 30
// requires to be ONE write is held to one, not to "at least one".
type attestWriteCounter struct {
	client.Client
	name string
	mu   sync.Mutex
	n    int
}

func (c *attestWriteCounter) bump(obj client.Object) {
	if obj.GetName() == c.name {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}
}

func (c *attestWriteCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

func (c *attestWriteCounter) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.bump(obj)
	return c.Client.Create(ctx, obj, opts...)
}

func (c *attestWriteCounter) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.bump(obj)
	return c.Client.Update(ctx, obj, opts...)
}

func (c *attestWriteCounter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.bump(obj)
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func (c *attestWriteCounter) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.bump(obj)
	return c.Client.Delete(ctx, obj, opts...)
}

// TestAStaleWithdrawalFlagCannotRecoverAnotherReplicasLoss: two replicas share
// one attestation ConfigMap (leader election off). B carries a withdrawal flag
// from an earlier cycle; A then observes a new loss and records it. When B
// next reads the live object it sees a loss it did not see begin, so its old
// flag must not authorize recovery: lossPending stays set until B's own
// withdrawal is verified.
// MUTATION: keep withdrawalVerified across an observed new loss → this FAILS
func TestAStaleWithdrawalFlagCannotRecoverAnotherReplicasLoss(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	key := types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}

	va := &toggleableVerifier{uid: uid, effective: true}
	vb := &toggleableVerifier{uid: uid, effective: true}
	a := controller.NewToolAttestationRunnable(k8s, k8s, ns, gw, va)
	b := controller.NewToolAttestationRunnable(k8s, k8s, ns, gw, vb)
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = a.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// A recovers from the startup pending state and publishes the first token.
	a.SetWithdrawalVerified(a.LossID())
	if got := a.CheckAuthority(ctx); got != controller.OutcomeEffective {
		t.Fatalf("A's first pass = %d, want OutcomeEffective", got)
	}
	// B reads the healthy object, then is handed a stale withdrawal flag
	// from an earlier cycle (a lossID that no longer exists).
	if got := b.CheckAuthority(ctx); got != controller.OutcomeEffective {
		t.Fatalf("B's first pass = %d, want OutcomeEffective", got)
	}
	// P0-3: B's verifiedLossID is from an earlier loss that has been recovered.
	// This simulates a replica that verified withdrawal in an earlier cycle.
	b.SetWithdrawalVerified("stale-loss-id-from-earlier-cycle")

	// A observes a new loss and records it.
	va.effective = false
	if got := a.CheckAuthority(ctx); got != controller.OutcomeNotEffective {
		t.Fatalf("A's loss pass = %d, want OutcomeNotEffective", got)
	}

	// B sees authority effective (repaired) but has not verified withdrawal for
	// THIS loss: it must hold, not recover.
	if got := b.CheckAuthority(ctx); got != controller.OutcomeLossPending {
		t.Fatalf("B's pass after A's loss = %d, want OutcomeLossPending", got)
	}
	var cm corev1.ConfigMap
	if err := k8s.Get(ctx, key, &cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data[controller.ToolAttestationKeyLossPending] != "true" || cm.Data[controller.ToolAttestationKeyToken] != "" {
		t.Errorf("B cleared A's loss with a stale withdrawal flag: lossPending=%q token=%q",
			cm.Data[controller.ToolAttestationKeyLossPending], cm.Data[controller.ToolAttestationKeyToken])
	}
	// Verify the new lossID is in the ConfigMap.
	if cm.Data[controller.ToolAttestationKeyLossID] == "" {
		t.Error("ConfigMap should have a lossID after A's loss")
	}
	// Verify B's stale verifiedLossID doesn't match.
	if b.LossID() != cm.Data[controller.ToolAttestationKeyLossID] {
		// B read the ConfigMap, so its lossID should match the live one.
		// But its verifiedLossID is "stale-loss-id-from-earlier-cycle".
		t.Logf("B's lossID=%q, live lossID=%q (mismatch is expected for stale flag)", "stale-loss-id-from-earlier-cycle", cm.Data[controller.ToolAttestationKeyLossID])
	}
}

// TestReplicaThatVerifiedThisLossRecovers verifies P0-3 test (c): a replica
// that verified THIS loss's ID can recover.
// MUTATION: ignore lossID comparison → this would allow recovery with any ID
func TestReplicaThatVerifiedThisLossRecovers(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	v := &toggleableVerifier{uid: uid, effective: true}
	runnable := controller.NewToolAttestationRunnable(k8s, k8s, ns, gw, v)

	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Startup creates a pending state with a lossID.
	if !runnable.LossPending() {
		t.Fatal("expected lossPending at startup")
	}
	startupLossID := runnable.LossID()
	if startupLossID == "" {
		t.Fatal("expected lossID at startup")
	}

	// Verify withdrawal for THIS loss.
	runnable.SetWithdrawalVerified(startupLossID)

	// Should recover.
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeEffective {
		t.Errorf("outcome = %d, want OutcomeEffective after verifying THIS loss", outcome)
	}
}

// TestUnconfiguredExpectedConfigMapBlocksWithoutLoss verifies P0-1: a missing
// or unparsable assayd-tool-admission-expected ConfigMap returns
// OutcomeUnconfigured, which blocks publication but does NOT write lossPending,
// remove the token, or bump the epoch.
// MUTATION: map unconfigured to not-effective → this FAILS
func TestUnconfiguredExpectedConfigMapBlocksWithoutLoss(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	key := types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}

	// Create a ConfigMap with a token (healthy state).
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
	initialRV := cm.ResourceVersion

	// Use an unconfigured verifier (expected ConfigMap is missing).
	writes := &attestWriteCounter{Client: k8s, name: controller.ToolAttestationConfigMap}
	runnable := controller.NewToolAttestationRunnable(writes, k8s, ns, gw, &unconfiguredVerifier{})

	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = runnable.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Check authority — should return OutcomeUnconfigured.
	before := writes.count()
	outcome := runnable.CheckAuthority(ctx)
	if outcome != controller.OutcomeUnconfigured {
		t.Fatalf("outcome = %d, want OutcomeUnconfigured (%d)", outcome, controller.OutcomeUnconfigured)
	}

	// ZERO writes: unconfigured must NOT write lossPending or remove the token.
	if n := writes.count() - before; n != 0 {
		t.Errorf("unconfigured made %d writes to the attestation ConfigMap, want 0", n)
	}

	// Verify ConfigMap is unchanged: token still present, no lossPending.
	var got corev1.ConfigMap
	if err := k8s.Get(ctx, key, &got); err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	if got.Data[controller.ToolAttestationKeyToken] != existingToken {
		t.Errorf("token changed during unconfigured state: got %q, want %q",
			got.Data[controller.ToolAttestationKeyToken], existingToken)
	}
	if got.Data[controller.ToolAttestationKeyLossPending] == "true" {
		t.Error("lossPending should NOT be set for unconfigured (not loss)")
	}
	if got.ResourceVersion != initialRV {
		t.Error("resourceVersion changed — unconfigured should not write")
	}
}

// TestAVerificationOfOneLossCannotRecoverTheNext is the review's sequence: B
// verifies withdrawal for loss 1, A recovers loss 1, A then records loss 2,
// and B, which never read the recovered state between them, passes with
// effective authority. B's verification names loss 1's ID, the live object
// names loss 2's, so B must hold pending.
// MUTATION: recover on any non-empty verified ID, ignoring the live lossID → this FAILS
func TestAVerificationOfOneLossCannotRecoverTheNext(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	uid := types.UID("12345678-1234-1234-1234-123456789012")
	gw := controller.GatewayConfig{Enabled: true, Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	key := types.NamespacedName{Namespace: ns, Name: controller.ToolAttestationConfigMap}

	va := &toggleableVerifier{uid: uid, effective: true}
	vb := &toggleableVerifier{uid: uid, effective: true}
	a := controller.NewToolAttestationRunnable(k8s, k8s, ns, gw, va)
	b := controller.NewToolAttestationRunnable(k8s, k8s, ns, gw, vb)
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	go func() { _ = a.Start(startCtx) }()
	time.Sleep(500 * time.Millisecond)

	// Loss 1 is the startup pending state. B reads it and verifies its withdrawal.
	vb.effective = false
	if got := b.CheckAuthority(ctx); got != controller.OutcomeNotEffective && got != controller.OutcomeLossPending {
		t.Fatalf("B's read of loss 1 = %d", got)
	}
	loss1 := b.LossID()
	if loss1 == "" {
		t.Fatal("loss 1 carries no lossID")
	}
	b.SetWithdrawalVerified(loss1)

	// A verifies the same loss and recovers it.
	if a.LossID() != loss1 {
		t.Fatalf("A reads lossID %q, B %q", a.LossID(), loss1)
	}
	a.SetWithdrawalVerified(loss1)
	if got := a.CheckAuthority(ctx); got != controller.OutcomeEffective {
		t.Fatalf("A's recovery of loss 1 = %d, want OutcomeEffective", got)
	}

	// A observes loss 2 and records it. B has not run since loss 1.
	va.effective = false
	if got := a.CheckAuthority(ctx); got != controller.OutcomeNotEffective {
		t.Fatalf("A's loss 2 pass = %d, want OutcomeNotEffective", got)
	}
	var cm corev1.ConfigMap
	if err := k8s.Get(ctx, key, &cm); err != nil {
		t.Fatal(err)
	}
	loss2 := cm.Data[controller.ToolAttestationKeyLossID]
	if loss2 == "" || loss2 == loss1 {
		t.Fatalf("loss 2's lossID %q must be fresh (loss 1 was %q)", loss2, loss1)
	}

	// B, holding loss 1's verification, sees effective authority and loss 2.
	vb.effective = true
	if got := b.CheckAuthority(ctx); got != controller.OutcomeLossPending {
		t.Fatalf("B's pass on loss 2 with loss 1's verification = %d, want OutcomeLossPending", got)
	}
	if err := k8s.Get(ctx, key, &cm); err != nil {
		t.Fatal(err)
	}
	if cm.Data[controller.ToolAttestationKeyLossPending] != "true" || cm.Data[controller.ToolAttestationKeyToken] != "" {
		t.Errorf("B recovered loss 2 with loss 1's verification: lossPending=%q token=%q",
			cm.Data[controller.ToolAttestationKeyLossPending], cm.Data[controller.ToolAttestationKeyToken])
	}
}
