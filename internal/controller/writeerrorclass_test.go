// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestWriteErrorClass pins the classifier for write errors (design 03 A90, #155).
// Transients (Conflict, AlreadyExists, timeouts, server errors) return earlier
// via rejectedByAPIServer, so their arms would be unreachable from writeErrorClass.
func TestWriteErrorClass(t *testing.T) {
	for want, err := range map[string]error{
		"Invalid":      apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "test", nil),
		"Forbidden":    apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "test", errors.New("policy refused")),
		"Unauthorized": apierrors.NewUnauthorized("not logged in"),
		// HTTP code for other statuses - webhook denials default to 400.
		"HTTP 400": &apierrors.StatusError{ErrStatus: metav1.Status{Code: 400, Reason: metav1.StatusReasonBadRequest, Message: "bad request"}},
		// Use a custom code that isn't mapped to a known reason (418 I'm a teapot).
		"HTTP 418": &apierrors.StatusError{ErrStatus: metav1.Status{Code: 418, Reason: "CustomReason", Message: "I'm a teapot"}},
		// A transport error with no status falls back.
		"an error of another class": errors.New("connection reset"),
	} {
		if got := writeErrorClass(err); got != want {
			t.Errorf("writeErrorClass(%v) = %q, want %q", err, got, want)
		}
	}
}

// TestTransientsNeverReachWriteErrorClass verifies that transient errors
// return false from rejectedByAPIServer, so they never reach writeErrorClass.
func TestTransientsNeverReachWriteErrorClass(t *testing.T) {
	transients := []error{
		apierrors.NewConflict(schema.GroupResource{Group: "apps", Resource: "deployments"}, "test", errors.New("modified")),
		apierrors.NewAlreadyExists(schema.GroupResource{Group: "apps", Resource: "deployments"}, "test"),
		apierrors.NewServerTimeout(schema.GroupResource{Group: "apps", Resource: "deployments"}, "create", 1),
		apierrors.NewTimeoutError("slow", 1),
		apierrors.NewTooManyRequests("throttled", 1),
		apierrors.NewInternalError(errors.New("oops")),
		apierrors.NewServiceUnavailable("down"),
	}
	for _, err := range transients {
		if rejectedByAPIServer(err) {
			t.Errorf("rejectedByAPIServer(%v) = true, want false (transient)", err)
		}
	}
}
