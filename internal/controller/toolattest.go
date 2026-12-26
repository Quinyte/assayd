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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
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

// ToolAttester is the interface the AgentReconciler uses to check tool attestation
// and authority. The production implementation is ToolAttestationRunnable; tests
// inject a fake with controllable state.
type ToolAttester interface {
	// CheckAuthority verifies the admission authority and returns the outcome.
	CheckAuthority(ctx context.Context) ToolAttestationOutcome
	PublishIfCurrent(ctx context.Context, token string, publish func() error) (bool, error)
	// Token returns the current attestation token, or empty if lossPending or unconfigured.
	Token() string
}

const (
	// ToolAttestationConfigMap is the name of the ConfigMap the operator uses to
	// store the attestation token and loss-pending state (design 30).
	ToolAttestationConfigMap = "assayd-tool-attestation"

	// ToolAttestationKeyToken is the key for the attestation token in the ConfigMap.
	ToolAttestationKeyToken = "token"

	// ToolAttestationKeyLossPending is the key that marks pending withdrawal.
	ToolAttestationKeyLossPending = "lossPending"

	// ToolAttestationKeyLossID is the key for the loss ID that binds withdrawal
	// verification to a specific loss (P0-3). Written in the same update that
	// sets lossPending and removes the token; recovery requires the verified
	// ID to equal the live lossID.
	ToolAttestationKeyLossID = "lossID"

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

	// lossID is the ID of the current loss, written with lossPending. P0-3:
	// binds withdrawal verification to a specific loss, so a stale flag from an
	// earlier cycle cannot authorize recovery from a later loss.
	lossID string

	// verifiedLossID is the lossID that SetWithdrawalVerified was called with.
	// Recovery requires verifiedLossID == live lossID.
	verifiedLossID string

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

	// OutcomeUnconfigured: the expected ConfigMap is absent or unparsable.
	// Blocks publication but does NOT bump epoch or enter loss pending.
	OutcomeUnconfigured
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
	managedWithdrawal bool

	// authorityMu serializes local authority/loss transitions with the final
	// route publication write. The attestation ConfigMap's resource version
	// still fences updates against other processes.
	authorityMu sync.Mutex

	// state is the in-memory attestation state.
	state ToolAttestationState
}

// Compile-time check that ToolAttestationRunnable implements ToolAttester.
var _ ToolAttester = (*ToolAttestationRunnable)(nil)

// ToolAuthorityVerifier is the interface for verifying tool admission authority.
// Implemented by toolauthority.go.
type ToolAuthorityVerifier interface {
	// VerifyAuthority checks whether the tool admission policies and bindings
	// are effective. Returns a typed outcome plus the binding UID on success.
	VerifyAuthority(ctx context.Context) AuthorityVerifyResult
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

// NewManagedToolAttestationRunnable verifies withdrawal across the live Agent
// inventory. The operator uses this constructor; isolated authority tests
// can supply loss-specific acknowledgements through the lower-level one.
func NewManagedToolAttestationRunnable(c client.Client, uncached client.Reader,
	operatorNamespace string, gateway GatewayConfig, verifier ToolAuthorityVerifier) *ToolAttestationRunnable {
	r := NewToolAttestationRunnable(c, uncached, operatorNamespace, gateway, verifier)
	r.managedWithdrawal = true
	return r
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

	// Initialize under the same lock as checks: the Agent controller can
	// begin reconciling while this runnable starts.
	r.authorityMu.Lock()
	err := r.initialize(ctx)
	r.authorityMu.Unlock()
	if err != nil {
		log.Error(err, "failed to initialize tool attestation")
		// Don't return the error; the runnable should keep trying.
	}

	if !r.managedWithdrawal {
		<-ctx.Done()
		return nil
	}
	// A fresh install can have no Agents to drive a reconcile, and an empty
	// inventory is a valid withdrawal result. The leader must progress on
	// its own, including when the last Agent has just been deleted.
	r.CheckAuthority(ctx)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.CheckAuthority(ctx)
		}
	}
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

	// NotFound, at startup as on any pass, recreates the ConfigMap pending and
	// tokenless (design 30, Re-attestation). It is not treated as a fresh
	// install even when authority reads effective: a deletion after routes were
	// published looks the same from here, and the recovery sequence issues a
	// token only once withdrawal is verified, which on a real fresh install,
	// with nothing published, is immediate.
	return r.recreateWithLossPending(ctx)
}

