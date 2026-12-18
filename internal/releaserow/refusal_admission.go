// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

const (
	admissionGroup      = "admissionregistration.k8s.io"
	admissionAPI        = admissionGroup + "/v1"
	admissionRoot       = "/apis/" + admissionAPI + "/"
	operatorNS          = "assayd-system"
	nsAPI               = "/api/v1/namespaces/"
	refusalNSBinding    = "assayd-run-binding-" + RefusalRunNamespace
	probePath           = "/apis/apps/v1/namespaces/" + RefusalRunNamespace + "/deployments?dryRun=All"
	probeName           = "a3-admission-probe"
	refusalFixtureImage = "ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21"
	probeWindow         = 30 * time.Second
	admissionMax        = 256 << 10
)

// PrepareWorkloadRefusalAdmission installs the scoped policy and proves the
// paired server dry runs, NOT the operator's workload refusal. The caller
// must already own and verify the v1.33.7 cluster, installed operator and
// original healthy sibling. request binds the relative request to that one
// verified private TLS endpoint and client identity, and returns the actual
// HTTP status, headers and unread response body even on non-2xx. It must not
// proxy, follow redirects, load ambient credentials, or reinterpret the reply.
// Both the request and its body read must honor the supplied request context.
//
// The returned callback is for WitnessWorkloadRefusal's lift, NOT failure
// cleanup. On all paths the caller retains custody of the disposable cluster,
// including when a write was attempted but its receipt was lost or invalid.
func PrepareWorkloadRefusalAdmission(ctx context.Context, sourceUID, runUID types.UID,
	request func(*http.Request) (*http.Response, error),
) (lift func(context.Context) error, err error) {
	return (refusalClock{now: time.Now, wait: waitRefusalPoll}).prepareWorkloadRefusalAdmission(ctx, sourceUID, runUID, request)
}

type refusalAdmission struct {
	clock             refusalClock
	sourceUID, runUID types.UID
	request           func(*http.Request) (*http.Response, error)
}

func (clock refusalClock) prepareWorkloadRefusalAdmission(ctx context.Context, sourceUID, runUID types.UID,
	request func(*http.Request) (*http.Response, error),
) (func(context.Context) error, error) {
	if sourceUID == "" || runUID == "" || sourceUID == runUID {
		return nil, fmt.Errorf("require original source and run Namespace UIDs")
	}
	return (refusalAdmission{clock, sourceUID, runUID, request}).prepare(ctx, refusalNamespaceBinding{})
}

// The composed slice already has a witness from the healthy sibling; do not
// re-baseline that witness at the admission substage boundary.
func (a refusalAdmission) prepare(ctx context.Context, original refusalNamespaceBinding) (func(context.Context) error, error) {
	clock := a.clock
	ctx, cancel := context.WithDeadline(ctx, clock.now().Add(time.Minute))
	defer cancel()
	nsBinding, err := a.namespaceBinding(ctx)
	if err != nil {
		return nil, err
	}
	if original.uid != "" && original != nsBinding {
		return nil, fmt.Errorf("run Namespace binding changed before admission setup")
	}
	policy, binding := refusalAdmissionObjects()
	if err := a.create(ctx, &policy); err != nil {
		return nil, err
	}
	if err := a.create(ctx, &binding); err != nil {
		return nil, err
	}
	if err := a.proveDryRuns(ctx); err != nil {
		return nil, err
	}
	recheck := func(ctx context.Context) (bindingRV, policyRV string, err error) {
		got, err := a.namespaceBinding(ctx)
		if err != nil {
			return "", "", err
		}
		if got != nsBinding {
			return "", "", fmt.Errorf("run Namespace binding changed")
		}
		bindingRV, err = a.current(ctx, binding)
		if err != nil {
			return "", "", err
		}
		policyRV, err = a.current(ctx, policy)
		return bindingRV, policyRV, err
	}
	if _, _, err := recheck(ctx); err != nil {
		return nil, err
	}
	if err := clock.check(ctx); err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithDeadline(ctx, clock.now().Add(probeWindow))
		defer cancel()
		bindingRV, policyRV, err := recheck(ctx)
		if err != nil {
			return err
		}
		if err := a.remove(ctx, binding, bindingRV); err != nil {
			return err
		}
		if err := a.remove(ctx, policy, policyRV); err != nil {
			return err
		}
		if err := a.absent(ctx, binding); err != nil {
			return err
		}
		if err := a.absent(ctx, policy); err != nil {
			return err
		}
		return clock.check(ctx)
	}, nil
}

type refusalNamespaceBinding struct {
	uid   types.UID
	nonce string
}

