# Run agents

Run an AI agent as an isolated workload: limit what it can reach, keep credentials away from it, and record what it
does. For a first example, follow [Run a local model and an agent](local-ai.md).

An agent is any container image in which a model decides the next action. a4s requires no framework, SDK or library.

> Token budgets, tool grants and task queues are [designed](agent-workloads.md) but not enabled. Do not rely on them.

## What a4s enforces

| Risk | Enforced by a4s | Your responsibility |
| --- | --- | --- |
| Data exfiltration | Connections and DNS lookups outside the network policy are denied | An agent with `--internet` can send data to any address on ports 80 and 443 |
| Credential theft | Secrets are decrypted only on the assigned node and never appear in goals, events or a4s logs | An agent can disclose any secret that you mount. [Isolate provider keys](#isolate-provider-keys) |
| Excessive cost | CPU, memory and job duration are limited | Token spend: use a [model gateway](#isolate-provider-keys) or provider limits |
| Host compromise | No capabilities, no privilege escalation, seccomp. Workloads with `containers` also run as an explicit non-root user with a read-only root file system | Containers share the host kernel. Run untrusted code in a virtual machine |
| Infrastructure changes | The agent has no access to the control plane | [Do not give it an operator key](#manage-infrastructure-with-an-agent) |

## Create a goal

```bash
a4s new researcher --image ghcr.io/example/researcher:1.4 --user 10001:10001 --memory 512 \
  --to model:8080 --to search:8888 --volume researcher-memory:/memory \
  --env OPENAI_BASE_URL=http://model.a4s.internal:8080/v1 > researcher.json
sudo a4s submit researcher.json --wait
```

- Without `--port` the agent accepts no connections and is ready while its process runs.
- Its root file system is read-only. Write to a volume, or to [`scratch`](goal-reference.md) for temporary files.
- `--env` values are readable by anyone who can read the goal. Use [secrets](apps.md#use-secrets) for credentials.
- Set `"node_loss": "wait"` in the workload if the agent must never run twice, for example because it polls for
  messages.

## Limit network access

`a4s new` writes a network policy that denies everything you do not list. In production, a4s rejects a goal without a
network policy.

| Access | Flag | Policy entry |
| --- | --- | --- |
| Another workload | `--to NAME:PORT`, and `--from` on the other goal | `{"to_workload": "model", "port": 8080}` |
| One address range | | `{"to_cidr": "192.0.2.10/32", "port": 443}` |
| The internet, ports 80 and 443 | `--internet` | `{"to_cidr": "0.0.0.0/0", "port": 443}` |

Policies match addresses, not domain names. You cannot allow only `api.example.com`.

An agent that has private data, reads untrusted content and can reach the internet can be made to leak that data through
prompt injection. Do not combine all three in one agent:

- Provide web search through a separate workload, such as SearXNG.
- Run browsing in an agent without credentials or private data.
- Reach hosted models through a gateway, as described in the next section.

## Isolate provider keys

An agent that calls a hosted model directly needs a provider key and internet access. Give both to a separate gateway
workload, such as [LiteLLM](https://docs.litellm.ai/docs/proxy/users) or [agentgateway](https://agentgateway.dev/docs/):

```bash
a4s new llm-gateway --image ghcr.io/example/llm-gateway:2.0 --port 4000 --from researcher --internet > llm-gateway.json
a4s new researcher --image ghcr.io/example/researcher:1.4 --to llm-gateway:4000 > researcher.json
```

![In this optional setup, a researcher can reach only a separate gateway workload on port 4000. The gateway holds the provider credential and calls the hosted API. The agent has no direct route to the provider.](assets/provider-gateway.svg)

- The gateway stores the provider key and issues the agent a key that works only at the gateway.
- The gateway enforces the token budget. The network policy prevents the agent from bypassing it.
- You can change the provider, or switch to a local model, without changing the agent.

a4s does not test these gateways. A built-in gateway is on the [roadmap](roadmap.md).

## Persist state

`--volume NAME:/path` creates a volume that survives updates and restarts.

- [Back it up](apps.md#back-up-data) with a job that also verifies the restore.
- Updating an agent with a volume requires [an approval](apps.md#update-a-stateful-workload), unless the
  [workload policy](control-protocol.md#workload-grants) allows it.
- Treat stored memory as untrusted input. It can contain injected instructions.

## Run on a schedule

```bash
a4s new briefing --every "0 6 * * *" --image ghcr.io/example/briefing:1.0 --to model:8080 > briefing.json    # daily, UTC
a4s new cleanup --once --image ghcr.io/example/cleanup:1.0 --to model:8080 > cleanup.json                    # one run
```

Set `"deadline": "15m"` in `schedule` to stop a run that does not finish. Runs do not overlap, and a failed run is not
retried unless you set `retries`. See [Run jobs](apps.md#run-jobs).

## Update an agent

- Pin the image by digest, and pin the exact version of a hosted model.
- Store the prompt in the image or in [`configs`](goal-reference.md), so that every change is a commit.
- [Follow an image registry](apps.md#follow-an-image-registry) to update automatically. a4s rolls back an image that
  does not become ready.
- Define a readiness probe that checks access to the model, with `--ready PATH` or the field
  [`ready`](control-protocol.md#containers). Without one, an agent with an expired key still counts as ready.

## Audit an agent

```bash
sudo a4s logs researcher --follow       # output of the agent
sudo a4s events --goal researcher       # decisions and actions of a4s
sudo a4s diagnose researcher            # why the goal is not met
```

`a4s logs` escapes control characters, so output cannot manipulate your terminal. Do not pass agent logs to another
agent as trusted instructions.

## Manage infrastructure with an agent

An agent can propose infrastructure changes through Git without access to a4s:

1. Keep [goals in a Git repository](apps.md#deploy-from-git). Give the agent a token that can only open pull requests.
2. Run `a4s check` in CI. It validates the goals and reports what a change removes.
3. Merge after a review.
4. The kernel validates every action. Public routes, removals and data changes still require an operator's approval.

Give the agent read access to [metrics](operations.md#monitoring) and logs. Do not give it an operator key: read-only
keys are [not supported](project-status.md).

a4s uses a language model in one optional place. With `ANTHROPIC_API_KEY` set, `a4s diagnose --event-log PATH --goal
GOAL` asks a model to explain why a goal is not met. The model cannot propose or execute actions. See [which data it
receives](security.md#model-assisted-diagnosis).