// loadStateFromConfigMap parses the ConfigMap and sets state.
// P0-3: lossID binds withdrawal verification to a specific loss, so we no
// longer need the in-memory wasPending heuristic.
func (r *ToolAttestationRunnable) loadStateFromConfigMap(cm *corev1.ConfigMap) error {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()

	r.state.lossPending = cm.Data[ToolAttestationKeyLossPending] == "true"
	r.state.token = cm.Data[ToolAttestationKeyToken]
	r.state.lossID = cm.Data[ToolAttestationKeyLossID]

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
// P0-3: Also write a fresh lossID to bind withdrawal verification to this loss.
func (r *ToolAttestationRunnable) recreateWithLossPending(ctx context.Context) error {
	// Generate fresh lossID.
	lossID, err := generateLossID()
	if err != nil {
		return err
	}

	r.state.mu.Lock()
	r.state.token = ""
	r.state.bindingUID = ""
	r.state.epoch = ""
	r.state.lossPending = true
	r.state.lossID = lossID
	r.state.verifiedLossID = ""
	r.state.lastOutcome = OutcomeLossPending
	r.state.mu.Unlock()

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.operatorNamespace,
			Name:      ToolAttestationConfigMap,
		},
		Data: map[string]string{
			ToolAttestationKeyLossPending: "true",
			ToolAttestationKeyLossID:      lossID,
		},
	}

	return r.Create(ctx, cm)
}

// ErrConflict is returned when a ConfigMap update conflicts.
// The caller should re-read and re-decide.
var ErrConflict = errors.New("conflict: re-read and re-decide")

// ErrNotFound is returned when the ConfigMap is unexpectedly NotFound during an update.
// The caller should recreate with lossPending.
var ErrNotFound = errors.New("not found: recreate pending")

// CheckAuthority verifies the admission authority and updates state accordingly.
// Called by the reconcile loop on each pass that involves tools.
func (r *ToolAttestationRunnable) CheckAuthority(ctx context.Context) ToolAttestationOutcome {
	r.authorityMu.Lock()
	defer r.authorityMu.Unlock()
	return r.checkAuthority(ctx)
}

// PublishIfCurrent rechecks admission immediately before a forwarding write
// and does not allow a concurrent local check to record or recover a loss
// before that write finishes. publish must not re-enter the attester.
func (r *ToolAttestationRunnable) PublishIfCurrent(ctx context.Context, token string, publish func() error) (bool, error) {
	r.authorityMu.Lock()
	defer r.authorityMu.Unlock()
	if token == "" || r.checkAuthority(ctx) != OutcomeEffective || r.Token() != token {
		return false, nil
	}
	return true, publish()
}