func (a refusalAdmission) namespaceBinding(ctx context.Context) (refusalNamespaceBinding, error) {
	if _, err := a.namespace(ctx, "source Namespace", RefusalAgentNamespace, a.sourceUID); err != nil {
		return refusalNamespaceBinding{}, err
	}
	run, err := a.namespace(ctx, "run Namespace", RefusalRunNamespace, a.runUID)
	if err != nil {
		return refusalNamespaceBinding{}, err
	}
	if run.Labels["kubernetes.io/metadata.name"] != RefusalRunNamespace {
		return refusalNamespaceBinding{}, fmt.Errorf("unexpected run Namespace selector label")
	}
	return a.readNamespaceBinding(ctx, run.Annotations["assayd.dev/binding-nonce"])
}

func (a refusalAdmission) namespace(ctx context.Context, stage, name string, uid types.UID) (corev1.Namespace, error) {
	var live corev1.Namespace
	if err := a.read(ctx, stage, nsAPI+name, &live); err != nil {
		return live, err
	}
	if !activeFixtureNamespace(live, name, uid) {
		return live, fmt.Errorf("unexpected %s identity", stage)
	}
	return live, nil
}

func (a refusalAdmission) readNamespaceBinding(ctx context.Context, nonce string) (refusalNamespaceBinding, error) {
	var cm corev1.ConfigMap
	if err := a.read(ctx, "run Namespace binding", nsAPI+operatorNS+"/configmaps/"+refusalNSBinding, &cm); err != nil {
		return refusalNamespaceBinding{}, err
	}
	data := cm.Data
	if cm.APIVersion != "v1" || cm.Kind != "ConfigMap" || !refusalObjectIdentity(cm.ObjectMeta, operatorNS, refusalNSBinding, cm.UID) ||
		data["schemaVersion"] != "1" || data["state"] != "Bound" || data["sourceNamespace"] != RefusalAgentNamespace ||
		data["sourceNamespaceUID"] != string(a.sourceUID) || data["runNamespace"] != RefusalRunNamespace ||
		data["runNamespaceUID"] != string(a.runUID) || nonce == "" || data["nonce"] != nonce {
		return refusalNamespaceBinding{}, fmt.Errorf("unexpected run Namespace binding")
	}
	return refusalNamespaceBinding{cm.UID, nonce}, nil
}

func refusalObjectIdentity(m metav1.ObjectMeta, ns, name string, uid types.UID) bool {
	return m.Name == name && m.Namespace == ns && uid != "" && m.UID == uid && m.ResourceVersion != "" && m.DeletionTimestamp == nil
}

type refusalAdmissionObject struct {
	stage, resource string
	manifest        interface {
		runtime.Object
		metav1.Object
	}
	spec any
	uid  types.UID
}

func refusalAdmissionObjects() (refusalAdmissionObject, refusalAdmissionObject) {
	failure, match, scope, reason := admissionv1.Fail, admissionv1.Exact, admissionv1.NamespacedScope, metav1.StatusReasonForbidden
	policy := &admissionv1.ValidatingAdmissionPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: admissionAPI, Kind: "ValidatingAdmissionPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: RefusalPolicyName},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failure,
			MatchConstraints: &admissionv1.MatchResources{
				MatchPolicy:       &match,
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": RefusalRunNamespace}},
				ObjectSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"assayd.dev/agent": RefusalAgentName}},
				ResourceRules: []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
					Operations: []admissionv1.OperationType{admissionv1.Create},
					Rule:       admissionv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"}, Scope: &scope},
				}}},
			},
			Validations: []admissionv1.Validation{{Expression: "false", Message: RefusalPolicyMessage, Reason: &reason}},
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: admissionAPI, Kind: "ValidatingAdmissionPolicyBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: RefusalBindingName},
		Spec:       admissionv1.ValidatingAdmissionPolicyBindingSpec{PolicyName: RefusalPolicyName, ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny}},
	}
	return refusalAdmissionObject{"policy", "validatingadmissionpolicies", policy, policy.Spec, ""},
		refusalAdmissionObject{"binding", "validatingadmissionpolicybindings", binding, binding.Spec, ""}
}

func (o refusalAdmissionObject) path() string {
	return admissionRoot + o.resource + "/" + o.manifest.GetName()
}

func (o refusalAdmissionObject) decode(data []byte) (metav1.ObjectMeta, bool) {
	var wire struct {
		metav1.TypeMeta `json:",inline"`
		Metadata        metav1.ObjectMeta `json:"metadata"`
		Spec            any               `json:"spec"`
		Status          jsontext.Value    `json:"status"`
	}
	spec := reflect.New(reflect.TypeOf(o.spec)).Interface()
	wire.Spec = spec
	if json.Unmarshal(data, &wire, json.RejectUnknownMembers(true)) != nil || wire.Spec != spec || !reflect.DeepEqual(reflect.ValueOf(spec).Elem().Interface(), o.spec) {
		return metav1.ObjectMeta{}, false
	}
	uid := o.uid
	if uid == "" {
		uid = wire.Metadata.UID // Only the create receipt may supply a new UID.
	}
	return wire.Metadata, wire.GroupVersionKind() == o.manifest.GetObjectKind().GroupVersionKind() && wire.Metadata.Generation == 1 &&
		refusalObjectIdentity(wire.Metadata, "", o.manifest.GetName(), uid)
}

