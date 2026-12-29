# Failed starts: what a Pod reports, and what an Agent reports about it

Asked before design 02's amendment A94 relies on the answers ([#411](https://github.com/Quinyte/assayd/issues/411)). What does a Pod's status say when its image cannot be pulled or its container keeps stopping? What does the Agent say then, and does the version that serves keep serving? And what changes with A94's change in place?

- **Date:** 2026-12-28
- **assayd:** main at `16997a9`, and a throwaway prototype of A94 on that commit. The prototype is not in this repository.
- **Cluster:** k3s v1.37.4, one node, containerd 2, with a local image registry. The gateway was off.
- **Raw output:** [`pod-start-failures-2026-12.log`](pod-start-failures-2026-12.log), sections A to H.

**Scope.** One replica per Agent but for two in section H, no gates, no gateway, one Kubernetes version. The images are small test images: one serves an agent card, one exits with code 3 after a set time, one exits with code 0, one runs as root, and one names a command that does not exist. Pull failures came from a digest that the registry does not have. A registry that refuses a login, or that cannot be reached, was not run.

## A: what a Pod reports

The container's state, in the order seen. The kubelet moves between the last two states of each row for as long as the fault lasts.

| Fault | States |
|---|---|
| The image does not exist | waiting `ErrImagePull`, waiting `ImagePullBackOff` |
| The process exits with code 3 | running and **ready**, terminated `Error`, waiting `CrashLoopBackOff` |
| The process exits with code 0 | the same, with `Completed` |
| Over its memory limit | the same, with `OOMKilled` |
| The command is not in the image | waiting `RunContainerError`, waiting `CrashLoopBackOff`, with a last termination of `StartError` |
| The image runs as root | waiting `CreateContainerConfigError`, and it stays there |

The Pod has no readiness probe, so a container counts as ready from the moment it runs until it exits.

## B: what the Agent reports on main

| Agent | What happened |
|---|---|
| New, with an image that does not exist, runs as root, or has a wrong command | `Pending`, `Ready=False/WorkloadNotAvailable`, "has no available replicas yet". No cause |
| Serving, then given an image that does not exist | The old version kept serving. `Progressing` said "is rolling out". No cause |
| **Serving, then given an image that exits after 1 s, or after 5 s** | **The broken version was promoted within about 1 s, in place of the healthy one.** `Ready` then went false and true again on every restart: `Ready=False` four and five times in about 2 minutes |
| New, with an image that exits after 1 s, or at once with code 0 | Became active, then the same: `Ready=False` four and five times after that |

The Deployment has no `minReadySeconds`, so one ready instant makes the replica available, and an available candidate is promoted.

## C: the same with A94's change

Fifteen Agents in one run. Every message is in the log, whole.

| Agent | What happened |
|---|---|
| New, with each of five faults: no such image, exits after 1 s, runs as root, wrong command, exits with code 0 | `Pending`, and the message named the cause and the image. Five Agent events each, the last of them the write that named the cause, and none in the rest of the run, 125 s or more and four restarts |
| New, exits after 1 s, and from 8 s on its registry says that the image does not exist | The same five events. The Pod went on to fail its pull, and the message kept naming the stops |
| Serving, then given an image that exits after 1 s, one that exits after 5 s, and one that does not exist | The old version kept serving, `Ready=True` throughout. `Progressing` named the cause 4 s, 12 s and 1 s after the change. One write for the cause |
| The first of those, put back to its healthy spec | The cause was gone 0.1 s later, `Progressing=False/RolloutComplete` |
| Serving, given an image that does not exist, then a healthy image and a Secret that does not exist | The pass stopped at the Secret, `Ready=False/EnvSourceUnresolved`, and the sentence about the image was gone from `Progressing` in the same write |
| New, with an image that was pushed 23 s later | The cause was gone when the container started. `Ready=True` 9.6 s after that |
| Serving, then given another healthy version | Promoted 9.8 s after it became the candidate |
| **Upgrade.** Two Agents made under main's operator, then the changed one took over | Every Deployment got `minReadySeconds: 10`, the older version's too. The healthy Agent kept its Pod and stayed `Ready=True` |
| **Rollback.** One of those two, pinned to its older version, which exits after 1 s | Not promoted. The version that served kept serving, and `Progressing` named the cause |

**G: a memory limit too low for the container, set on the serving version.** At `4Mi` the new Pod could not start (`StartError`). The old one kept serving, with `Ready=True`, and 1.4 s later the `Ready` message named the cause after "is serving". At `64Ki` and `1Mi` the Pod stayed in `ContainerCreating`, because its sandbox could not be made, and no sentence appeared.

In an earlier run of the prototype, a Pod made by hand in the run namespace, with one Agent's labels and another image name, did not get its image name into any message: the operator takes that name from its own Deployment. (Seen at the time. The log does not hold it.)

Two more things were measured on a prototype that differed in wording and in where the image name came from:

- **D: a container that exits after 25 s** became available 9 s after a restart, and `Ready` then went false again when it exited, as on main. (That its first start had it promoted was seen at the time. The log begins later.)
- **E: a serving Agent whose only Pod was deleted** was `Ready=False` for 9.5 s. The new Pod runs, and gets traffic, for most of that time.

## H: the last version of the change

Two independent reviews of A94 changed its rules. Sections C and G ran before the second one. This run is with the rules as they now stand: a container that has run for 10 seconds has no fault, a serving revision's message leaves out a container whose last run was that long, a refused window write does not stop a pass, and a promotion waits until the Deployment controller has seen the last write.

| Agent | What happened |
|---|---|
| New, with no such image, and exiting after 1 s and after 8 s | Named the cause after 1.5 s, 4 s and 18 s, one write each, none in the rest of the 94 s. None became active |
| New, exiting after 9.4 s | Became active at 10.7 s, then changed on every restart. The window is not a full 10 seconds |
| Three replicas, one container stopped twice by hand within 3 s | The `Ready` message named the stops, and dropped them once the container was available again. Then a CPU request that no node can meet left a new Pod waiting: the message stayed "is serving", and did not blame the healthy Pod with two restarts |
| Two replicas, one container stopped three times by hand, each time after it had run for more than 10 s | No write at all after the Agent became active |
| Serving, given a memory limit of `4Mi` | Kept serving, and the `Ready` message named the cause 2.4 s later |
| The API server refuses updates to its first version's Deployment, then it gets a healthy new version | The new version was promoted as usual. The operator logged the refused write |

## F: the operator without the new permission

The log says `pods is forbidden` on every retry. No Agent is reconciled. Two minutes after its start the operator exits with a cache timeout, and that last line names another kind, not Pods. It then starts again and does the same.

## Not measured

- More than three replicas, a gated Agent, or an Agent behind the gateway.
- A cluster with many Pods. The label selector is sent with the list and the watch, so the API server filters, but its cost there was not measured.
- Any Kubernetes version but 1.37.4.
