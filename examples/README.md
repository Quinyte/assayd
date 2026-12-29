# Learn assayd by example

assayd asks a new version of your agent some questions before it gets any callers. If an answer is wrong, the new version is held back and the old one keeps answering.

These examples show that on your own machine, first with a ready-made agent, then with yours, then with tools. The last one shows one agent asking another. You need Git, Docker, kind, kubectl, helm, jq, openssl, curl, make and Bash. None of them needs a model API key, or an account anywhere.

Run every command from the repository's root.

## 1. See it work

```bash
make quickstart
```

This makes a small Kubernetes cluster in Docker, installs assayd, and starts an agent called `echo`. Then it gives `echo` a bad version, and assayd holds that version back. The first run downloads several images, so it can take five minutes or more.

It ends with `echo` marked `Held`. That is the point, and not a fault: [the echo agent](echo.md) shows why, in about five minutes.

## 2. Run your own agent

```bash
./examples/try.sh examples/my-agent
```

This is an agent in one small Python file. The command builds it, has assayd check it, and asks it a question. [Your own agent](my-agent/README.md) goes on from there: break it, see it held, then copy the folder and make it yours. It also says how to bring an agent you already have.

## 3. Give an agent tools

```bash
./examples/google-adk/tool-server.sh
```

```bash
./examples/try.sh examples/google-adk "use echo_text: hello"
```

The first command starts a tool server and approves it. The second runs an agent built with a framework, Google's ADK, and has it use a tool. [Give an agent tools](google-adk/README.md) goes on from there: see it refused a tool, then allow it that one.

## 4. Have one agent ask another

```bash
./examples/agent-to-agent/run.sh
```

This starts three agents. One of them, `orders`, has a list of the agents that may ask it something. `helpdesk` is on the list and gets an answer. `newsletter` is not, and is refused. [Have one agent ask another](agent-to-agent/README.md) goes on from there: let the other one in, then use it in your own agent.

## Clean up

```bash
make quickstart-clean
```

This deletes the cluster and everything the quickstart started.

## Your own cluster

[Installing assayd](../docs/install.md) comes first. Then [echo on your own cluster](echo.md#on-your-own-cluster) is the smallest way to see that it works.

## What is in this folder

| File | What it is |
|---|---|
| [`echo.md`](echo.md) | The echo agent, step by step |
| [`echo-agent.yaml`](echo-agent.yaml) | The echo agent |
| [`echo-suite.yaml`](echo-suite.yaml) | The one question it has to answer correctly |
| [`bad-revision.yaml`](bad-revision.yaml) | A version of it that gets the question wrong |
| [`multi-check-suite.yaml`](multi-check-suite.yaml) | Four questions for the same agent, showing both kinds of check: `contains` and `equals` |
| [`my-agent/`](my-agent/README.md) | Your own agent, in one Python file |
| [`google-adk/`](google-adk/README.md) | An agent built with Google ADK, with tools |
| [`agent-to-agent/`](agent-to-agent/README.md) | One agent asks another, which lists who may ask it |
| [`try.sh`](try.sh) | Builds and runs an agent from a folder on the quickstart's cluster |
| [`api-key.sh`](api-key.sh) | Makes an API key for calling an agent |
