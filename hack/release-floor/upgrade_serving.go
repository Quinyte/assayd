// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
)

type upgradeServingIdentity struct{ route, service, policy types.UID }

type upgradeServingPublication struct {
	identity                          upgradeServingIdentity
	routeGeneration, policyGeneration int64
}

func (r runner) upgradeServingPublication(ctx context.Context, gw controller.GatewayConfig, a assaydv1alpha1.Agent) (upgradeServingPublication, error) {
	var out upgradeServingPublication
	ns := controller.RunNamespaceName(a.Namespace)
	routeName, err := compiler.ServingRouteName(a.Name)
	if err != nil {
		return out, fmt.Errorf("name the upgrade Agent serving route: %w", err)
	}
	rev, active := a.Status.ActiveRevision, a.Status.ActiveRevisionDigest
	svcName := controller.WorkloadName(a.Name, rev)
	labels := map[string]string{
		controller.LabelAgent: a.Name, controller.LabelAgentNamespace: a.Namespace,
		controller.LabelAgentUID: string(a.UID), controller.LabelRevision: rev,
	}
	port := a.Spec.Runtime.Port // the reviewed fixture's unchanged active revision
	route, err := r.upgradeServingRoute(ctx, gw, ns, routeName, svcName, a, labels, port)
	if err != nil {
		return out, err
	}
	svc, err := r.upgradeServingService(ctx, ns, svcName, a, labels, port)
	if err != nil {
		return out, err
	}
	// The live Service must also be the UID recorded for this active digest,
	// not just something answering at the revision's predictable name.
	record := assaydv1alpha1.RevisionServiceRecord{Revision: rev, RevisionDigest: active, UID: svc.UID}
	var records int
	for _, candidate := range a.Status.RevisionServices {
		if candidate == record {
			records++
		}
	}
	if records != 1 {
		return out, fmt.Errorf("serving Service is not recorded for this Agent's active revision")
	}
	policy, err := r.upgradeServingPolicy(ctx, gw, ns, a)
	if err != nil {
		return out, err
	}
	return upgradeServingPublication{
		identity:        upgradeServingIdentity{route.UID, svc.UID, policy.GetUID()},
		routeGeneration: route.Generation, policyGeneration: policy.GetGeneration(),
	}, nil
}

func (r runner) upgradeServingRoute(ctx context.Context, gw controller.GatewayConfig, ns, name, service string,
	a assaydv1alpha1.Agent, labels map[string]string, port int32,
) (gatewayv1.HTTPRoute, error) {
	var route gatewayv1.HTTPRoute
	data, err := r.mcpKube(ctx, ns, "read A2A serving Route", readTimeout, nil, "get", "httproutes.gateway.networking.k8s.io/"+name, "-o", "json")
	if err != nil {
		return route, err
	}
	parent := gatewayv1.ParentReference{
		Group: new(gatewayv1.Group(gatewayv1.GroupName)), Kind: new(gatewayv1.Kind("Gateway")),
		Name: gatewayv1.ObjectName(gw.Name), Namespace: new(gatewayv1.Namespace(gw.Namespace)),
		SectionName: new(gatewayv1.SectionName(controller.GatewayListenerName)),
	}
	want := gatewayv1.HTTPRouteSpec{
		CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{parent}},
		Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(gw.Hostname(a.Name, a.Namespace))},
		Rules: []gatewayv1.HTTPRouteRule{{
			Matches: []gatewayv1.HTTPRouteMatch{{Path: &gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchPathPrefix), Value: new("/")}}},
			BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{
				BackendObjectReference: gatewayv1.BackendObjectReference{
					Group: new(gatewayv1.Group("")), Kind: new(gatewayv1.Kind("Service")),
					Name: gatewayv1.ObjectName(service), Port: new(gatewayv1.PortNumber(port)),
				},
				Weight: new(int32(100)),
			}}},
		}},
	}
	if json.Unmarshal(data, &route) != nil || route.APIVersion != gatewayv1.GroupName+"/v1" || route.Kind != "HTTPRoute" ||
		!mcpObjectMatches(route.ObjectMeta, ns, name, route.UID) || route.Generation <= 0 || !maps.Equal(route.Labels, labels) ||
		route.Annotations[controller.RevisionDigestAnnotation] != a.Status.ActiveRevisionDigest || !reflect.DeepEqual(route.Spec, want) ||
		!currentUpgradeServingRoute(route, parent) {
		return route, fmt.Errorf("unexpected A2A serving Route, active revision reference or Gateway attachment")
	}
	return route, nil
}