func (a refusalAdmission) create(ctx context.Context, o *refusalAdmissionObject) error {
	body, err := json.Marshal(o.manifest, json.OmitZeroStructFields(true))
	if err != nil {
		return fmt.Errorf("encode refusal %s", o.stage)
	}
	out, err := a.exchange(ctx, http.MethodPost, admissionRoot+o.resource, body)
	if err != nil {
		return fmt.Errorf("create refusal %s: %w", o.stage, err)
	}
	m, ok := o.decode(out.body)
	if out.code != http.StatusCreated || !ok {
		return fmt.Errorf("invalid refusal %s receipt", o.stage)
	}
	o.uid = m.UID
	return nil
}

func (a refusalAdmission) current(ctx context.Context, o refusalAdmissionObject) (string, error) {
	out, err := a.exchange(ctx, http.MethodGet, o.path(), nil)
	if err != nil {
		return "", fmt.Errorf("read refusal %s identity: %w", o.stage, err)
	}
	m, ok := o.decode(out.body)
	if out.code != http.StatusOK || !ok {
		return "", fmt.Errorf("unexpected refusal %s identity or spec", o.stage)
	}
	return m.ResourceVersion, nil
}

func (a refusalAdmission) remove(ctx context.Context, o refusalAdmissionObject, rv string) error {
	body, err := json.Marshal(&metav1.DeleteOptions{
		TypeMeta:      metav1.TypeMeta{APIVersion: "v1", Kind: "DeleteOptions"},
		Preconditions: &metav1.Preconditions{UID: &o.uid, ResourceVersion: &rv},
	}, json.OmitZeroStructFields(true))
	if err != nil {
		return fmt.Errorf("encode refusal %s delete preconditions", o.stage)
	}
	out, err := a.exchange(ctx, http.MethodDelete, o.path(), body)
	if err != nil {
		return fmt.Errorf("delete refusal %s: %w", o.stage, err)
	}
	if !out.status(http.StatusOK, metav1.Status{Status: metav1.StatusSuccess, Details: &metav1.StatusDetails{
		Name: o.manifest.GetName(), Group: admissionGroup, Kind: o.resource, UID: o.uid,
	}}) {
		return fmt.Errorf("delete refusal %s: invalid deletion receipt", o.stage)
	}
	return nil
}

func (a refusalAdmission) absent(ctx context.Context, o refusalAdmissionObject) error {
	out, err := a.exchange(ctx, http.MethodGet, o.path(), nil)
	if err != nil {
		return fmt.Errorf("prove refusal %s absent: %w", o.stage, err)
	}
	message := fmt.Sprintf("%s.%s %q not found", o.resource, admissionGroup, o.manifest.GetName())
	if !out.failure(http.StatusNotFound, metav1.StatusReasonNotFound, message, metav1.StatusDetails{
		Name: o.manifest.GetName(), Group: admissionGroup, Kind: o.resource,
	}) {
		return fmt.Errorf("prove refusal %s absent: no named NotFound", o.stage)
	}
	return nil
}

func (a refusalAdmission) proveDryRuns(ctx context.Context) error {
	ctx, cancel := context.WithDeadline(ctx, a.clock.now().Add(probeWindow))
	defer cancel()
	for {
		admitted, denied, err := a.dryRun(ctx, RefusalAgentName)
		if err != nil {
			return fmt.Errorf("matching dry run: %w", err)
		}
		if denied {
			break
		}
		if !admitted {
			return fmt.Errorf("matching dry run: no attributable Forbidden or admitted receipt")
		}
		if err := a.clock.pause(ctx); err != nil {
			return fmt.Errorf("matching dry run propagation: %w", err)
		}
	}
	admitted, _, err := a.dryRun(ctx, "healthy")
	if err != nil {
		return fmt.Errorf("nonmatching dry run: %w", err)
	}
	if !admitted {
		return fmt.Errorf("nonmatching dry run: no admitted Deployment receipt")
	}
	return a.clock.check(ctx)
}