// checkAuthority requires authorityMu to be held.
func (r *ToolAttestationRunnable) checkAuthority(ctx context.Context) ToolAttestationOutcome {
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

	// Decide from THIS pass's snapshot, the object any update below carries
	// the resourceVersion of. Reading lossPending and lossID back from shared
	// state would let an overlapping pass that loaded another loss swap them.
	lossPending := cm.Data[ToolAttestationKeyLossPending] == "true"
	lossID := cm.Data[ToolAttestationKeyLossID]
	r.state.mu.RLock()
	verifiedLossID := r.state.verifiedLossID
	r.state.mu.RUnlock()

	// First, verify the authority.
	result := r.authorityVerifier.VerifyAuthority(ctx)
	if lossPending && (result.Outcome == ToolAuthorityUnreadable || result.Outcome == ToolAuthorityUnconfigured) {
		// We already know that withdrawal is required. A read failure must
		// not stop that work, nor can it authorize a new epoch.
		r.state.mu.Lock()
		r.state.lastOutcome = OutcomeLossPending
		r.state.mu.Unlock()
		return OutcomeLossPending
	}

	switch result.Outcome {
	case ToolAuthorityUnreadable:
		// Unreadable: fail closed, leave epoch unchanged.
		log.Info("tool admission authority unreadable")
		r.state.mu.Lock()
		r.state.lastOutcome = OutcomeUnreadable
		r.state.mu.Unlock()
		return OutcomeUnreadable

	case ToolAuthorityUnconfigured:
		// P0-1: Unconfigured is distinct from loss. The expected ConfigMap is
		// absent or unparsable. Block publication but do NOT write lossPending,
		// do NOT remove token, do NOT bump epoch.
		log.Info("tool admission expected ConfigMap is unconfigured")
		r.state.mu.Lock()
		r.state.lastOutcome = OutcomeUnconfigured
		r.state.mu.Unlock()
		return OutcomeUnconfigured

	case ToolAuthorityNotEffective:
		// Not effective: if not already in lossPending, enter it.
		if !lossPending {
			if err := r.enterLossPending(ctx, cm); err != nil {
				if errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
					// Conflict or NotFound: re-read and re-decide on next pass.
					log.Info("conflict or not found during enterLossPending, will retry")
					r.state.mu.Lock()
					r.state.lastOutcome = OutcomeUnreadable
					r.state.mu.Unlock()
					return OutcomeUnreadable
				}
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

	bindingUID := result.BindingUID

	// Authority is effective. Can we recover from lossPending?
	if lossPending {
		// P0-3: Recovery requires verifiedLossID to match the live lossID.
		// A stale flag from an earlier loss cannot authorize recovery.
		verified := verifiedLossID != "" && verifiedLossID == lossID
		if r.managedWithdrawal && lossID != "" {
			var err error
			verified, err = r.allToolRoutesWithdrawn(ctx)
			if err != nil {
				log.Error(err, "cannot verify tool route withdrawal")
			}
		}
		if !verified {
			// A missing or stale report holds recovery for this loss.
			r.state.mu.Lock()
			r.state.lastOutcome = OutcomeLossPending
			r.state.mu.Unlock()
			return OutcomeLossPending
		}
		// Withdrawal verified for this loss: recover with fresh epoch.
		if err := r.recover(ctx, cm, bindingUID); err != nil {
			if errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
				// Conflict or NotFound: re-read and re-decide on next pass.
				log.Info("conflict or not found during recover, will retry")
				r.state.mu.Lock()
				r.state.lastOutcome = OutcomeUnreadable
				r.state.mu.Unlock()
				return OutcomeUnreadable
			}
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
			if err := r.publishToken(ctx, cm, bindingUID); err != nil {
				if errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
					// Conflict or NotFound: re-read and re-decide on next pass.
					log.Info("conflict or not found during publishToken, will retry")
					r.state.mu.Lock()
					r.state.lastOutcome = OutcomeUnreadable
					r.state.mu.Unlock()
					return OutcomeUnreadable
				}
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

// enterLossPending atomically sets lossPending=true, removes the token, and
// writes a fresh lossID.
// Design 30: "in ONE write to the ConfigMap, set data.lossPending: 'true' and
// remove data.token".
// P0-3: Also write data.lossID to bind withdrawal verification to this loss.
// Takes the ConfigMap that was already read; on conflict returns ErrConflict.
func (r *ToolAttestationRunnable) enterLossPending(ctx context.Context, cm *corev1.ConfigMap) error {
	log := log.FromContext(ctx).WithName("tool-attestation")

	// Generate fresh lossID.
	lossID, err := generateLossID()
	if err != nil {
		return err
	}

	// Make a copy to avoid mutating the original.
	cmCopy := cm.DeepCopy()

	// Prepare the update: set lossPending and lossID, remove token.
	if cmCopy.Data == nil {
		cmCopy.Data = make(map[string]string)
	}
	cmCopy.Data[ToolAttestationKeyLossPending] = "true"
	cmCopy.Data[ToolAttestationKeyLossID] = lossID
	delete(cmCopy.Data, ToolAttestationKeyToken)

	// Update with resourceVersion precondition.
	if err := r.Update(ctx, cmCopy); err != nil {
		if apierrors.IsConflict(err) {
			return ErrConflict
		}
		return fmt.Errorf("enter loss-pending: %w", err)
	}

	log.Info("entered loss-pending state due to observed authority loss", "lossID", lossID)

	r.state.mu.Lock()
	r.state.lossPending = true
	r.state.lossID = lossID
	r.state.token = ""
	r.state.verifiedLossID = ""
	r.state.mu.Unlock()

	return nil
}

// recover clears lossPending and lossID, and writes a fresh epoch and token in
// ONE write.
// Design 30: "once withdrawal is verified and authority is effective may one
// write persist a fresh epoch and token and clear lossPending".
// P0-3: Recovery's single write also removes lossID.
// Takes the ConfigMap that was already read; on conflict returns ErrConflict.
func (r *ToolAttestationRunnable) recover(ctx context.Context, cm *corev1.ConfigMap, bindingUID types.UID) error {
	log := log.FromContext(ctx).WithName("tool-attestation")

	// Generate fresh epoch.
	epoch, err := generateEpoch()
	if err != nil {
		return err
	}
	token := formatToken(bindingUID, epoch)

	// Make a copy to avoid mutating the original.
	cmCopy := cm.DeepCopy()

	// Prepare the update: clear lossPending and lossID, set token.
	if cmCopy.Data == nil {
		cmCopy.Data = make(map[string]string)
	}
	delete(cmCopy.Data, ToolAttestationKeyLossPending)
	delete(cmCopy.Data, ToolAttestationKeyLossID)
	cmCopy.Data[ToolAttestationKeyToken] = token

	// Update with resourceVersion precondition.
	if err := r.Update(ctx, cmCopy); err != nil {
		if apierrors.IsConflict(err) {
			return ErrConflict
		}
		return fmt.Errorf("recover: %w", err)
	}

	log.Info("recovered from loss-pending state", "token", token)

	r.state.mu.Lock()
	r.state.lossPending = false
	r.state.lossID = ""
	r.state.verifiedLossID = ""
	r.state.token = token
	r.state.bindingUID = bindingUID
	r.state.epoch = epoch
	r.state.mu.Unlock()

	return nil
}

// publishToken writes a fresh token for the given binding UID.
// Called when authority is effective and either the binding UID changed or no token exists.
// Takes the ConfigMap that was already read; on conflict returns ErrConflict.
func (r *ToolAttestationRunnable) publishToken(ctx context.Context, cm *corev1.ConfigMap, bindingUID types.UID) error {
	log := log.FromContext(ctx).WithName("tool-attestation")

	epoch, err := generateEpoch()
	if err != nil {
		return err
	}
	token := formatToken(bindingUID, epoch)

	// Make a copy to avoid mutating the original.
	cmCopy := cm.DeepCopy()

	// Update existing ConfigMap.
	if cmCopy.Data == nil {
		cmCopy.Data = make(map[string]string)
	}
	cmCopy.Data[ToolAttestationKeyToken] = token
	delete(cmCopy.Data, ToolAttestationKeyLossPending)

	if err := r.Update(ctx, cmCopy); err != nil {
		if apierrors.IsConflict(err) {
			return ErrConflict
		}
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

// allToolRoutesWithdrawn checks live publication coordinates across Agents,
// including coordinates in namespaces left over from a Gateway migration.
// A status tuple can confirm the stripped generation but cannot prove proxy
// acknowledgement. A missing report or any read failure blocks recovery.
func (r *ToolAttestationRunnable) allToolRoutesWithdrawn(ctx context.Context) (bool, error) {
	var agents assaydv1alpha1.AgentList
	if err := r.uncached.List(ctx, &agents); err != nil {
		return false, fmt.Errorf("list Agents for tool withdrawal: %w", err)
	}
	for i := range agents.Items {
		for _, prefix := range toolRecordPrefixes(&agents.Items[i].Status) {
			tp := toolRecord(&agents.Items[i].Status, prefix)
			if tp.RouteNamespace == "" || tp.RouteName == "" || tp.RouteUID == "" {
				return false, fmt.Errorf("cannot verify incomplete tool publication coordinates on Agent %s/%s", agents.Items[i].Namespace, agents.Items[i].Name)
			}
			key := client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.RouteName}
			var route gatewayv1.HTTPRoute
			if err := r.uncached.Get(ctx, key, &route); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return false, fmt.Errorf("read published tool route %s: %w", key, err)
			}
			if !ownsToolRoute(&agents.Items[i], tp, &route) {
				// The recorded route is gone. What took its name is not a
				// publication, and must not hold every Agent's tools.
				continue
			}
			if route.UID != tp.RouteUID || routePublished(&route) || !toolWithdrawalConfirmed(&route) {
				return false, nil
			}
		}
	}
	return true, nil
}

// SetWithdrawalVerified is the hook used by isolated authority tests to signal that withdrawal
// for a specific loss has been verified.
// Design 30: "expose the state and a hook or interface for 'withdrawal verified'
// that PR5 implements".
// P0-3: Takes the lossID it verified; recovery requires verifiedLossID == live lossID.
func (r *ToolAttestationRunnable) SetWithdrawalVerified(lossID string) {
	r.state.mu.Lock()
	r.state.verifiedLossID = lossID
	r.state.mu.Unlock()
}

// LossID returns the current loss ID, or empty if not in lossPending.
func (r *ToolAttestationRunnable) LossID() string {
	r.state.mu.RLock()
	defer r.state.mu.RUnlock()
	return r.state.lossID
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

// generateLossID generates a random loss ID using the same format as epoch.
// P0-3: Written with lossPending to bind withdrawal verification to a specific loss.
func generateLossID() (string, error) {
	return generateEpoch()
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