func currentUpgradeServingRoute(route gatewayv1.HTTPRoute, want gatewayv1.ParentReference) bool {
	if len(route.Status.Parents) != 1 {
		return false
	}
	p := route.Status.Parents[0]
	// agentgateway 1.8.1 omits sectionName in status. The spec above binds
	// the listener; a reported section must still agree with that listener.
	if p.ParentRef.Group == nil {
		p.ParentRef.Group = want.Group
	}
	if p.ParentRef.Kind == nil {
		p.ParentRef.Kind = want.Kind
	}
	if p.ParentRef.SectionName == nil {
		p.ParentRef.SectionName = want.SectionName
	}
	if string(p.ControllerName) != controller.AgentgatewayControllerName || !reflect.DeepEqual(p.ParentRef, want) {
		return false
	}
	for _, typ := range []string{"Accepted", "ResolvedRefs"} {
		c := meta.FindStatusCondition(p.Conditions, typ)
		if c == nil || c.ObservedGeneration != route.Generation || c.Status != metav1.ConditionTrue {
			return false
		}
	}
	return true
}

func (r runner) upgradeServingService(ctx context.Context, ns, name string, a assaydv1alpha1.Agent, labels map[string]string, port int32) (corev1.Service, error) {
	var service corev1.Service
	data, err := r.mcpKube(ctx, ns, "read A2A active-revision Service", readTimeout, nil, "get", "service/"+name, "-o", "json")
	if err != nil {
		return service, err
	}
	selector := map[string]string{controller.LabelAgent: a.Name, controller.LabelRevision: a.Status.ActiveRevision}
	servicePort := corev1.ServicePort{Name: controller.ServicePortName, Protocol: corev1.ProtocolTCP, Port: port, TargetPort: intstr.FromString(controller.ServicePortName)}
	if json.Unmarshal(data, &service) != nil || service.APIVersion != "v1" || service.Kind != "Service" ||
		!mcpObjectMatches(service.ObjectMeta, ns, name, service.UID) || !maps.Equal(service.Labels, labels) ||
		service.Annotations[controller.RevisionDigestAnnotation] != a.Status.ActiveRevisionDigest || !maps.Equal(service.Spec.Selector, selector) ||
		service.Spec.Type != corev1.ServiceTypeClusterIP || !mcpIPv4(service.Spec.ClusterIP) || service.Spec.PublishNotReadyAddresses ||
		service.Spec.InternalTrafficPolicy == nil || *service.Spec.InternalTrafficPolicy != corev1.ServiceInternalTrafficPolicyCluster ||
		len(service.Spec.Ports) != 1 || service.Spec.Ports[0] != servicePort {
		return service, fmt.Errorf("unexpected A2A active-revision Service or selector")
	}
	return service, nil
}

func (r runner) upgradeServingPolicy(ctx context.Context, gw controller.GatewayConfig, ns string, a assaydv1alpha1.Agent) (unstructured.Unstructured, error) {
	var policy unstructured.Unstructured
	want, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: a.Name, AgentNamespace: a.Namespace, AgentUID: a.UID, RunNamespace: ns})
	if err != nil {
		return policy, fmt.Errorf("compile expected A2A auth Policy: %w", err)
	}
	data, err := r.mcpKube(ctx, ns, "read attached A2A auth Policy", readTimeout, nil, "get", "agentgatewaypolicies.agentgateway.dev/"+want.GetName(), "-o", "json")
	if err != nil {
		return policy, err
	}
	// The Gateway-ancestor Accepted/Attached tuple is shared by auth and
	// tool policies; the compiler below independently binds the auth spec.
	if json.Unmarshal(data, &policy) != nil || !mcpUnstructuredMatches(policy, want.GetAPIVersion(), want.GetKind(), ns, want.GetName(), policy.GetUID()) ||
		!maps.Equal(policy.GetLabels(), want.GetLabels()) || !reflect.DeepEqual(policy.Object["spec"], want.Object["spec"]) ||
		controller.CheckToolPolicyStatus(&policy, gw) != controller.ToolPolicyConverged {
		return policy, fmt.Errorf("unexpected A2A auth Policy or Gateway attachment")
	}
	digest, err := compiler.Digest(&policy)
	if err != nil || a.Status.Auth.AppliedDigest != digest {
		return policy, fmt.Errorf("attached A2A auth Policy does not match the Agent's applied digest")
	}
	return policy, nil
}
