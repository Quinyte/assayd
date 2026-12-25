// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A chart render cannot see what the operator creates at run time, so NFR-2's
// allowlist test cannot either. ADR-0035 D5, decided by the human on 2026-09-29, asks for a check that
// fails on the first change that makes the operator create storage, instead of
// a promise that such a change will add one. The two checks below are that.
// Either failing means: classify the storage under ADR-0035 D5, record the
// human's decision, and only then add an entry to grantExempt or volumeExempt.
// An exemption that matches nothing fails too, so none outlives its reason.
//
// What they cannot see (rule 7 — stated, not implied):
//   - storage another controller creates from an object the operator may
//     already write, unless its kind is in storageKinds;
//   - a volume whose shape is assembled at run time — read from a CR, a
//     ConfigMap or the network, or built from strings that split the key —
//     because the volume scan reads source text, not what the binary does;
//   - code outside internal/, cmd/, api/ and pkg/, and files under testdata/.
//
// And what it over-reads: the scan matches inside string literals, on
// purpose, because that is where a JSON or YAML pod overlay lives. So a
// string that merely mentions "hostPath" fails it too, and is exempted by line.

// storageKinds are the "group/resource" pairs through which a workload gets
// storage that outlives a pod: directly, or by a controller that makes PVCs.
var storageKinds = map[string]string{
	"/persistentvolumeclaims":                     "a PVC",
	"/persistentvolumes":                          "a PV",
	"apps/statefulsets":                           "volumeClaimTemplates",
	"postgresql.cnpg.io/clusters":                 "CNPG creates Pods and PVCs from a Cluster (ADR-0035 Context)",
	"agents.x-k8s.io/sandboxes":                   "agent-sandbox creates PVCs from a Sandbox's volumeClaimTemplates (design 02 §3.2)",
	"extensions.agents.x-k8s.io/sandboxtemplates": "agent-sandbox templates carry volumeClaimTemplates",
}

// grantExempt holds "Role name|group/resource" pairs the human has decided
// under ADR-0035 D5, with the heading that records it. Empty today. Binding
// design 02's sandbox scratchpad, which D5(c) recommends exempting, adds one.
var grantExempt = map[string]string{}

var writeVerbs = map[string]bool{"create": true, "update": true, "patch": true, "*": true}

// storageGrants returns each storage kind a set of RBAC rules lets its holder
// write, counting "*" in apiGroups, resources and verbs.
func storageGrants(rules []any) []string {
	var out []string
	for _, r := range rules {
		rule, _ := r.(map[string]any)
		writes := false
		for _, v := range toStrings(rule["verbs"]) {
			writes = writes || writeVerbs[v]
		}
		if !writes {
			continue
		}
		for _, g := range toStrings(rule["apiGroups"]) {
			for _, res := range toStrings(rule["resources"]) {
				for kind := range storageKinds {
					kg, kr, _ := strings.Cut(kind, "/")
					if (g == "*" || g == kg) && (res == "*" || res == kr) {
						out = append(out, kind)
					}
				}
			}
		}
	}
	return out
}

// storageViolations applies grantExempt to the roles, and reports stale
// exemptions as violations too.
func storageViolations(roles []map[string]any, exempt map[string]string) []string {
	var out []string
	used := map[string]bool{}
	for _, role := range roles {
		rules, _ := role["rules"].([]any)
		for _, kind := range storageGrants(rules) {
			key := nameOf(role) + "|" + kind
			if _, ok := exempt[key]; ok {
				used[key] = true
				continue
			}
			out = append(out, toStr(role["kind"])+" "+strconv.Quote(nameOf(role))+" lets the operator write "+
				kind+" ("+storageKinds[kind]+")")
		}
	}
	for key := range exempt {
		if !used[key] {
			out = append(out, "grantExempt entry "+strconv.Quote(key)+" matches no grant; remove it")
		}
	}
	return out
}

func TestTheOperatorsRoleGrantsNoStorage(t *testing.T) {
	docs := render(t)
	var roles []map[string]any
	for _, kind := range []string{"ClusterRole", "Role"} {
		roles = append(roles, kindsOf(docs, kind)...)
	}
	if len(roles) == 0 {
		t.Fatal("the chart renders no Role or ClusterRole, so this test would pass by reading nothing")
	}
	for _, v := range storageViolations(roles, grantExempt) {
		t.Errorf("%s. That is storage NFR-2's chart render cannot see: classify it under ADR-0035 D5 "+
			"and record the human's decision before exempting it.", v)
	}
}

