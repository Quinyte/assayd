// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Design 30: tool destination authority and re-attestation.
//
// The operator keeps the attestation token in ConfigMap/<operator ns>/assayd-tool-attestation,
// writes `data.token` = `<binding UID>-<epoch>`, and uses `data.lossPending` to track
// observed loss of the admission authority.
//
// Three outcomes of the authority check:
// - Effective: publish as normal.
// - Unreadable (timeout, Forbidden, failed list): fail closed, report ToolAdmissionUnverifiable,
//   leave the epoch unchanged.
// - Observed not effective (absent, narrowed, wrong expression): in ONE write set
//   lossPending: "true" and remove data.token; block publication until withdrawal verified
//   and authority is effective; then write fresh epoch and token and clear lossPending.

const (
	// ToolAttestationConfigMap is the name of the ConfigMap the operator uses to
	// store the attestation token and loss-pending state (design 30).
	ToolAttestationConfigMap = "assayd-tool-attestation"

	// ToolAttestationKeyToken is the key for the attestation token in the ConfigMap.
	ToolAttestationKeyToken = "token"

	// ToolAttestationKeyLossPending is the key that marks pending withdrawal.
	ToolAttestationKeyLossPending = "lossPending"

	// epochLength is 26 lowercase unpadded base32 characters from 128 random bits.
	// 128 bits / 5 bits per base32 char = 25.6, rounded up to 26 characters.
	epochLength = 26
)

// Attestation outcomes (design 30).
const (
	// ReasonToolAdmissionUnverifiable: the admission binding is unreadable
	// (timeout, Forbidden, failed list). Fail closed, leave epoch unchanged.
	ReasonToolAdmissionUnverifiable = "ToolAdmissionUnverifiable"

	// ReasonToolAdmissionNotEffective: the admission binding is absent, narrowed,
	// not Deny, or has a different expression. Withdrawal must complete.
	ReasonToolAdmissionNotEffective = "ToolAdmissionNotEffective"

	// ReasonToolBackendNotApproved: the Backend is missing, in the wrong namespace,
	// non-MCP, uses selector, uses backendRef, has >1 target, or uses Stateful routing.
	ReasonToolBackendNotApproved = "ToolBackendNotApproved"

	// ReasonToolBackendNotReattested: the Backend's label does not equal the current token.
	ReasonToolBackendNotReattested = "ToolBackendNotReattested"

	// ReasonToolBackendUnreadable: the Backend could not be read.
	ReasonToolBackendUnreadable = "ToolBackendUnreadable"
)

// ToolAttestationState is the in-memory state of the attestation runnable.
type ToolAttestationState struct {
	mu sync.RWMutex

	// token is the current full token: <binding UID>-<epoch>, or empty if lossPending.
	token string

	// bindingUID is the UID of the effective binding, or empty.
	bindingUID types.UID

	// epoch is the current epoch, persisted in the ConfigMap.
	epoch string

	// lossPending is true while withdrawal must be verified before recovery.
	lossPending bool

	// withdrawalVerified is set by the hook PR5 implements; while lossPending,
	// recovery blocks on this being true.
	withdrawalVerified bool

	// lastError is the most recent authority check error, for logging/conditions.
	lastError error

	// lastOutcome is the last authority check outcome for conditions.
	lastOutcome ToolAttestationOutcome
}

// ToolAttestationOutcome is the result of an authority check.
type ToolAttestationOutcome int

const (
	// OutcomeEffective: the authority is effective, publication may proceed.
	OutcomeEffective ToolAttestationOutcome = iota

	// OutcomeUnreadable: the authority could not be read (timeout, Forbidden, etc.).
	OutcomeUnreadable

	// OutcomeNotEffective: the authority is absent or not in the expected shape.
	OutcomeNotEffective

	// OutcomeLossPending: an observed loss is pending withdrawal verification.
	OutcomeLossPending
)

// ToolAttestationRunnable is a leader-elected runnable that owns the attestation
// ConfigMap and verifies the admission authority on each pass.
type ToolAttestationRunnable struct {
	client.Client
	uncached          client.Reader
	operatorNamespace string
	gateway           GatewayConfig

	// authorityVerifier verifies the admission authority (VAPs and bindings).
	authorityVerifier ToolAuthorityVerifier

	// state is the in-memory attestation state.
	state ToolAttestationState
}

