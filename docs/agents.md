# Running agents

How to run an AI agent on a4s so that it can do its work and little else. [A local model and an agent](local-ai.md) is
the ten-minute version, with commands that run. This page is for the agent that you want to keep.

An agent here is any program that lets a model decide what it does next. a4s does not care which framework it is
made with, and it needs no library of a4s. For a4s it is a container that nobody should have to trust.

**What this page describes works today.** Budgets in tokens, tools that need permission and queues of tasks are
[designed and tested as a library](agent-workloads.md), and no server turns them on yet. Do not count on them.

## What holds, and what is left to you

| Risk | What a4s does | What is left |
| --- | --- | --- |
| It sends data to a stranger | Denies every connection that is not in the goal, both ways, and does not look up names for one that may not go out | With `--internet` it can reach every address on ports 80 and 443. See [below](#what-it-may-reach) |
| It gives away its keys | Opens them only on its node, never writes them into goals, events or logs of a4s | A key that it holds can be talked out of it. [Give it none](#keep-the-key-of-the-provider-away-from-it) |
| It spends too much | Limits memory, and time for a job | Money: [a gateway for models](#keep-the-key-of-the-provider-away-from-it), or a limit at the provider |
| It breaks out of its container | No capabilities, no new privileges, seccomp, a user that is not root, a read-only root | It shares the kernel of the host. One that runs code from strangers belongs into a virtual machine |
| It changes your servers | It has no key and no way to ask a4s for anything | [Do not give it one](#let-an-agent-look-after-the-servers) |
| It does something wrong within its rights | Logs what it printed | Whatever the services it may call let it do |

## Write its goal

```bash
a4s new researcher --image ghcr.io/example/researcher:1.4 --user 10001:10001 --memory 512 \
  --to model:8080 --to search:8888 --volume researcher-memory:/memory \
  --env OPENAI_BASE_URL=http://model.a4s.internal:8080/v1 > researcher.json
```

- Without `--port` it listens nowhere, which is right for an agent that only asks others. It counts as ready while its
  process runs. With a port it needs to answer there.
- Such a goal is in the form with [`containers`](control-protocol.md#several-containers). Its root is
  read-only: what the agent writes goes to its volume, or to [`scratch`](goal-reference.md) that is
  gone with the copy.
- `--env` is for settings. Everybody who can read the goal can read them, so keys go [elsewhere](#give-it-a-key).
- What follows `--` are arguments for the program.

An agent that polls for messages must not run twice, or both answer. Put `"node_loss": "wait"` into its workload: then no
second copy starts while the first could still be alive.

## What it may reach

Nothing, until the goal says so. `--to` names a workload and its port. The other side has to agree with `--from`, so
an agent cannot give itself access to a database by asking for it.

`--internet` opens ports 80 and 443 to every address. **Rules are about addresses and not about names:** there is no
way to say "only api.example.com" here. So an agent with it can send what it knows to anybody. Better:

| It needs | Give it |
| --- | --- |
| A model | [A local one](local-ai.md), or [a gateway](#keep-the-key-of-the-provider-away-from-it) that has the way out in its place |
| To search | A search engine such as SearXNG as a workload of its own. The agent sees results, and no page of its own choice |
| One service with a fixed address | That address: `{"to_cidr": "192.0.2.10/32", "port": 443}` in `egress` |
| To read pages that it chooses | `--internet`, in an agent that has no keys and no private data. Another one without `--internet` has those |

The last line is the one to think about. Private data, text from strangers, and a way out: an agent with all three can be
made to leak the first by the second through the third. **Split it, so that no agent has all three.**

## Give it a key

Secrets are files that [sops](https://getsops.io) encrypts for one node, beside the goal in Git.
[Running apps](apps.md#giving-a-service-its-secrets) has the steps. Give each agent a key of its own, with as few rights as
the service allows. Then taking it away hits one agent.

### Keep the key of the provider away from it

![In this optional setup, a researcher can reach only a separate gateway workload on port 4000. The gateway holds the provider credential and calls the hosted API. The agent has no direct route to the provider.](assets/provider-gateway.svg)

An agent that calls a hosted model needs a key that costs money and a way out to the internet. It should have neither.
Put a gateway for models in between, such as [LiteLLM](https://docs.litellm.ai/docs/proxy/users) or
[agentgateway](https://agentgateway.dev/docs/):

```bash
a4s new llm-gateway --image ghcr.io/example/llm-gateway:2.0 --port 4000 --from researcher --internet > llm-gateway.json
a4s new researcher --image ghcr.io/example/researcher:1.4 --to llm-gateway:4000 > researcher.json
```

- The gateway has the key of the provider as a secret. The agent gets one that is only good at the gateway.
- The gateway counts tokens and stops the agent at its budget. a4s sees to it that there is no way around the gateway.
- Changing the provider, or going to a local model, does not touch the agent.

Both projects are made by others, and CI of a4s does not test them. One that is part of the node is
[the next step](roadmap.md).

## Give it a memory

`--volume NAME:/path` survives updates and restarts. It holds what the agent has learned, so back it up like a database, with
[a job that proves the copy can be restored](apps.md#backing-up-the-data-of-an-app). Changing an agent that has a volume waits for
[an approval](apps.md#updating-a-service-that-has-a-volume), unless the policy of the server allows it.

What an agent remembers can also be what somebody has planted there. A backup is the way back.

## How long, and how often

An agent with a task and an end is a job:

```bash
a4s new briefing --every "0 6 * * *" --image ghcr.io/example/briefing:1.0 --to model:8080 > briefing.json    # daily, in UTC
a4s new cleanup --once --image ghcr.io/example/cleanup:1.0 --to model:8080 > cleanup.json                    # one time
```

In its `schedule`, `"deadline": "15m"` ends a run that goes in circles, and a run that is due while one is active is left
out. A run that fails is not repeated unless `retries` says so: an agent that acts twice can do harm twice. `a4s status` shows when the
last good run was.

## Change it

The model and the prompt make an agent what it is, as much as its code. Keep the prompt in the image or
in [`configs`](goal-reference.md) of the goal, and name the exact version of a hosted model. Then every change is a commit, and `git revert` is
the way back. The image can [follow its registry](apps.md#updates-from-an-image-registry), and is undone if the agent does not start.

"Running" does not mean "answering". An agent whose key has expired looks healthy from outside. If it has a port, let its
[health check](control-protocol.md#several-containers) say whether it can reach its model.

## See what it did

```bash
sudo a4s logs researcher --follow          # what it printed
sudo a4s events --goal researcher          # what a4s decided and did about it
sudo a4s diagnose researcher               # why it is not met
```

An agent can print what somebody made it say. `a4s logs` shows control characters and does not obey them, so a
line of a log cannot take over your terminal. Do not feed such a log to another agent as if it were instructions.

## Let an agent look after the servers

An agent can also be the one who runs things. It works through Git, where a proposal is a commit, and gets no key of a4s:

1. The [goals are in a repository](apps.md#goals-from-a-git-repository). The agent has a token that may open pull requests, and no more.
2. CI runs `a4s check` for the pull request. It judges the goals as the server would, and says what a change takes away.
3. A person merges, or a rule of the repository does for what is harmless.
4. The kernel checks each step again. Going public, ending an app and touching data wait for an approval. Approvals are signed with
   an operator key and never come from Git.
5. If a new version never becomes ready, the old one goes on serving.

To know how things are, let it read [metrics](operations.md#monitoring) and a store for logs. **Do not give it an operator key.** There is
no key yet that may only read.

a4s itself asks a model in one place, and only where you have set `ANTHROPIC_API_KEY`: `a4s diagnose` with `--event-log`
has one explain why a goal is not met. It proposes nothing, and what it may see is
[listed](security.md#implemented-model-integration-diagnosis).
