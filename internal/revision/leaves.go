// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package-level leaf machinery, in a non-test file because TWO test packages
// need it: internal/revision compares hashes, and test/envtest validates that
// each specimen is actually admissible before believing the comparison.
//
// Codex r8 MAJOR 2: every specimen used to start from a zero AgentSpec, so many
// violated exactly-one-of runtime/external, an enum, or a pattern. The test then
// proved that serialization contains a Go field — not that a reachable API
// transition is classified correctly. A leaf that admission rejects, or that
// defaulting normalises, cannot be gated or wasted in production whatever the
// hash does.
package revision

import (
	"reflect"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Fataler is the slice of *testing.T these helpers need. Taking it instead of
// *testing.T keeps `testing` out of a non-test package: the shipped operator
// binary was linking testing, flag and runtime/pprof, and — worse than the
// 17 KB — exported production functions were calling t.Fatalf, which is
// runtime.Goexit, and off a test goroutine that kills the process with no
// recovery.
type Fataler interface {
	Helper()
	Fatalf(format string, args ...any)
}

// LeafTypes are structs treated as single values rather than descended into,
// because their identity is their whole content and they carry custom JSON.
var LeafTypes = map[reflect.Type]bool{
	reflect.TypeOf(resource.Quantity{}): true,
}

type Leaf struct {
	Path  string
	Chain []int
	Typ   reflect.Type // the leaf field's own type, pointer and slice included
}

// Leaves walks a struct type and returns every transitive leaf. A slice is
// descended into as one element; a slice of non-structs is itself a leaf.
//
// It takes a Fataler and CARRIES A TYPE STACK, and both are load-bearing.
// "AgentSpec must not gain a self-recursive type" is a precondition, not a
// guard: nothing enforces it and the failure mode is a hang. That is not
// hypothetical — apiextensions-apiserver is already a direct dependency and its
// JSONSchemaProps has twelve self-recursion points, so one field of the wrong
// type turns CI into a timeout rather than a message naming the field. A hang
// is an INVALID mutation, not a killed one: it proves nothing and it tells
// nobody what broke.
//
// So meeting a type already on the stack fails immediately, naming the path
// that closed the cycle. Design 02 §3.3 states the rule; this is where it is
// true.
func Leaves(t Fataler, typ reflect.Type, prefix string, chain []int) []Leaf {
	return leaves(t, typ, prefix, chain, nil)
}

func leaves(t Fataler, typ reflect.Type, prefix string, chain []int, stack []reflect.Type) []Leaf {
	t.Helper()
	for _, seen := range stack {
		if seen == typ {
			t.Fatalf("leaf walk: %s re-enters type %s, which is already on the walk — "+
				"AgentSpec has gained a self-recursive type. Classify it and register a "+
				"perturber for it explicitly; without that this walk hangs rather than "+
				"naming the field.", prefix, typ)
			return nil
		}
	}
	stack = append(stack, typ)

	var out []Leaf
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.PkgPath != "" {
			continue // unexported
		}
		path, next := prefix+"."+f.Name, append(append([]int{}, chain...), i)
		ft := f.Type
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice {
			if ft.Kind() == reflect.Slice {
				path += "[]"
			}
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.Struct && !LeafTypes[ft] && ft.PkgPath() != "time" && ft.NumField() > 0 {
			out = append(out, leaves(t, ft, path, next, stack)...)
			continue
		}
		out = append(out, Leaf{Path: path, Chain: next, Typ: f.Type})
	}
	return out
}

// distinct writes the n-th of two different values of type ft into val.
func distinct(t Fataler, val reflect.Value, ft reflect.Type, path string, n int) {
	t.Helper()
	switch {
	case ft == reflect.TypeOf(resource.Quantity{}):
		val.Set(reflect.ValueOf(resource.MustParse([]string{"1", "2"}[n])))
	case ft.Kind() == reflect.Map:
		m := reflect.MakeMap(ft)
		k := reflect.New(ft.Key()).Elem()
		k.SetString([]string{"cpu", "memory"}[n])
		ev := reflect.New(ft.Elem()).Elem()
		distinct(t, ev, ft.Elem(), path, n)
		m.SetMapIndex(k, ev)
		val.Set(m)
	case ft.Kind() == reflect.Slice:
		sl := reflect.MakeSlice(ft, 1, 1)
		distinct(t, sl.Index(0), ft.Elem(), path, n)
		val.Set(sl)
	case ft.Kind() == reflect.String:
		val.SetString([]string{"leaf-a", "leaf-b"}[n])
	case ft.Kind() == reflect.Bool:
		val.SetBool(n == 1)
	case ft.Kind() >= reflect.Int && ft.Kind() <= reflect.Int64:
		val.SetInt(int64(n + 1))
	default:
		t.Fatalf("leaf %s has kind %s with no distinct-value rule — add one rather than "+
			"skipping, or this leaf is silently unpinned", path, ft.Kind())
	}
}

// setLeaf allocates the pointer and slice chain down to l and writes value n.
// Both sides of a comparison run this, so the ENCLOSING objects are identical
// and only the leaf differs — without that, a test passes on a block appearing.
func SetLeaf(t Fataler, root reflect.Value, l Leaf, n int) {
	t.Helper()
	v := root
	for si, i := range l.Chain {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(i)
		last := si == len(l.Chain)-1
		for !last && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Slice) {
			if v.Kind() == reflect.Pointer {
				if v.IsNil() {
					v.Set(reflect.New(v.Type().Elem()))
				}
				v = v.Elem()
				continue
			}
			if v.Len() == 0 {
				v.Set(reflect.MakeSlice(v.Type(), 1, 1))
			}
			v = v.Index(0)
		}
	}
	// At the leaf: unwrap pointers, then write.
	ft := l.Typ
	for ft.Kind() == reflect.Pointer {
		if v.IsNil() {
			v.Set(reflect.New(ft.Elem()))
		}
		v, ft = v.Elem(), ft.Elem()
	}
	distinct(t, v, ft, l.Path, n)
}