// The positive controls: storageGrants and storageViolations must find what
// they exist to find, so a matcher that finds nothing cannot pass.
func TestStorageGrantsFindsWhatItLooksFor(t *testing.T) {
	rule := func(groups, resources, verbs []any) []any {
		return []any{map[string]any{"apiGroups": groups, "resources": resources, "verbs": verbs}}
	}
	for _, tc := range []struct {
		name  string
		rules []any
		want  int
	}{
		{"a PVC create", rule([]any{""}, []any{"persistentvolumeclaims"}, []any{"create"}), 1},
		{"a StatefulSet patch", rule([]any{"apps"}, []any{"statefulsets"}, []any{"patch"}), 1},
		{"a Sandbox create", rule([]any{"agents.x-k8s.io"}, []any{"sandboxes"}, []any{"create"}), 1},
		{"every resource in apps", rule([]any{"apps"}, []any{"*"}, []any{"create"}), 1},
		{"read-only PVCs", rule([]any{""}, []any{"persistentvolumeclaims"}, []any{"get", "list"}), 0},
		{"Deployments", rule([]any{"apps"}, []any{"deployments"}, []any{"create"}), 0},
	} {
		if got := len(storageGrants(tc.rules)); got != tc.want {
			t.Errorf("%s: found %d storage grants, want %d", tc.name, got, tc.want)
		}
	}

	role := map[string]any{"kind": "ClusterRole", "metadata": map[string]any{"name": "op"},
		"rules": rule([]any{""}, []any{"persistentvolumeclaims"}, []any{"create"})}
	roles := []map[string]any{role}
	if got := storageViolations(roles, nil); len(got) != 1 {
		t.Errorf("an unexempted PVC grant: %d violations, want 1: %v", len(got), got)
	}
	if got := storageViolations(roles, map[string]string{"op|/persistentvolumeclaims": "D5"}); len(got) != 0 {
		t.Errorf("an exempted PVC grant: %d violations, want 0: %v", len(got), got)
	}
	if got := storageViolations(nil, map[string]string{"op|/persistentvolumeclaims": "D5"}); len(got) != 1 {
		t.Errorf("a stale exemption: %d violations, want 1: %v", len(got), got)
	}
}

// volumeToken matches source text that gives a pod a volume, in Go types, in
// unstructured maps and JSON, and in YAML: a `Volumes:` or `volumes:` field or
// key, a `"volumes"` key, `.Volumes`, `corev1.Volume`, any `...VolumeSource`,
// and the storage keys themselves. Case-insensitive, so `"hostPath"` in a
// map[string]any is found as well as `HostPath` in a struct. `volumes :=`, a
// short variable declaration, is not a field or key, and does not match.
var volumeToken = regexp.MustCompile(`(?i)\bvolumes"?\s*:(?:[^=]|$)|"volumes"|\.volumes\b|corev1\.volume\b|volumesource\b|volumeclaimtemplates|hostpath|persistentvolumeclaim|persistentvolume\b`)

// volumeExempt holds "path|trimmed line" pairs for a volume the human has
// classified under ADR-0035 D5 (a configMap or secret volume, say), with the
// reason. It exempts every line of that file with exactly that content, and
// never the whole file. ADR-0035 D5 leaves `projected` out of what counts as
// storage.
var volumeExempt = map[string]string{
	"../../internal/controller/toolcaller.go|spec.Volumes = append(spec.Volumes, corev1.Volume{":                          "design 32's tool token",
	"../../internal/controller/toolcaller.go|VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{": "a projected ServiceAccount token, which the kubelet keeps in memory",
}