// The v1.33.7 registry fills these system fields before dry-run storage
// copies, rather than persists, the admitted object.
var dryRunUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (a refusalAdmission) dryRun(ctx context.Context, agentLabel string) (admitted, denied bool, err error) {
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"app": probeName}}
	replicas := int32(0)
	probe := appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: probeName, Namespace: RefusalRunNamespace,
			Labels: map[string]string{"assayd.dev/agent": agentLabel}},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: selector, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: selector.MatchLabels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: refusalFixtureImage}}},
		}},
	}
	body, err := json.Marshal(&probe, json.OmitZeroStructFields(true))
	if err != nil {
		return false, false, fmt.Errorf("encode dry-run Deployment")
	}
	out, err := a.exchange(ctx, http.MethodPost, probePath, body)
	if err != nil {
		return false, false, err
	}
	if out.failure(http.StatusForbidden, metav1.StatusReasonForbidden, namedDeploymentRefusal(probeName), metav1.StatusDetails{
		Name: probeName, Group: "apps", Kind: "deployments", Causes: []metav1.StatusCause{{Message: namedRefusalCause()}},
	}) {
		return false, true, nil
	}
	var d appsv1.Deployment
	admitted = out.code == http.StatusCreated && json.Unmarshal(out.body, &d, json.RejectUnknownMembers(true)) == nil && d.TypeMeta == probe.TypeMeta &&
		d.Name == probeName && d.Namespace == RefusalRunNamespace && d.Generation == 1 && d.DeletionTimestamp == nil &&
		dryRunUID.MatchString(string(d.UID)) && !d.CreationTimestamp.IsZero() && d.ResourceVersion == "" &&
		d.Labels["assayd.dev/agent"] == agentLabel && d.Spec.Replicas != nil && *d.Spec.Replicas == replicas &&
		reflect.DeepEqual(d.Spec.Selector, selector) && d.Spec.Template.Labels["app"] == probeName && len(d.Spec.Template.Spec.Containers) == 1 &&
		d.Spec.Template.Spec.Containers[0].Name == "probe" && d.Spec.Template.Spec.Containers[0].Image == refusalFixtureImage
	return admitted, false, nil
}

type refusalAdmissionReply struct {
	body []byte
	code int
}

func (r refusalAdmissionReply) status(code int, want metav1.Status) bool {
	want.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
	var got metav1.Status
	return r.code == code && json.Unmarshal(r.body, &got, json.RejectUnknownMembers(true)) == nil && reflect.DeepEqual(got, want)
}

func (r refusalAdmissionReply) failure(code int, reason metav1.StatusReason, message string, details metav1.StatusDetails) bool {
	return r.status(code, metav1.Status{
		Status: metav1.StatusFailure, Code: int32(code), Reason: reason, Message: message, Details: &details,
	})
}

func (a refusalAdmission) exchange(ctx context.Context, method, path string, body []byte) (refusalAdmissionReply, error) {
	return a.exchangeMedia(ctx, method, path, body, "application/json")
}

func (a refusalAdmission) exchangeMedia(ctx context.Context, method, path string, body []byte, responseMedia string) (refusalAdmissionReply, error) {
	ctx, cancel := context.WithDeadline(ctx, a.clock.now().Add(refusalRead))
	defer cancel()
	if err := a.clock.check(ctx); err != nil {
		return refusalAdmissionReply{}, err
	}
	var input io.Reader
	if len(body) != 0 {
		input = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, path, input)
	if err != nil {
		return refusalAdmissionReply{}, fmt.Errorf("construct private API request")
	}
	// API GET negotiates the resource serializer before invoking PodLog's
	// getter. The log streamer then writes text/plain independently of that
	// negotiation; a request accepting only text/plain can get HTTP 406.
	req.Header.Set("Accept", "application/json")
	if len(body) != 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.request(req)
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if ctxErr := a.clock.check(ctx); ctxErr != nil {
		return refusalAdmissionReply{}, ctxErr
	}
	if err != nil || resp == nil || resp.Body == nil {
		return refusalAdmissionReply{}, fmt.Errorf("private API request failed")
	}
	if media := resp.Header.Values("Content-Type"); len(media) != 1 || media[0] != responseMedia {
		return refusalAdmissionReply{}, fmt.Errorf("private API response is not %s", responseMedia)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, admissionMax+1))
	if ctxErr := a.clock.check(ctx); ctxErr != nil {
		return refusalAdmissionReply{}, ctxErr
	}
	if err != nil {
		return refusalAdmissionReply{}, fmt.Errorf("read private API response failed")
	}
	if len(data) > admissionMax {
		return refusalAdmissionReply{}, fmt.Errorf("private API response exceeds limit")
	}
	return refusalAdmissionReply{body: data, code: resp.StatusCode}, nil
}

func (a refusalAdmission) read(ctx context.Context, stage, path string, dst any) error {
	out, err := a.exchange(ctx, http.MethodGet, path, nil)
	if err != nil {
		return fmt.Errorf("read %s: %w", stage, err)
	}
	if out.code != http.StatusOK || json.Unmarshal(out.body, dst) != nil {
		return fmt.Errorf("invalid %s read", stage)
	}
	return nil
}