// leafClass and the classification map live here, not in a _test.go file,
// because two packages must agree on them: the unit test compares hashes and
// the envtest proves the same classification against the real schema. A second
// copy is a second place to be wrong, which is the defect this whole area keeps
// producing.
type leafClass int

const (
	mints   leafClass = iota // behaviour surface: changing it MUST mint a revision
	inPlace                  // policy surface: changing it must NOT
)

var specLeafClass = map[string]leafClass{
	// Behaviour: what the agent can do, produce, or reach.
	"spec.Runtime.Image": mints,
	// ADR-0031: one image may serve a different program on a different port.
	"spec.Runtime.Port": mints,
	// ADR-0031: design 22 compiles these into the gateway's per-request CEL.
	"spec.Loop.AllowReentry":                                                 mints,
	"spec.Loop.MaxVisits":                                                    mints,
	"spec.Runtime.Sandbox.Profile":                                           mints,
	"spec.Runtime.Env[].Name":                                                mints,
	"spec.Runtime.Env[].Value":                                               mints,
	"spec.Runtime.Env[].ValueFrom.FieldRef.APIVersion":                       mints,
	"spec.Runtime.Env[].ValueFrom.FieldRef.FieldPath":                        mints,
	"spec.Runtime.Env[].ValueFrom.ResourceFieldRef.ContainerName":            mints,
	"spec.Runtime.Env[].ValueFrom.ResourceFieldRef.Resource":                 mints,
	"spec.Runtime.Env[].ValueFrom.ResourceFieldRef.Divisor":                  mints,
	"spec.Runtime.Env[].ValueFrom.ConfigMapKeyRef.LocalObjectReference.Name": mints,
	"spec.Runtime.Env[].ValueFrom.ConfigMapKeyRef.Key":                       mints,
	"spec.Runtime.Env[].ValueFrom.ConfigMapKeyRef.Optional":                  mints,
	"spec.Runtime.Env[].ValueFrom.SecretKeyRef.LocalObjectReference.Name":    mints,
	"spec.Runtime.Env[].ValueFrom.SecretKeyRef.Key":                          mints,
	"spec.Runtime.Env[].ValueFrom.SecretKeyRef.Optional":                     mints,
	"spec.Runtime.Env[].ValueFrom.FileKeyRef.VolumeName":                     mints,
	"spec.Runtime.Env[].ValueFrom.FileKeyRef.Path":                           mints,
	"spec.Runtime.Env[].ValueFrom.FileKeyRef.Key":                            mints,
	"spec.Runtime.Env[].ValueFrom.FileKeyRef.Optional":                       mints,
	"spec.Runtime.EnvFrom[].Prefix":                                          mints,
	"spec.Runtime.EnvFrom[].ConfigMapRef.LocalObjectReference.Name":          mints,
	"spec.Runtime.EnvFrom[].ConfigMapRef.Optional":                           mints,
	"spec.Runtime.EnvFrom[].SecretRef.LocalObjectReference.Name":             mints,
	"spec.Runtime.EnvFrom[].SecretRef.Optional":                              mints,
	"spec.External.Endpoint":                                                 mints,
	"spec.External.OAuthClientRef":                                           mints,
	"spec.Knowledge[].Name":                                                  mints,
	"spec.Knowledge[].Version":                                               mints,
	"spec.Knowledge[].Scope.EntityTypes[]":                                   mints,
	"spec.Tools[].Name":                                                      mints,
	"spec.Tools[].BackendRef.Name":                                           mints, // design 30
	"spec.Tools[].AllowedTools[]":                                            mints, // design 30
	"spec.Tools[].RateLimitPerMinute":                                        mints, // design 30
	"spec.Tools[].RequiresApproval":                                          mints, // A30
	"spec.Tools[].CallerAuth":                                                mints, // design 32
	"spec.Tools[].HostPrefix":                                                mints, // design 35
	"spec.Agents[].Name":                                                     mints, // design 37
	"spec.LLM.Providers[].Arm":                                               mints,
	"spec.LLM.Providers[].Model":                                             mints,
	"spec.LLM.Providers[].AzureOpenAI.Endpoint":                              mints,
	"spec.LLM.Providers[].AzureOpenAI.DeploymentName":                        mints,
	"spec.LLM.Providers[].AzureOpenAI.APIVersion":                            mints,
	"spec.LLM.Providers[].VertexAI.ProjectID":                                mints,
	"spec.LLM.Providers[].VertexAI.Region":                                   mints,
	"spec.LLM.Providers[].Bedrock.Region":                                    mints,
	"spec.LLM.Providers[].Bedrock.Guardrail":                                 mints,
	"spec.LLM.Providers[].Custom.Host":                                       mints,
	"spec.LLM.Providers[].Custom.Port":                                       mints,
	"spec.LLM.Providers[].Custom.PathPrefix":                                 mints,
	"spec.LLM.EgressAllowlist[].Arm":                                         mints,
	"spec.LLM.EgressAllowlist[].Models[]":                                    mints,
	"spec.LLM.EgressAllowlist[].AzureOpenAI.Endpoint":                        mints,
	"spec.LLM.EgressAllowlist[].AzureOpenAI.DeploymentName":                  mints,
	"spec.LLM.EgressAllowlist[].AzureOpenAI.APIVersion":                      mints,
	"spec.LLM.EgressAllowlist[].VertexAI.ProjectID":                          mints,
	"spec.LLM.EgressAllowlist[].VertexAI.Region":                             mints,
	"spec.LLM.EgressAllowlist[].Bedrock.Region":                              mints,
	"spec.LLM.EgressAllowlist[].Bedrock.Guardrail":                           mints,
	"spec.LLM.EgressAllowlist[].Custom.Host":                                 mints,
	"spec.LLM.EgressAllowlist[].Custom.Port":                                 mints,
	"spec.LLM.EgressAllowlist[].Custom.PathPrefix":                           mints,
	"spec.LLM.Fallback.Arm":                                                  mints,
	"spec.LLM.Fallback.Model":                                                mints,
	"spec.LLM.Fallback.AzureOpenAI.Endpoint":                                 mints,
	"spec.LLM.Fallback.AzureOpenAI.DeploymentName":                           mints,
	"spec.LLM.Fallback.AzureOpenAI.APIVersion":                               mints,
	"spec.LLM.Fallback.VertexAI.ProjectID":                                   mints,
	"spec.LLM.Fallback.VertexAI.Region":                                      mints,
	"spec.LLM.Fallback.Bedrock.Region":                                       mints,
	"spec.LLM.Fallback.Bedrock.Guardrail":                                    mints,
	"spec.LLM.Fallback.Custom.Host":                                          mints,
	"spec.LLM.Fallback.Custom.Port":                                          mints,
	"spec.LLM.Fallback.Custom.PathPrefix":                                    mints,   // A16, and r7 BLOCKER 2
	"spec.Budget.TokensPerDay":                                               mints,   // A25
	"spec.Budget.USDPerDay":                                                  mints,   // A25 — survived until r7
	"spec.Budget.TaskTimeout.Duration":                                       mints,   // A25 — survived until r7
	"spec.Budget.MaxHops":                                                    mints,   // A25 — survived until r7
	"spec.Expose.A2A.Visibility":                                             mints,   // A25
	"spec.Expose.A2A.Auth":                                                   mints,   // A25 — survived until r7
	"spec.Expose.A2A.AgentCallers[].Name":                                    inPlace, // design 37: follows the current spec, like the -auth policy

	// Policy: how much, how fast, who may call, or pure wiring.
	"spec.Runtime.Replicas":                   inPlace,
	"spec.Runtime.Resources.Limits":           inPlace,
	"spec.Runtime.Resources.Requests":         inPlace,
	"spec.Runtime.Resources.Claims[].Name":    inPlace,
	"spec.Runtime.Resources.Claims[].Request": inPlace,
	"spec.External.InlineCard":                inPlace,
	"spec.Card.Path":                          inPlace,
	"spec.Gates[].EvalSuiteRef":               inPlace,
	// ADR-0031: control intent, not behaviour. It SELECTS which evaluated
	// revision serves; it does not change what any revision does. Hashing it
	// would make asking for a rollback mint a new revision to roll back from.
	"spec.Release.TargetRevisionDigest": inPlace,
}