// ToolAuthorityVerifier is the interface for verifying tool admission authority.
// Implemented by toolauthority.go.
type ToolAuthorityVerifier interface {
	// VerifyAuthority checks whether the tool admission policies and bindings
	// are effective. Returns the binding UID on success.
	VerifyAuthority(ctx context.Context) (bindingUID types.UID, effective bool, err error)
}

// NewToolAttestationRunnable creates the attestation runnable.
func NewToolAttestationRunnable(c client.Client, uncached client.Reader,
	operatorNamespace string, gateway GatewayConfig, verifier ToolAuthorityVerifier) *ToolAttestationRunnable {
	return &ToolAttestationRunnable{
		Client:            c,
		uncached:          uncached,
		operatorNamespace: operatorNamespace,
		gateway:           gateway,
		authorityVerifier: verifier,
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
// The attestation runnable must run only on the leader.
func (r *ToolAttestationRunnable) NeedLeaderElection() bool {
	return true
}

// Start implements manager.Runnable. It runs until ctx is cancelled.
// On each pass it verifies the authority and updates the attestation state.
func (r *ToolAttestationRunnable) Start(ctx context.Context) error {
	log := log.FromContext(ctx).WithName("tool-attestation")
	log.Info("tool attestation runnable starting", "operatorNamespace", r.operatorNamespace)

	// Initialize: read or create the ConfigMap.
	if err := r.initialize(ctx); err != nil {
		log.Error(err, "failed to initialize tool attestation")
		// Don't return the error; the runnable should keep trying.
	}

	// Block until context is cancelled; the reconcile loop drives passes.
	<-ctx.Done()
	return nil
}

// initialize reads or creates the attestation ConfigMap and sets initial state.
func (r *ToolAttestationRunnable) initialize(ctx context.Context) error {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: r.operatorNamespace,
		Name:      ToolAttestationConfigMap,
	}

	err := r.uncached.Get(ctx, key, cm)
	if err == nil {
		// ConfigMap exists: load state from it.
		return r.loadStateFromConfigMap(cm)
	}

	if !apierrors.IsNotFound(err) {
		// Unreadable: fail closed but do not error out.
		r.state.mu.Lock()
		r.state.lastError = err
		r.state.lastOutcome = OutcomeUnreadable
		r.state.mu.Unlock()
		return err
	}

	// NotFound at startup: check if authority is effective. If so, we can
	// issue a fresh token because there's nothing to withdraw (this is a
	// fresh operator install or the ConfigMap was deleted after a clean stop).
	// If authority is not effective, create with lossPending.
	bindingUID, effective, verifyErr := r.authorityVerifier.VerifyAuthority(ctx)
	if verifyErr != nil || !effective {
		// Authority not effective or unreadable: start with lossPending.
		return r.recreateWithLossPending(ctx)
	}

	// Authority is effective: create with fresh token.
	return r.createWithFreshToken(ctx, bindingUID)
}

// loadStateFromConfigMap parses the ConfigMap and sets state.
func (r *ToolAttestationRunnable) loadStateFromConfigMap(cm *corev1.ConfigMap) error {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()

	r.state.lossPending = cm.Data[ToolAttestationKeyLossPending] == "true"
	r.state.token = cm.Data[ToolAttestationKeyToken]

	// Parse token to extract binding UID and epoch if present.
	if r.state.token != "" {
		uid, epoch, ok := parseToken(r.state.token)
		if ok {
			r.state.bindingUID = types.UID(uid)
			r.state.epoch = epoch
		}
	}

	if r.state.lossPending {
		r.state.lastOutcome = OutcomeLossPending
	} else if r.state.token != "" {
		r.state.lastOutcome = OutcomeEffective
	}

	return nil
}

// recreateWithLossPending creates the ConfigMap with lossPending=true and no token.
// Design 30: "If a live read returns NotFound for assayd-tool-attestation, discard
// cached attestation state, recreate it with data.lossPending: 'true' and no
// data.token, and block publication until the pending-loss recovery sequence completes."
func (r *ToolAttestationRunnable) recreateWithLossPending(ctx context.Context) error {
	r.state.mu.Lock()
	r.state.token = ""
	r.state.bindingUID = ""
	r.state.epoch = ""
	r.state.lossPending = true
	r.state.withdrawalVerified = false
	r.state.lastOutcome = OutcomeLossPending
	r.state.mu.Unlock()

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.operatorNamespace,
			Name:      ToolAttestationConfigMap,
		},
		Data: map[string]string{
			ToolAttestationKeyLossPending: "true",
		},
	}

	return r.Create(ctx, cm)
}

