// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/Quinyte/assayd/internal/releaserow"
)

const (
	mcpFixtureName = "mcpserver"
	mcpRunSelector = "assayd.dev/a3-mcp-run"
	mcpPortName    = "mcp"
	mcpServicePort = 8080
	mcpAppProtocol = "agentgateway.dev/mcp"
	mcpClientName  = "assayd-mcp-direct"
	mcpClientImage = "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
)

const mcpEndpointTimeout = 2 * time.Minute

type mcpFloorInstall struct {
	consumer consumer
	path     pathA
	argv     []string
	operator string
	proxy    *mcpToolAgent
	smoke    *floorSmokeInputs
	upgrade  *upgradeInputs
}

func runFloorMCPDirect(ctx context.Context, dir, checkout, socket string, supervised bool) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	path, err := c.readPathA()
	if err != nil {
		return "", err
	}
	return runMCP(ctx, checkout, socket, supervised, &mcpFloorInstall{consumer: c, path: path, argv: argv})
}

func (r runner) exerciseMCPDirect(ctx context.Context, ns, ref, config string, afterDirect func(func(context.Context) error) (string, error)) (string, error) {
	labels := map[string]string{"app": mcpFixtureName, mcpRunSelector: r.name}
	deploy := appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: mcpFixtureName, Namespace: ns},
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					Containers: []corev1.Container{{
						Name: mcpFixtureName, Image: ref, ImagePullPolicy: corev1.PullNever,
						Ports: []corev1.ContainerPort{{Name: mcpPortName, ContainerPort: mcpServicePort}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(mcpServicePort)},
						}},
					}},
				},
			},
		},
	}
	service := corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: mcpFixtureName, Namespace: ns},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: labels, Ports: []corev1.ServicePort{{
			Name: mcpPortName, Protocol: corev1.ProtocolTCP, AppProtocol: new(mcpAppProtocol),
			Port: mcpServicePort, TargetPort: intstr.FromInt32(mcpServicePort),
		}}},
	}
	depUID, err := r.createMCPObject(ctx, "MCP Deployment", deploy.TypeMeta, deploy.ObjectMeta, &deploy)
	if err != nil {
		return "", err
	}
	svcUID, err := r.createMCPObject(ctx, "MCP Service", service.TypeMeta, service.ObjectMeta, &service)
	if err != nil {
		return "", err
	}
	// All fixture objects are confined to the owned cluster. Its existing
	// disposal proof, not name-based API deletes, settles interrupted writes.
	if _, err := r.mcpKube(ctx, ns, "roll out MCP Deployment", 130*time.Second, nil,
		"rollout", "status", "deployment/"+mcpFixtureName, "--timeout=120s"); err != nil {
		return "", err
	}
	pod, err := r.mcpFixturePod(ctx, ns, ref, config, depUID, labels)
	if err != nil {
		return "", err
	}
	serviceIP, err := r.checkMCPService(ctx, ns, svcUID, labels)
	if err != nil {
		return "", err
	}
	sliceUID, err := r.waitMCPEndpoint(ctx, ns, svcUID, pod)
	if err != nil {
		return "", err
	}
	if _, err := r.readyMCPClient(ctx, ns, mcpClientName); err != nil {
		return "", err
	}
	// The client's rollout may take time. Re-read against the original
	// binding on both sides of the RPCs, without waiting out drift. These
	// observations do not prove continuous or atomic routing.
	checkBinding := func(ctx context.Context) error {
		observed, err := r.mcpFixturePod(ctx, ns, ref, config, depUID, labels)
		if err != nil {
			return err
		}
		if observed.UID != pod.UID || observed.Status.PodIP != pod.Status.PodIP {
			return fmt.Errorf("fixture Pod identity changed")
		}
		ip, err := r.checkMCPService(ctx, ns, svcUID, labels)
		if err != nil {
			return err
		}
		if ip != serviceIP {
			return fmt.Errorf("fixture Service ClusterIP changed")
		}
		uid, err := r.readMCPEndpoint(ctx, ns, svcUID, observed)
		if err != nil {
			return err
		}
		if uid == "" {
			return fmt.Errorf("expected ready EndpointSlice")
		}
		if uid != sliceUID {
			return fmt.Errorf("ready EndpointSlice identity changed")
		}
		return nil
	}
	if err := checkBinding(ctx); err != nil {
		return "", fmt.Errorf("pre-probe MCP binding: %w", err)
	}
	direct, err := releaserow.DirectMCPControl(ctx, r.mcpCurl(ns, mcpClientName))
	if err != nil {
		return "", err
	}
	if err := checkBinding(ctx); err != nil {
		return "", fmt.Errorf("post-probe MCP binding: %w", err)
	}
	var additional string
	if afterDirect != nil {
		additional, err = afterDirect(checkBinding)
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("release floor: %s/%s rolled out; appProtocol=%s; one ready EndpointSlice target matched fixture imageID=%s before and after RPCs\n",
		ns, mcpFixtureName, mcpAppProtocol, config) + direct + additional, nil
}