// ClassifiedAsBehaviour reports whether a leaf is on the behaviour surface.
// Unknown paths report false and the unit test fails them separately, so a new
// field cannot slip through as "not behaviour" here.
func ClassifiedAsBehaviour(path string) bool {
	return specLeafClass[path] == mints && Classified(path)
}

// Classified reports whether a leaf has been classified at all.
func Classified(path string) bool {
	_, ok := specLeafClass[path]
	return ok
}

// SetLeafString writes an explicit value at a leaf, for leaves whose schema
// constrains the value — an enum, a pattern, a digest. The generic distinct()
// writes "leaf-a"/"leaf-b", which are distinct and INADMISSIBLE, so a test that
// only uses it can never prove anything about a reachable API transition.
func SetLeafString(t Fataler, root reflect.Value, l Leaf, v string) {
	t.Helper()
	SetLeaf(t, root, l, 0) // allocate the pointer/slice chain
	cur := root
	for si, i := range l.Chain {
		for cur.Kind() == reflect.Pointer {
			cur = cur.Elem()
		}
		if cur.Kind() == reflect.Slice {
			cur = cur.Index(0)
		}
		cur = cur.Field(i)
		last := si == len(l.Chain)-1
		for !last && (cur.Kind() == reflect.Pointer || cur.Kind() == reflect.Slice) {
			if cur.Kind() == reflect.Slice {
				cur = cur.Index(0)
			} else {
				cur = cur.Elem()
			}
		}
	}
	for cur.Kind() == reflect.Pointer {
		cur = cur.Elem()
	}
	if cur.Kind() != reflect.String {
		t.Fatalf("SetLeafString on %s, which is a %s", l.Path, cur.Kind())
	}
	cur.SetString(v)
}