// createWithFreshToken creates the ConfigMap with a fresh token for the given binding.
// Called at startup when authority is effective and there's no existing ConfigMap.
func (r *ToolAttestationRunnable) createWithFreshToken(ctx context.Context, bindingUID types.UID) error {
	epoch, err := generateEpoch()
	if err != nil {
		return fmt.Errorf("generate epoch: %w", err)
	}
	token := string(bindingUID) + "-" + epoch

	r.state.mu.Lock()
	r.state.token = token
	r.state.bindingUID = bindingUID
	r.state.epoch = epoch
	r.state.lossPending = false
	r.state.withdrawalVerified = false
	r.state.lastOutcome = OutcomeEffective
	r.state.mu.Unlock()

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.operatorNamespace,
			Name:      ToolAttestationConfigMap,
		},
		Data: map[string]string{
			ToolAttestationKeyToken: token,
		},
	}

	return r.Create(ctx, cm)
}

// CheckAuthority verifies the admission authority and updates state accordingly.
// Called by the reconcile loop on each pass that involves tools.
func (r *ToolAttestationRunnable) CheckAuthority(ctx context.Context) ToolAttestationOutcome {
	log := log.FromContext(ctx).WithName("tool-attestation")

	// LIVE-read the ConfigMap every pass (design 30). The in-memory state may
	// be stale if another replica or manual edit changed the ConfigMap.
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: r.operatorNamespace,
		Name:      ToolAttestationConfigMap,
	}
	if err := r.uncached.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			// NotFound: recreate as pending only.
			if err := r.recreateWithLossPending(ctx); err != nil {
				log.Error(err, "failed to recreate ConfigMap with lossPending")
				r.state.mu.Lock()
				r.state.lastError = err
				r.state.lastOutcome = OutcomeUnreadable
				r.state.mu.Unlock()
				return OutcomeUnreadable
			}
			// After recreating, state is lossPending with no token.
			r.state.mu.Lock()
			r.state.lastOutcome = OutcomeLossPending
			r.state.mu.Unlock()
			return OutcomeLossPending
		}
		// Unreadable: fail closed.
		log.Error(err, "failed to read attestation ConfigMap")
		r.state.mu.Lock()
		r.state.lastError = err
		r.state.lastOutcome = OutcomeUnreadable
		r.state.mu.Unlock()
		return OutcomeUnreadable
	}

	// Update in-memory state from the live ConfigMap.
	_ = r.loadStateFromConfigMap(cm)

	// If lossPending and not yet verified, check if we can recover.
	r.state.mu.RLock()
	lossPending := r.state.lossPending
	withdrawalVerified := r.state.withdrawalVerified
	r.state.mu.RUnlock()

	// First, verify the authority.
	bindingUID, effective, err := r.authorityVerifier.VerifyAuthority(ctx)

	if err != nil {
		// Unreadable: fail closed, leave epoch unchanged.
		log.Error(err, "tool admission authority unreadable")
		r.state.mu.Lock()
		r.state.lastError = err
		r.state.lastOutcome = OutcomeUnreadable
		r.state.mu.Unlock()
		return OutcomeUnreadable
	}

	if !effective {
		// Not effective: if not already in lossPending, enter it.
		if !lossPending {
			if err := r.enterLossPending(ctx); err != nil {
				log.Error(err, "failed to enter loss-pending state")
				r.state.mu.Lock()
				r.state.lastError = err
				r.state.lastOutcome = OutcomeUnreadable
				r.state.mu.Unlock()
				return OutcomeUnreadable
			}
		}
		r.state.mu.Lock()
		r.state.lastOutcome = OutcomeNotEffective
		r.state.mu.Unlock()
		return OutcomeNotEffective
	}

	// Authority is effective. Can we recover from lossPending?
	if lossPending {
		if !withdrawalVerified {
			// Still waiting for PR5's withdrawal verification.
			r.state.mu.Lock()
			r.state.lastOutcome = OutcomeLossPending
			r.state.mu.Unlock()
			return OutcomeLossPending
		}
		// Withdrawal verified: recover with fresh epoch.
		if err := r.recover(ctx, bindingUID); err != nil {
			log.Error(err, "failed to recover from loss-pending")
			r.state.mu.Lock()
			r.state.lastError = err
			r.state.lastOutcome = OutcomeUnreadable
			r.state.mu.Unlock()
			return OutcomeUnreadable
		}
	} else {
		// Not lossPending: check if binding UID changed and update if needed.
		r.state.mu.RLock()
		currentUID := r.state.bindingUID
		currentToken := r.state.token
		r.state.mu.RUnlock()

		if currentUID != bindingUID || currentToken == "" {
			// New binding or no token: publish fresh token.
			if err := r.publishToken(ctx, bindingUID); err != nil {
				log.Error(err, "failed to publish token")
				r.state.mu.Lock()
				r.state.lastError = err
				r.state.lastOutcome = OutcomeUnreadable
				r.state.mu.Unlock()
				return OutcomeUnreadable
			}
		}
	}

	r.state.mu.Lock()
	r.state.lastError = nil
	r.state.lastOutcome = OutcomeEffective
	r.state.mu.Unlock()
	return OutcomeEffective
}