// withoutComments returns a file's text with its comments blanked. A Go file
// is read by go/scanner, the lexer go/parser uses, so a `//`
// or `/*` inside any string, rune or multi-line raw string is kept, and a
// block comment that spans lines is blanked on every one of them. Newlines
// are kept, so line numbers hold. In any other file, a line that begins with
// `#` is blanked.
//
// A hand-written lexer stood here until ADR-0035's follow-up. It reset its
// raw-string state on every line, so a `/*` inside a multi-line raw string
// opened a block that hid every line after it, and a rune literal holding a
// backtick or a quote, or a string ending in an escaped backslash, did the
// same (the record check's probe P8, and the follow-up's review).
func withoutComments(src []byte, goFile bool) string {
	out := []byte(string(src))
	if !goFile {
		lines := strings.Split(string(out), "\n")
		for i, l := range lines {
			if strings.HasPrefix(strings.TrimSpace(l), "#") {
				lines[i] = ""
			}
		}
		return strings.Join(lines, "\n")
	}
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var sc scanner.Scanner
	// Errors are ignored: a file the scanner cannot lex is still read, and at
	// worst a comment in it is read as code, which over-reads.
	sc.Init(file, src, func(token.Position, string) {}, scanner.ScanComments)
	for {
		pos, tok, _ := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok != token.COMMENT {
			continue
		}
		start := file.Offset(pos)
		end := len(src)
		if strings.HasPrefix(string(src[start:]), "//") {
			if n := strings.IndexByte(string(src[start:]), '\n'); n >= 0 {
				end = start + n
			}
		} else if n := strings.Index(string(src[start+2:]), "*/"); n >= 0 {
			end = start + 2 + n + 2
		}
		for k := start; k < end; k++ {
			if out[k] != '\n' {
				out[k] = ' '
			}
		}
	}
	return string(out)
}

