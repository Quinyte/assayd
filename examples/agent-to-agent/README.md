# Have one agent ask another

Three agents. `helpdesk` asks `orders` about an order and gets the answer, because `orders` has it on its list. `newsletter` asks the same thing and is refused, because it is not on the list.

Run every command from the repository's root. If you have not run the quickstart yet, that comes first:

```bash
make quickstart
```

No model API key is needed: the agents answer with fixed rules.

## 1. Run it

```bash
./examples/agent-to-agent/run.sh
```

It starts the three agents, one after the other. Then `helpdesk` is asked where order 1042 is. It does not know, so it asks `orders`:

```text
    I asked orders: Order 1042 ships on Friday.
```

`newsletter` is asked the same. It is `helpdesk` under another name, with the same code, so it asks `orders` too:

```text
    I asked orders: refused, this agent is not on the list of orders (HTTP 403)
```

The gateway refused that call. `orders` never saw it.

You can ask `helpdesk` something else:

```bash
./examples/try.sh examples/agent-to-agent/helpdesk "Where is order 1043?"
```

```text
    I asked orders: Order 1043 was delivered on Monday.
```

## 2. Let the other one in

The list is at the end of [`orders/agent.yaml`](orders/agent.yaml). Add a line below `- name: helpdesk`, lined up with it:

```yaml
      agentCallers:
        - name: helpdesk
        - name: newsletter
```

Run it again:

```bash
./examples/agent-to-agent/run.sh
```

Now `newsletter` gets the answer too:

```text
    I asked orders: Order 1042 ships on Friday.
```

`orders` is still the same version: a change to this list makes no new one. Take the line out and run it again, and `newsletter` is refused again.

## 3. Use it in your own agent

Say you made an agent `weather` in [Your own agent](../my-agent/README.md#3-make-it-yours), and it should ask `orders` too. That takes three changes.

**`orders` lists who may ask it.** Add `weather` to the list in [`orders/agent.yaml`](orders/agent.yaml), and run `orders`:

```yaml
      agentCallers:
        - name: helpdesk
        - name: weather
```

```bash
./examples/try.sh examples/agent-to-agent/orders
```

**`weather` names whom it asks.** Add this at the end of `examples/weather/agent.yaml`:

```yaml
  agents:
    - name: orders
```

**The code asks.** In `examples/weather/agent.py`, add the `import` lines of [`helpdesk/agent.py`](helpdesk/agent.py) that yours does not have, and copy its `ask()` in below `answer()`. Then use it in `answer()`. It takes the other agent's name and a question, and returns the answer as text:

```python
def answer(question):
    return f"Hello, {question}! " + ask("orders", "Where is order 1042?")
```

Your question in `agent.yaml` still has to get the right answer. This one keeps the `Hello, Ada` that it looks for. Run `weather`:

```bash
./examples/try.sh examples/weather
```

```text
    Hello, Ada! Order 1042 ships on Friday.
```

There is no password to make or to store. assayd gives `weather` a token that is good only for `orders`, and `ask()` sends it. The gateway reads from the token which agent is asking, and looks for its name on the list.

If the agent that gets asked is yours too, its `agent.yaml` needs the whole `expose` block from the end of `orders/agent.yaml`, with `auth: apikey`.

`ask()` works with an agent that speaks A2A the way `my-agent` does. One built with a framework may speak A2A's other form, JSON-RPC, as [the Google ADK example](../google-adk/README.md) does. For that one use an A2A client library. It must not follow the address in the other agent's card, where the token is not good: [the agent contract](../../docs/agent-contract.md#calling-another-agent-design-37) says what to send, and where.

## If it does not work

| The answer | What it means |
|---|---|
| `no token for orders` | The agent that asks does not name the other one under `agents`. |
| `refused` (HTTP 403) | The agent that gets asked has a list, and this agent is not on it. |
| `no answer (HTTP 404)` | There is no such agent, it has no list, or no version of it has passed its questions yet. Or it speaks JSON-RPC, as said above. |
| `no answer (HTTP 500)` | Its list is changing, or is not in force. Ask again. If that does not help, see what assayd says about it, as below. |
| `no answer`, with anything else | The gateway or the other agent did not answer in the expected way. |
| None, and an error in your agent's log | The other agent answered with something that is not A2A. |

This prints what assayd says about the list of `orders`: who may call it, or what is wrong.

```bash
kubectl --kubeconfig "${TMPDIR:-/tmp}/assayd-quickstart-assayd-quickstart/kubeconfig" get agent orders -o jsonpath='{.status.conditions[?(@.type=="AgentCallersApplied")].message}'
```

[Calling another Agent](../../docs/agent-contract.md#calling-another-agent-design-37) has every rule.

## What to know

- **The list is about agents, not people.** Whoever has an API key can still ask `orders`: a person, a program, or an agent that is not on the list. `try.sh` does exactly that.
- **The list guards the way through the gateway.** Nothing here stops an agent from going around it, straight to the Pod of `orders`.
- **`orders` is not told who asked.** It cannot answer `helpdesk` and `newsletter` differently, and it does not know which person is behind a question.
- **Whoever copies a token can use it.** It works for up to an hour and one minute, and it travels inside the cluster unencrypted. Do not write it to a log.
- **Both agents are in the same namespace.** One in another namespace cannot be on the list.
- **A new version asks the real `orders` while assayd checks it.** So keep questions that change something out of `agent.yaml`.
- **The question in `helpdesk/agent.yaml` does not need `orders`.** If it did, `helpdesk` would fail its check whenever `orders` is away, and assayd does not ask a failed version again by itself. The same holds for your agent: in the example above, `Hello, Ada` is right with or without `orders`.

[Letting Agents call each other](../../docs/install.md#letting-agents-call-each-other) has the rest of the limits.

## The files

| File | What it is |
|---|---|
| [`orders/`](orders/agent.py) | The agent that gets asked, with the list of who may ask |
| [`helpdesk/`](helpdesk/agent.py) | The agent that asks. `ask()` is the part to copy |
| [`run.sh`](run.sh) | Runs both, then runs a copy of `helpdesk` named `newsletter` |

## Clean up

This deletes the cluster and its image registry:

```bash
make quickstart-clean
```

The images you built stay in Docker, as `localhost:5001/orders:dev`, `localhost:5001/helpdesk:dev` and `localhost:5001/newsletter:dev`. The port can be a later one, up to 5010, if 5001 was taken. Remove each with `docker rmi`.