// enterLossPending atomically sets lossPending=true and removes the token.
// Design 30: "in ONE write to the ConfigMap, set data.lossPending: 'true' and
// remove data.token".
func (r *ToolAttestationRunnable) enterLossPending(ctx context.Context) error {
	log := log.FromContext(ctx).WithName("tool-attestation")

	// Read current ConfigMap for resourceVersion.
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: r.operatorNamespace,
		Name:      ToolAttestationConfigMap,
	}
	if err := r.uncached.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return r.recreateWithLossPending(ctx)
		}
		return err
	}

	// Prepare the update: set lossPending, remove token.
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[ToolAttestationKeyLossPending] = "true"
	delete(cm.Data, ToolAttestationKeyToken)

	// Update with resourceVersion precondition.
	if err := r.Update(ctx, cm); err != nil {
		return fmt.Errorf("enter loss-pending: %w", err)
	}

	log.Info("entered loss-pending state due to observed authority loss")

	r.state.mu.Lock()
	r.state.lossPending = true
	r.state.token = ""
	r.state.withdrawalVerified = false
	r.state.mu.Unlock()

	return nil
}

// recover clears lossPending and writes a fresh epoch and token in ONE write.
// Design 30: "once withdrawal is verified and authority is effective may one
// write persist a fresh epoch and token and clear lossPending".
func (r *ToolAttestationRunnable) recover(ctx context.Context, bindingUID types.UID) error {
	log := log.FromContext(ctx).WithName("tool-attestation")

	// Generate fresh epoch.
	epoch, err := generateEpoch()
	if err != nil {
		return err
	}
	token := formatToken(bindingUID, epoch)

	// Read current ConfigMap for resourceVersion.
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: r.operatorNamespace,
		Name:      ToolAttestationConfigMap,
	}
	if err := r.uncached.Get(ctx, key, cm); err != nil {
		return err
	}

	// Prepare the update: clear lossPending, set token.
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	delete(cm.Data, ToolAttestationKeyLossPending)
	cm.Data[ToolAttestationKeyToken] = token

	// Update with resourceVersion precondition.
	if err := r.Update(ctx, cm); err != nil {
		return fmt.Errorf("recover: %w", err)
	}

	log.Info("recovered from loss-pending state", "token", token)

	r.state.mu.Lock()
	r.state.lossPending = false
	r.state.token = token
	r.state.bindingUID = bindingUID
	r.state.epoch = epoch
	r.state.withdrawalVerified = false
	r.state.mu.Unlock()

	return nil
}