// volumeUses scans every regular file under the roots, except _test.go files
// and testdata/ directories, and returns each hit not in exempt, followed by
// each exemption that matched nothing.
func volumeUses(t *testing.T, exempt map[string]string, roots ...string) []string {
	t.Helper()
	var hits []string
	used := map[string]bool{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(path)
			for i, line := range strings.Split(withoutComments(src, strings.HasSuffix(path, ".go")), "\n") {
				code := strings.TrimSpace(line)
				if code == "" || !volumeToken.MatchString(code) {
					continue
				}
				key := rel + "|" + code
				if _, ok := exempt[key]; ok {
					used[key] = true
					continue
				}
				hits = append(hits, rel+":"+strconv.Itoa(i+1)+": "+code)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	for key := range exempt {
		if !used[key] {
			hits = append(hits, "volumeExempt entry "+strconv.Quote(key)+" matches no line; remove it")
		}
	}
	return hits
}

func TestTheOperatorGivesItsPodsNoVolumes(t *testing.T) {
	var roots []string
	for _, r := range []string{"../../internal", "../../cmd", "../../api"} {
		if _, err := os.Stat(r); err != nil {
			t.Fatalf("%s is missing, so this test would pass by reading nothing: %v", r, err)
		}
		roots = append(roots, r)
	}
	if _, err := os.Stat("../../pkg"); err == nil {
		roots = append(roots, "../../pkg")
	}
	for _, hit := range volumeUses(t, volumeExempt, roots...) {
		t.Errorf("%s\nThe operator's source now gives a pod a volume. A PVC, hostPath or other "+
			"durable volume is storage NFR-2's chart render cannot see: classify it under "+
			"ADR-0035 D5 and record the human's decision. A configMap, secret or emptyDir "+
			"volume goes in volumeExempt, by file and line, with its reason.", hit)
	}
}

// The positive controls for the scan: every planted form is found, a comment
// is not, an exemption covers its line and nothing else, and a stale
// exemption is reported.
func TestVolumeUsesFindsAPlantedVolume(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("typed.go", "package x\nvar v = corev1.Volume{Name: \"data\"}\n")
	write("unstructured.go", "package x\nvar m = map[string]any{\"hostPath\": map[string]any{\"path\": \"/var\"}}\n")
	write("decoded.go", "package x\nconst s = `{\"volumes\":[{\"name\":\"d\"}]}`\n")
	write("embedded.yaml", "spec:\n  volumes:\n  - name: d\n")
	write("comment.go", "package x\n// a PersistentVolumeClaim is not created here\nvar y = 1 // nor a hostPath\n")
	write("x_test.go", "package x\nvar v = corev1.Volume{}\n")
	write("testdata/golden.yaml", "volumes:\n")
	write("two.go", "package x\nvar a = corev1.Volume{Name: \"cm\"}\nvar b = corev1.Volume{Name: \"hp\"}\n")
	write("deref.go", "package x\nfunc f(dst, src *corev1.PodSpec) {\n\t*dst = corev1.PodSpec{Volumes: src.Volumes}\n}\n")
	write("block.go", "package x\n/*\n * a PersistentVolumeClaim is not created here,\n * nor a hostPath.\n */\nvar z = 1 /* nor volumes: here */\n")
	write("shortvar.go", "package x\nfunc g() int { volumes := 3; return volumes }\n")
	// A `/*` inside a multi-line raw string is string content. Read as a block
	// it would hide the volume two lines below it, and no `*/` ever closes it.
	write("rawstring.go", "package x\nconst doc = `\n/* inside a raw string\n`\nvar after = corev1.Volume{Name: \"after\"}\n")
	// The review's three shapes that hid a line from a hand-written lexer: a
	// rune holding a backtick, a string ending in an escaped backslash, and a
	// rune holding a quote, each before a multi-line raw string holding `/*`.
	write("runetick.go", "package x\nvar r = '`'\nconst doc = `\n/*\n`\nvar after = corev1.Volume{Name: \"after\"}\n")
	write("escslash.go", "package x\nvar q = \"\\\\\"; const doc = `\n/*\n`\nvar after = corev1.Volume{Name: \"after\"}\n")
	write("runequote.go", "package x\nvar r = '\"'; const doc = `\n/*\n`\nvar after = corev1.Volume{Name: \"after\"}\n")
	// A `//` on a line inside a raw string is string content, and so is the
	// pod overlay after it.
	write("rawslashes.go", "package x\nconst j = `\n// \"volumes\": []\n`\n")
	// Blanking stops where a comment ends and keeps its newlines: a volume
	// after a `//` line, after a multi-line block, and after a `*/` on its own
	// line is found, at its own line number.
	write("ends.go", "package x\n// a header\nvar a = corev1.Volume{Name: \"a\"}\n/*\nblock\n*/\n"+
		"var b = corev1.Volume{Name: \"b\"}\n/* inline */ var c = corev1.Volume{Name: \"c\"}\n")

	got := volumeUses(t, nil, dir)
	if len(got) != 15 {
		t.Errorf("found %d hits, want 15 (typed, unstructured, decoded, embedded, two.go twice, deref, "+
			"rawstring, runetick, escslash, runequote, rawslashes, ends.go three times):\n%s",
			len(got), strings.Join(got, "\n"))
	}
	for _, h := range got {
		for _, never := range []string{"comment.go", "block.go", "shortvar.go", "_test.go", "testdata"} {
			if strings.Contains(h, never) {
				t.Errorf("a comment, a short variable declaration, a test file or testdata was counted: %s", h)
			}
		}
	}
	found := false
	for _, h := range got {
		found = found || strings.Contains(h, "deref.go")
	}
	if !found {
		t.Errorf("a pointer dereference that sets Volumes was dropped as a comment: %v", got)
	}
	for _, want := range []string{"rawstring.go:5:", "runetick.go:6:", "escslash.go:5:", "runequote.go:5:", "rawslashes.go:3:",
		"ends.go:3:", "ends.go:7:", "ends.go:8:"} {
		hit := false
		for _, h := range got {
			hit = hit || strings.Contains(h, "/"+want)
		}
		if !hit {
			t.Errorf("%s was not found: a string or rune was read as opening a comment and hid it: %v", want, got)
		}
	}

	exempt := map[string]string{filepath.ToSlash(filepath.Join(dir, "two.go")) + `|var a = corev1.Volume{Name: "cm"}`: "D5"}
	got = volumeUses(t, exempt, filepath.Join(dir, "two.go"))
	if len(got) != 1 || !strings.Contains(got[0], `"hp"`) {
		t.Errorf("an exemption must cover its own line and not the file: %v", got)
	}
	stale := map[string]string{"nowhere.go|nothing": "D5"}
	if got := volumeUses(t, stale, filepath.Join(dir, "comment.go")); len(got) != 1 || !strings.Contains(got[0], "matches no line") {
		t.Errorf("a stale exemption must be reported: %v", got)
	}
}