func (r runner) mcpKube(ctx context.Context, ns, stage string, deadline time.Duration, stdin io.Reader, args ...string) ([]byte, error) {
	prefix := append(r.kubeArgs(deadline.String()), "-n", ns)
	out, err := r.mcpCommand(ctx, deadline, mcpOutputLimit, stdin, r.kubectl, append(prefix, args...)...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stage, err)
	}
	return out, nil
}

// Capture the UID of each successful CREATE, not of a preexisting object
// with the same name. Never log output, including partial create responses.
func (r runner) createMCPObject(ctx context.Context, stage string, kind metav1.TypeMeta, meta metav1.ObjectMeta, object any, opts ...json.Options) (types.UID, error) {
	manifest, err := json.Marshal(object, append([]json.Options{json.Deterministic(true)}, opts...)...)
	if err != nil {
		return "", fmt.Errorf("encode %s", stage)
	}
	out, err := r.mcpKube(ctx, meta.Namespace, "create "+stage, readTimeout, bytes.NewReader(manifest), "create", "-f", "-", "-o", "json")
	if err != nil {
		return "", err
	}
	var receipt metav1.PartialObjectMetadata
	if json.Unmarshal(out, &receipt) != nil || receipt.TypeMeta != kind || !mcpObjectMatches(receipt.ObjectMeta, meta.Namespace, meta.Name, receipt.UID) {
		return "", fmt.Errorf("invalid %s creation receipt", stage)
	}
	return receipt.UID, nil
}

func mcpObjectMatches(meta metav1.ObjectMeta, ns, name string, uid types.UID) bool {
	return uid != "" && meta.UID == uid && meta.Namespace == ns && meta.Name == name && meta.DeletionTimestamp == nil
}

func mcpControllerMatches(meta metav1.ObjectMeta, version, kind, name string, uid types.UID) bool {
	owner := metav1.GetControllerOfNoCopy(&meta)
	return owner != nil && owner.APIVersion == version && owner.Kind == kind && owner.Name == name && owner.UID == uid
}

func (r runner) mcpFixturePod(ctx context.Context, ns, ref, config string, depUID types.UID, labels map[string]string) (corev1.Pod, error) {
	var empty corev1.Pod
	out, err := r.mcpKube(ctx, ns, "read MCP Deployment", readTimeout, nil, "get", "deployment/"+mcpFixtureName, "-o", "json")
	if err != nil {
		return empty, err
	}
	var dep appsv1.Deployment
	if json.Unmarshal(out, &dep) != nil || dep.APIVersion != "apps/v1" || dep.Kind != "Deployment" ||
		!mcpObjectMatches(dep.ObjectMeta, ns, mcpFixtureName, depUID) || dep.Generation != 1 || dep.Status.ObservedGeneration != dep.Generation ||
		dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 || dep.Status.UpdatedReplicas != 1 || dep.Status.AvailableReplicas != 1 ||
		dep.Spec.Selector == nil || len(dep.Spec.Selector.MatchExpressions) != 0 || !maps.Equal(dep.Spec.Selector.MatchLabels, labels) ||
		!mcpServerContainer(dep.Spec.Template.Spec, ref) {
		return empty, fmt.Errorf("unexpected MCP Deployment binding after rollout")
	}

	selector := "app=" + mcpFixtureName + "," + mcpRunSelector + "=" + r.name
	out, err = r.mcpKube(ctx, ns, "read MCP fixture Pods", readTimeout, nil, "get", "pods", "-l", selector, "-o", "json")
	if err != nil {
		return empty, err
	}
	var pods corev1.PodList
	if json.Unmarshal(out, &pods) != nil || (pods.Kind != "List" && pods.Kind != "PodList") || len(pods.Items) != 1 {
		return empty, fmt.Errorf("unexpected MCP fixture Pod runtime binding: expected one selected Pod")
	}
	pod := pods.Items[0]
	if pod.Name == "" || !mcpObjectMatches(pod.ObjectMeta, ns, pod.Name, pod.UID) || pod.Labels["app"] != mcpFixtureName ||
		pod.Labels[mcpRunSelector] != r.name || !r.readyMCPPod(pod, mcpFixtureName) ||
		!mcpServerContainer(pod.Spec, ref) || !mcpIPv4(pod.Status.PodIP) || pod.Status.ContainerStatuses[0].ImageID != config {
		return empty, fmt.Errorf("unexpected MCP fixture Pod runtime binding")
	}
	out, err = r.mcpKube(ctx, ns, "read MCP fixture ReplicaSets", readTimeout, nil, "get", "replicasets.apps", "-l", selector, "-o", "json")
	if err != nil {
		return empty, err
	}
	var sets appsv1.ReplicaSetList
	if json.Unmarshal(out, &sets) != nil || (sets.Kind != "List" && sets.Kind != "ReplicaSetList") || len(sets.Items) != 1 {
		return empty, fmt.Errorf("unexpected MCP fixture ownership chain: expected one selected ReplicaSet")
	}
	set := sets.Items[0]
	if set.Name == "" || !mcpObjectMatches(set.ObjectMeta, ns, set.Name, set.UID) ||
		!mcpControllerMatches(set.ObjectMeta, "apps/v1", "Deployment", mcpFixtureName, depUID) ||
		!mcpControllerMatches(pod.ObjectMeta, "apps/v1", "ReplicaSet", set.Name, set.UID) {
		return empty, fmt.Errorf("unexpected MCP fixture ownership chain")
	}
	return pod, nil
}

