# The echo agent

`echo` answers `echo: hello` when you send it `hello`. `make quickstart` starts it, then gives it a bad version. Here you see how assayd caught that, and put it right. After the quickstart, allow about five minutes.

Run every command from the repository's root. If you have not run the quickstart yet, that comes first:

```bash
make quickstart
```

Then point `kubectl` at that cluster. This lasts until you close the terminal:

```bash
export KUBECONFIG="${TMPDIR:-/tmp}/assayd-quickstart-assayd-quickstart/kubeconfig"
```

## 1. See what is held

```bash
kubectl --context kind-assayd-quickstart get agents
```

```text
NAME   PHASE   ACTIVE       CANDIDATE    EVAL   COST/DAY   AGE
echo   Held    52772898de   76f14470de   0/1               60s
```

`echo` has two versions, and each has a short code. Yours can differ from these. The one under `ACTIVE` is the good one, and it answers every caller. The one under `CANDIDATE` is new. It got 0 of 1 questions right, so it gets no callers. `Held` is about that one.

## 2. See why

assayd keeps the questions that a version got wrong, and why:

```bash
kubectl --context kind-assayd-quickstart get agent echo -o jsonpath='{range .status.eval.cases[*]}{.id}: {.outcome}, {.reason}{"\n"}{end}'
```

```text
echo-hello: Failed, Mismatch
```

The question is in [`echo-suite.yaml`](echo-suite.yaml): send `hello`, and the answer must contain `echo: hello`.

[`bad-revision.yaml`](bad-revision.yaml) is the good version with one more setting:

```yaml
      - name: ANSWER_PREFIX
        value: "wrong: "
```

It answers `wrong: hello`, so assayd held it back.

## 3. Put it right

Apply the good version again:

```bash
kubectl --context kind-assayd-quickstart apply -f examples/echo-agent.yaml
```

Look again after a few seconds. `echo` is `Ready`, with no version waiting:

```bash
kubectl --context kind-assayd-quickstart get agents
```

Now bring the bad version back:

```bash
kubectl --context kind-assayd-quickstart apply -f examples/bad-revision.yaml
```

It is held again, and at once. assayd remembers that this version got this question wrong, so it does not ask again. `EVAL` stays empty this time, because nothing was asked.

## 4. Call it yourself

Callers go through the gateway, and need an API key. In a second terminal, set `KUBECONFIG` as above, then open a way in and leave it running:

```bash
kubectl --context kind-assayd-quickstart -n assayd-gateway port-forward svc/assayd 18080:8080
```

Back in the first terminal, make a key:

```bash
./examples/api-key.sh --context kind-assayd-quickstart --namespace default --agent echo --gateway-url http://localhost:18080
```

It prints the key and a `curl` command that uses it. Run that command. The answer has `echo: hello` in it, from the good version, while the bad one is still held. A new key can take up to two minutes to work, and until then the gateway answers `authentication failed`.

Next: [run an agent of your own](my-agent/README.md).

## On your own cluster

This needs a cluster with [assayd and its gateway installed](../docs/install.md). Open a new terminal, so that `kubectl` uses your own settings again and not the quickstart's. Say which cluster, and pick a new namespace:

```bash
export CONTEXT=my-cluster
export NAMESPACE=echo-demo
kubectl --context "$CONTEXT" create namespace "$NAMESPACE"
```

Apply the question first, then the agent. Then wait while assayd checks it and opens the gateway to it:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/echo-suite.yaml
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/echo-agent.yaml
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent echo --for=jsonpath='{.status.auth.mode}'=apikey --timeout=10m
```

The agent stays `Degraded`, with the reason `ApiKeySourceEmpty`, until its namespace has a key. One key works for every agent in the namespace. Make it, then wait for the agent to be ready:

```bash
./examples/api-key.sh --context "$CONTEXT" --namespace "$NAMESPACE" --agent echo --gateway-url http://localhost:18080
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent echo --for=condition=Ready --timeout=5m
```

To call it, open a way in as in step 4, with your own cluster's `--context` and your gateway's namespace and Service. Then run the `curl` command.

To see a version held, apply the bad one:

```bash
kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/bad-revision.yaml
kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent echo --for=jsonpath='{.status.eval.verdict}'=Failed --timeout=5m
```

To remove it all, delete the namespace. That can take a few minutes, because the gateway lets go of the agent first:

```bash
kubectl --context "$CONTEXT" delete namespace "$NAMESPACE"
```

### What api-key.sh needs

The script writes the key's hash to a ConfigMap in the agent's run namespace, which assayd makes and names. Whoever runs it needs two things.

**RBAC:**

- `list` on namespaces, to find the run namespace.
- `get`, `create` and `patch` on ConfigMaps in the run namespace, to read the set of keys and add to it.
- `get` on HTTPRoutes in the run namespace, to read the agent's hostname.

**Admission:** the chart refuses key writes from anyone not in `admission.apiKeyWriters`. [Install §4](../docs/install.md#4-api-keys) says how to set it, and what to list on kind.

The script also prints a command that revokes the key it made, and no other.
