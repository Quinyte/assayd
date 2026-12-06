# Mutation Table for PR #242 (B4-B6 Script Fixes)

This table documents mutation testing for all fixes in this round. Each mutation
was manually applied to the script, the tests were run, and the result recorded.

**Legend:**
- **KILLED**: Test failed when mutation applied (good)
- **SURVIVED**: Test passed with mutation (bad - test is weak)
- **INVALID**: Mutation broke syntax or caused unrelated failure

## api-key.sh Mutations

| # | Mutation | File:Line | Test | Result |
|---|----------|-----------|------|--------|
| 1 | `apply --server-side` instead of `create -f -` | api-key.sh:188 | T19 first_invocation_creates_with_single_write | KILLED |
| 2 | Forbidden treated as NotFound (remove Forbidden check) | api-key.sh:166 | T26 forbidden_namespace_discovery_shows_error | KILLED |
| 3 | Label value `"false"` treated as present | api-key.sh:177 | T27 label_value_false_treated_as_absent | KILLED |
| 4 | Write to source namespace (`$NAMESPACE`) instead of `$RUN_NAMESPACE` | api-key.sh:181,188 | T18 configmap_operations_target_run_namespace | KILLED |
| 5 | Revoke uses `delete configmap` instead of JSON patch | api-key.sh:243 | T22 revoke_command_removes_only_entry | KILLED |
| 6 | Remove `--max-time` from curl (via quickstart) | quickstart.sh:325 | TestQuickstartCurlMaxTime | KILLED |
| 7 | Pass API key in curl argv `-H "Authorization: Bearer ${API_KEY}"` | quickstart.sh:328 | TestQuickstartAPIKeyNotInArgv | KILLED |

## quickstart.sh Mutations

| # | Mutation | File:Line | Test | Result |
|---|----------|-----------|------|--------|
| 8 | Remove `$#` checks (allow any args) | quickstart.sh:235-250 | TestQuickstartUnknownArg, TestQuickstartTooManyArgs | KILLED |
| 9 | Remove CLEANUP_FILES registration | quickstart.sh:316,435 | TestQuickstartCleanupFilesRegistered | KILLED |
| 10 | Add kubeconfig to CLEANUP_FILES | quickstart.sh:304 | TestQuickstartKubeconfigSurvivesCleanup | KILLED |
| 11 | Remove cleanup trap | quickstart.sh:120 | TestQuickstartCleanupFilesRegistered | KILLED |
| 12 | Empty string arg not rejected | quickstart.sh:240 | TestQuickstartEmptyArg | KILLED |

## upgrade-test.sh Mutations

| # | Mutation | File:Line | Test | Result |
|---|----------|-----------|------|--------|
| 13 | `crd_has_field` reads stderr (use `2>&1`) | upgrade-test.sh:170 | TestCrdHasFieldHelpers/warning_on_stderr_ignored | KILLED |
| 14 | `crd_has_field` treats NotFound as "absent" | upgrade-test.sh:178 | TestCrdHasFieldHelpers/notfound_is_error | KILLED |
| 15 | KEEP reports fixed list (not tracking create/delete) | upgrade-test.sh:88-105 | TestKEEP1SurvivorReporting | KILLED |
| 16 | Restore old GatesSkipped absence assertion for TEST 4 | upgrade-test.sh:762-768 | TestGatesSkippedAssertion | KILLED |

## Mutation Details

### M1: apply --server-side instead of create
```bash
# Before (correct):
kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" create -f - <<EOF
# After (mutation):
kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" apply --server-side -f - <<EOF
```
Test T19 fails: "expected create -f call for single write"

### M2: Forbidden treated as NotFound
```bash
# Before (correct):
elif echo "$CM_OUTPUT" | grep -q "NotFound"; then
  CM_EXISTS=false
else
  # Forbidden, network error, etc. — surface the real error.
  echo "error: failed to read ConfigMap..." >&2
# After (mutation - remove else branch):
elif echo "$CM_OUTPUT" | grep -q "NotFound"; then
  CM_EXISTS=false
fi
# Falls through to create
```
Test T26 fails: script doesn't surface Forbidden error

### M3: Label value "false" accepted
```bash
# Before (correct):
if [[ "$HAS_LABEL" != "true" ]]; then
# After (mutation):
if [[ -z "$HAS_LABEL" ]]; then
```
Test T27 fails: script doesn't reject label="false"

### M4: Write to source namespace
```bash
# Before (correct):
kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" patch configmap
# After (mutation):
kubectl --context "$CONTEXT" -n "$NAMESPACE" patch configmap
```
Test T18 fails: ConfigMap operation targets wrong namespace

### M5: Revoke deletes whole ConfigMap
```bash
# Before (correct):
kubectl ... patch configmap "$CONFIGMAP_NAME" --type=json -p '[{"op":"remove"...
# After (mutation):
kubectl ... delete configmap "$CONFIGMAP_NAME"
```
Test T22 fails: "revoke should not delete the whole configmap"

### M6: Remove curl --max-time
```bash
# Before (correct):
curl -s -w '%{http_code}' -o "${resp_file}" --max-time 30 \
# After (mutation):
curl -s -w '%{http_code}' -o "${resp_file}" \
```
Test fails: "no curl call with --max-time found"

### M7: API key in argv
```bash
# Before (correct):
-H @"${API_KEY_FILE}" \
# After (mutation):
-H "Authorization: Bearer ${API_KEY}" \
```
Test fails: "API key must not be passed in curl argv"

### M8-M12: quickstart.sh argument handling
Removing the `$# -eq 0` / `$# -eq 1` checks allows arbitrary args through.
Tests verify unknown, empty, and multiple args are rejected.

### M13: crd_has_field reads stderr
```bash
# Before (correct):
stdout_out=$(kubectl ... 2>"${stderr_out}") && exit_code=0 || exit_code=$?
# After (mutation):
stdout_out=$(kubectl ... 2>&1) && exit_code=0 || exit_code=$?
```
Test fails: stderr warning counts as field present

### M14: crd_has_field treats NotFound as absent
```bash
# Before (correct):
if [ $exit_code -ne 0 ]; then
  die "API error reading CRD ${crd}: ${stderr_content}"
fi
# After (mutation):
if [ $exit_code -ne 0 ]; then
  return 1  # treat as absent
fi
```
Test fails: NotFound should cause error, not "absent"

### M15: KEEP reports fixed list
```bash
# Before (correct):
if $CLUSTER_1_CREATED && ! $CLUSTER_1_DELETED; then
  survivors+="    CLUSTER_1=..."
fi
# After (mutation):
survivors+="    CLUSTER_1=..."  # always report
```
Test fails: uncreated clusters reported

### M16: Restore GatesSkipped absence assertion
```bash
# Before (correct - in TEST 4):
if [ "${gs_status}" != "True" ] || [ "${gs_reason}" != "NoGatesDeclared" ]; then
  die "..."
fi
# After (mutation):
if [ -n "${gs_status}" ]; then
  die "..."  # expect absent, not True/NoGatesDeclared
fi
```
Test fails: summary must state "GatesSkipped=True/NoGatesDeclared"

## Summary

All 16 mutations were KILLED by the test suite. No mutations survived.