func mcpServerContainer(spec corev1.PodSpec, ref string) bool {
	if len(spec.Containers) != 1 || len(spec.InitContainers) != 0 || len(spec.EphemeralContainers) != 0 {
		return false
	}
	c := spec.Containers[0]
	return c.Name == mcpFixtureName && c.Image == ref && c.ImagePullPolicy == corev1.PullNever &&
		len(c.Command) == 0 && len(c.Args) == 0 && len(c.Env) == 0 && len(c.EnvFrom) == 0
}

func (r runner) readyMCPPod(pod corev1.Pod, container string) bool {
	// kind v0.31.0 sets the node hostname to its single control-plane name.
	if pod.Spec.NodeName != r.name+"-control-plane" || pod.Status.Phase != corev1.PodRunning || len(pod.Status.ContainerStatuses) != 1 {
		return false
	}
	c := pod.Status.ContainerStatuses[0]
	return c.Name == container && c.Ready && c.State.Running != nil && slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
		return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
	})
}

func mcpIPv4(address string) bool {
	ip, err := netip.ParseAddr(address)
	return err == nil && ip.Is4() && !ip.IsUnspecified()
}

func (r runner) checkMCPService(ctx context.Context, ns string, uid types.UID, labels map[string]string) (string, error) {
	out, err := r.mcpKube(ctx, ns, "read MCP Service", readTimeout, nil, "get", "service/"+mcpFixtureName, "-o", "json")
	if err != nil {
		return "", err
	}
	var svc corev1.Service
	invalid := fmt.Errorf("unexpected MCP Service binding")
	if json.Unmarshal(out, &svc) != nil || svc.APIVersion != "v1" || svc.Kind != "Service" ||
		!mcpObjectMatches(svc.ObjectMeta, ns, mcpFixtureName, uid) || svc.Spec.Type != corev1.ServiceTypeClusterIP || !mcpIPv4(svc.Spec.ClusterIP) ||
		svc.Spec.PublishNotReadyAddresses || !maps.Equal(svc.Spec.Selector, labels) || len(svc.Spec.Ports) != 1 {
		return "", invalid
	}
	p := svc.Spec.Ports[0]
	if p.Name != mcpPortName || p.Port != mcpServicePort || p.TargetPort != intstr.FromInt32(mcpServicePort) ||
		p.Protocol != corev1.ProtocolTCP || p.AppProtocol == nil || *p.AppProtocol != mcpAppProtocol {
		return "", invalid
	}
	return svc.Spec.ClusterIP, nil
}