// publishToken writes a fresh token for the given binding UID.
// Called when authority is effective and either the binding UID changed or no token exists.
func (r *ToolAttestationRunnable) publishToken(ctx context.Context, bindingUID types.UID) error {
	log := log.FromContext(ctx).WithName("tool-attestation")

	epoch, err := generateEpoch()
	if err != nil {
		return err
	}
	token := formatToken(bindingUID, epoch)

	// Read current ConfigMap for resourceVersion.
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: r.operatorNamespace,
		Name:      ToolAttestationConfigMap,
	}
	if err := r.uncached.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			// Create the ConfigMap with the token.
			cm = &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: r.operatorNamespace,
					Name:      ToolAttestationConfigMap,
				},
				Data: map[string]string{
					ToolAttestationKeyToken: token,
				},
			}
			if err := r.Create(ctx, cm); err != nil {
				return fmt.Errorf("create attestation ConfigMap: %w", err)
			}
			log.Info("published attestation token", "token", token)
			r.state.mu.Lock()
			r.state.token = token
			r.state.bindingUID = bindingUID
			r.state.epoch = epoch
			r.state.mu.Unlock()
			return nil
		}
		return err
	}

	// Update existing ConfigMap.
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[ToolAttestationKeyToken] = token
	delete(cm.Data, ToolAttestationKeyLossPending)

	if err := r.Update(ctx, cm); err != nil {
		return fmt.Errorf("publish token: %w", err)
	}

	log.Info("published attestation token", "token", token)

	r.state.mu.Lock()
	r.state.token = token
	r.state.bindingUID = bindingUID
	r.state.epoch = epoch
	r.state.lossPending = false
	r.state.mu.Unlock()

	return nil
}

// SetWithdrawalVerified is the hook PR5 implements to signal that withdrawal is verified.
// Design 30: "expose the state and a hook or interface for 'withdrawal verified'
// that PR5 implements".
func (r *ToolAttestationRunnable) SetWithdrawalVerified(verified bool) {
	r.state.mu.Lock()
	r.state.withdrawalVerified = verified
	r.state.mu.Unlock()
}

// IsWithdrawalVerified returns whether withdrawal has been verified.
func (r *ToolAttestationRunnable) IsWithdrawalVerified() bool {
	r.state.mu.RLock()
	defer r.state.mu.RUnlock()
	return r.state.withdrawalVerified
}

// Token returns the current attestation token, or empty if lossPending.
func (r *ToolAttestationRunnable) Token() string {
	r.state.mu.RLock()
	defer r.state.mu.RUnlock()
	return r.state.token
}

// LossPending returns whether an observed loss is pending withdrawal verification.
func (r *ToolAttestationRunnable) LossPending() bool {
	r.state.mu.RLock()
	defer r.state.mu.RUnlock()
	return r.state.lossPending
}

// LastOutcome returns the last authority check outcome.
func (r *ToolAttestationRunnable) LastOutcome() ToolAttestationOutcome {
	r.state.mu.RLock()
	defer r.state.mu.RUnlock()
	return r.state.lastOutcome
}

// LastError returns the last authority check error.
func (r *ToolAttestationRunnable) LastError() error {
	r.state.mu.RLock()
	defer r.state.mu.RUnlock()
	return r.state.lastError
}

// generateEpoch generates a random epoch: 26 lowercase unpadded base32 characters
// from 128 random bits.
func generateEpoch() (string, error) {
	var b [16]byte // 128 bits
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	// Use lowercase base32 without padding.
	enc := base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)
	return enc.EncodeToString(b[:]), nil
}

// formatToken formats the full token: <binding UID>-<epoch>.
// Design 30: "the token is <binding UID>-<epoch>: the effective
// assayd-gateway-backends binding's UID (36 characters), a hyphen, and an epoch
// of 26 lowercase unpadded base32 characters".
func formatToken(bindingUID types.UID, epoch string) string {
	return string(bindingUID) + "-" + epoch
}

// parseToken parses a token into binding UID and epoch.
func parseToken(token string) (uid string, epoch string, ok bool) {
	// UID is 36 characters, then hyphen, then epoch.
	if len(token) != 36+1+epochLength {
		return "", "", false
	}
	if token[36] != '-' {
		return "", "", false
	}
	return token[:36], token[37:], true
}

// ErrLossPending is returned when an operation cannot proceed due to pending withdrawal.
var ErrLossPending = errors.New("tool admission authority loss pending withdrawal verification")
