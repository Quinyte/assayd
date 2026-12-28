# Your own agent

An agent in one small Python file. Run it, break it, then make it yours. After the quickstart, allow about ten minutes.

Run every command from the repository's root. If you have not run the quickstart yet, that comes first:

```bash
make quickstart
```

## 1. Run it

```bash
./examples/try.sh examples/my-agent
```

It ends with the agent's answer:

```text
    passed: 1/1 right
==> asking it through the gateway: Ada
    Hello, Ada!
```

`try.sh` builds the agent and gives it to assayd. assayd first asks it the question in `agent.yaml`. The agent gets callers only because its answer was right.

There are three files:

| File | What it is |
|---|---|
| [`agent.py`](agent.py) | The agent. It answers in `answer()`. The rest makes it speak [A2A](https://a2a-protocol.org), the protocol assayd's agents use. |
| [`agent.yaml`](agent.yaml) | Its name, and the questions it has to answer correctly. |
| [`Dockerfile`](Dockerfile) | How to package it. |

You can ask it something else:

```bash
./examples/try.sh examples/my-agent "Grace"
```

## 2. Break it

In `agent.py`, change `Hello` to `Goodbye`, and run it again:

```bash
./examples/try.sh examples/my-agent
```

assayd holds the new version back, and the one before it still answers:

```text
HELD: this version got a question wrong, so it gets no traffic.
    greets-by-name (Mismatch)
      asked:    Ada
      expected: contains "Hello, Ada"
    The version's own log:
      asked 'Ada', answered 'Goodbye, Ada!'
==> the version before it still answers: Ada
    Hello, Ada!
```

To mend it, do one of these and run it again:

- Change `agent.py` back. assayd already checked that version, so it says `this version already serves`.
- Or change the expected answer in `agent.yaml` to `Goodbye, Ada`. The new version passes and takes over.

## 3. Make it yours

1. Copy the folder: `cp -r examples/my-agent examples/weather`
2. Give the agent its new name. It is in `agent.py` once and in `agent.yaml` three times:
   `sed -i.bak 's/my-agent/weather/' examples/weather/agent.*`
3. Write your own `answer()`. It gets the question as text and returns the answer as text.
4. Write your own questions in `agent.yaml`. Each has an `id`, a `message` and what the answer must contain. To ask for the exact answer, write `equals` in place of `contains`.
5. Run it: `./examples/try.sh examples/weather`

If your `answer()` needs a Python package, add a line to the `Dockerfile` before `COPY`, such as `RUN pip install --no-cache-dir requests`.

Changing only the questions does not test the version that already serves. They are asked of the next version.

### Go back to an earlier version

Put the folder's files back as they were, with Git for example, and run it again. assayd checks that version like any other, and it takes over if it still passes.

### Give it a secret

An agent that calls a model needs an API key. Keep it out of the image: put it in a Kubernetes Secret, and name the Secret in `agent.yaml`.

First point `kubectl` at the quickstart's cluster. This lasts until you close the terminal:

```bash
export KUBECONFIG="${TMPDIR:-/tmp}/assayd-quickstart-assayd-quickstart/kubeconfig"
```

Then run this, paste the key and press Enter. The key does not show:

```bash
read -rs MODEL_API_KEY
```

And make the Secret:

```bash
printf %s "$MODEL_API_KEY" | kubectl --context kind-assayd-quickstart create secret generic model-key --from-file=key=/dev/stdin
```

To change the key later, first run `kubectl --context kind-assayd-quickstart delete secret model-key`, then do the two steps above again.

Name it in the Agent in `agent.yaml`:

```yaml
spec:
  runtime:
    image: AGENT_IMAGE
    env:
      - name: MODEL_API_KEY
        valueFrom:
          secretKeyRef:
            name: model-key
            key: key
```

In `agent.py`, add `import os` at the top and read the key with `os.environ["MODEL_API_KEY"]`.

## Bring an agent you already have

Keep its code. It needs a `Dockerfile` and an `agent.yaml` like the ones here, and it has to do three things:

- Speak A2A 1.0 on port 8080, and say so in its card at `/.well-known/agent-card.json`. The `name` in the card is the one in `agent.yaml`.
- Answer in one response, with a finished task or a message. assayd does not come back for a later answer.
- Run as a user that is not root, given as a number in the `Dockerfile`, such as `USER 1000`. Write no files: the container's disk is read-only.

If it does not work, `try.sh` shows what assayd or Kubernetes says is wrong. [The agent contract](../../docs/agent-contract.md) has every rule.

## Call it yourself

Callers need an API key. `try.sh` makes one and keeps it with the quickstart's other files until `make quickstart-clean`. [`examples/api-key.sh`](../echo.md#4-call-it-yourself) makes one for you, and shows a `curl` command that uses it.

## Take it to a real cluster

`try.sh` works only with the quickstart. On your own cluster you do its steps yourself: push the image to your registry, write its digest in place of `AGENT_IMAGE`, and apply `agent.yaml`. [Installing assayd](../../docs/install.md) starts from there.

## Clean up

This deletes the cluster and its image registry:

```bash
make quickstart-clean
```

The images you built stay in Docker, as `localhost:5001/<name>:dev`. The port can be a later one, up to 5010, if 5001 was taken. Remove each with `docker rmi`.