func (r runner) waitMCPEndpoint(ctx context.Context, ns string, svcUID types.UID, pod corev1.Pod) (types.UID, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpEndpointTimeout)
	defer cancel()
	for {
		uid, err := r.readMCPEndpoint(ctx, ns, svcUID, pod)
		if ctx.Err() != nil {
			return "", fmt.Errorf("wait for ready MCP EndpointSlice: %w", ctx.Err())
		}
		if err != nil || uid != "" {
			return uid, err
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("wait for ready MCP EndpointSlice: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// A nonempty UID witnesses one owned, ready EndpointSlice to the given Pod.
func (r runner) readMCPEndpoint(ctx context.Context, ns string, svcUID types.UID, pod corev1.Pod) (types.UID, error) {
	out, err := r.mcpKube(ctx, ns, "read MCP EndpointSlices", readTimeout, nil,
		"get", "endpointslices.discovery.k8s.io", "-l", discoveryv1.LabelServiceName+"="+mcpFixtureName, "-o", "json")
	if err != nil {
		return "", err
	}
	invalid := fmt.Errorf("unexpected MCP EndpointSlice binding")
	var list discoveryv1.EndpointSliceList
	if json.Unmarshal(out, &list) != nil || (list.Kind != "List" && list.Kind != "EndpointSliceList") || list.Items == nil || len(list.Items) > 1 {
		return "", invalid
	}
	if len(list.Items) == 0 {
		return "", nil
	}
	s := list.Items[0]
	if s.UID == "" || s.Namespace != ns || s.DeletionTimestamp != nil || s.AddressType != discoveryv1.AddressTypeIPv4 ||
		s.Labels[discoveryv1.LabelServiceName] != mcpFixtureName || s.Labels[discoveryv1.LabelManagedBy] != "endpointslice-controller.k8s.io" ||
		!mcpControllerMatches(s.ObjectMeta, "v1", "Service", mcpFixtureName, svcUID) || len(s.Endpoints) > 1 {
		return "", invalid
	}
	// The controller can publish an empty placeholder before pod discovery.
	if len(s.Endpoints) == 0 {
		return "", nil
	}
	if len(s.Ports) != 1 {
		return "", invalid
	}
	p := s.Ports[0]
	if p.Name == nil || *p.Name != mcpPortName || p.Port == nil || *p.Port != mcpServicePort ||
		p.Protocol == nil || *p.Protocol != corev1.ProtocolTCP || p.AppProtocol == nil || *p.AppProtocol != mcpAppProtocol {
		return "", invalid
	}
	e := s.Endpoints[0]
	ref, cond := e.TargetRef, e.Conditions
	if ref == nil || ref.Kind != "Pod" || ref.Namespace != ns || ref.Name != pod.Name || ref.UID != pod.UID ||
		e.NodeName == nil || *e.NodeName != pod.Spec.NodeName || !slices.Equal(e.Addresses, []string{pod.Status.PodIP}) ||
		cond.Terminating == nil || *cond.Terminating {
		return "", invalid
	}
	if cond.Ready == nil || !*cond.Ready || cond.Serving == nil || !*cond.Serving {
		return "", nil
	}
	return s.UID, nil
}

func (r runner) readyMCPClient(ctx context.Context, ns, name string) (func(context.Context) error, error) {
	client := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{mcpRunSelector: r.name}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, DNSPolicy: corev1.DNSClusterFirst, AutomountServiceAccountToken: new(false),
			Containers: []corev1.Container{{Name: "curl", Image: mcpClientImage, Command: []string{"sleep", "300"}}},
		},
	}
	uid, err := r.createMCPObject(ctx, "MCP client Pod", client.TypeMeta, client.ObjectMeta, &client)
	if err != nil {
		return nil, err
	}
	object := "pod/" + name
	if _, err := r.mcpKube(ctx, ns, "wait for Ready MCP client Pod", 130*time.Second, nil, "wait", object, "--for=condition=Ready", "--timeout=120s"); err != nil {
		return nil, err
	}
	check := func(ctx context.Context) error {
		out, err := r.mcpKube(ctx, ns, "read MCP client Pod", readTimeout, nil, "get", object, "-o", "json")
		if err != nil {
			return err
		}
		var pod corev1.Pod
		if json.Unmarshal(out, &pod) != nil || pod.TypeMeta != client.TypeMeta || !mcpObjectMatches(pod.ObjectMeta, ns, name, uid) ||
			pod.Labels[mcpRunSelector] != r.name || !r.readyMCPPod(pod, "curl") || len(pod.Spec.Containers) != 1 || pod.Spec.DNSPolicy != corev1.DNSClusterFirst ||
			pod.Spec.HostNetwork || len(pod.Spec.HostAliases) != 0 || pod.Spec.DNSConfig != nil {
			return fmt.Errorf("unexpected MCP client Pod binding")
		}
		c := pod.Spec.Containers[0]
		if c.Name != "curl" || c.Image != mcpClientImage || !slices.Equal(c.Command, client.Spec.Containers[0].Command) {
			return fmt.Errorf("unexpected MCP client Pod binding")
		}
		return nil
	}
	if err := check(ctx); err != nil {
		return nil, err
	}
	return check, nil
}

func (r runner) mcpCurl(ns, name string) func(context.Context, []string, io.Reader, io.Writer) error {
	return func(ctx context.Context, argv []string, stdin io.Reader, stdout io.Writer) error {
		args := append(r.kubeArgs("25s"), "-n", ns, "exec", "-i", "pod/"+name, "-c", "curl", "--")
		cmd, _, cancel := r.toolCommand(ctx, 25*time.Second, stdin, r.kubectl, append(args, argv...)...)
		defer cancel()
		cmd.Stdout = stdout // The MCP witness bounds stdout; stderr is discarded.
		return cmd.Run()
	}
}
