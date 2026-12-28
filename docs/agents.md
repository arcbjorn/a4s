# Run agents

Run an AI agent as a workload: connect it to cloud or local models, limit what it can reach and spend, and record what
it does. For a first example, follow [Run an agent on a cloud model](cloud-ai.md) or [Run a local model and an
agent](local-ai.md).

An agent is any container image in which a model decides the next action. a4s requires no framework, SDK or library.

## Create a goal

```bash
sudo a4s secret keys.enc.yaml --set ANTHROPIC_API_KEY
a4s new researcher --image ghcr.io/example/researcher:1.4 --user 10001:10001 --memory 512 \
  --model anthropic/claude-opus-5-6 --keys keys.enc.yaml --tokens-per-day 2000000 \
  --to search:8888 --volume researcher-memory:/memory > researcher.json
sudo a4s submit researcher.json --wait
```

- The agent can connect to the internet and to the workload `search`. See [network access](#limit-network-access).
- Without `--port` the agent accepts no connections and is ready while its process runs.
- Its root file system is read-only. Write to a volume, or to [`scratch`](goal-reference.md) for temporary files.
- `--env` values are readable by anyone who can read the goal. Use [secrets](apps.md#use-secrets) for credentials.
- Set `"node_loss": "wait"` in the workload if the agent must never run twice, for example because it polls for
  messages.

## Choose a model

`--model PROVIDER/MODEL` permits one model. Repeat it for more models and providers. In the file for `--keys`, the entry
of a provider is its name in capitals and `_API_KEY`, such as `QWEN_API_KEY`.

| Provider | Service | API formats |
| --- | --- | --- |
| `anthropic` | Claude | Anthropic |
| `openai` | OpenAI | OpenAI |
| `gemini` | Google Gemini | OpenAI |
| `xai` | Grok | OpenAI |
| `mistral` | Mistral | OpenAI |
| `groq` | Groq | OpenAI |
| `openrouter` | OpenRouter | OpenAI, Anthropic |
| `deepseek` | DeepSeek | OpenAI, Anthropic |
| `qwen` | Alibaba Cloud Model Studio | OpenAI, Anthropic |
| `moonshot` | Kimi | OpenAI, Anthropic |
| `zai` | GLM | OpenAI, Anthropic |
| `minimax` | MiniMax | OpenAI, Anthropic |
| Name of a workload | A [local model](local-ai.md), such as llama.cpp or vLLM | OpenAI, and Anthropic if the server supports it |

> **What is tested:** address and authentication of every provider, up to the rejection of an invalid key, and the
> Python SDKs of Anthropic and OpenAI against a simulated provider. Token counting follows the documented formats. It has
> not been verified against the invoice of a provider: compare them before you rely on a budget.

`qwen`, `moonshot`, `zai` and `minimax` use the international addresses. For another region or any other provider, edit
the goal:

```json
"models": {
  "providers": [
    {
      "name": "moonshot",
      "base_url": "https://api.moonshot.cn",
      "models": [{"name": "MODEL"}],
      "key": {"name": "keys", "key": "MOONSHOT_API_KEY"}
    },
    {
      "name": "other",
      "base_url": "https://llm.example.com/v1",
      "format": "openai",
      "models": [{"name": "*"}],
      "key": {"name": "keys", "key": "OTHER_API_KEY"}
    }
  ]
}
```

`base_url` requires HTTPS and a public address. For a server in a private network, use its IPv4 address: names that
resolve to private addresses are rejected, and so are addresses of the node itself. See
[`models`](goal-reference.md#modelaccess) for all fields.

## Connect the agent

a4s runs a **model gateway** on each node. The agent sends its requests there instead of to the provider:

![An agent, app or job without a key sends a request to the model gateway on its node. The gateway checks the model and the budget, adds the key and forwards the request to a cloud provider or a local model. For everything else the workload uses the internet, or only the hosts that you name.](assets/model-gateway.svg)

a4s sets these variables in every container of a workload with `models`, unless the goal sets them itself:

| Variable | Value |
| --- | --- |
| `OPENAI_BASE_URL` | Address of the first provider in the goal with the OpenAI format |
| `ANTHROPIC_BASE_URL` | Address of the first provider with the Anthropic format. A workload is used only if no other provider has this format |
| `OPENAI_API_KEY`, `ANTHROPIC_API_KEY` | A placeholder, because the SDKs require a value |
| `A4S_MODELS_URL` | Address of the gateway, `http://models.node.a4s.internal:7470` |

The SDKs of OpenAI and Anthropic read them, so an agent that uses one needs no change. For Gemini, Grok, Mistral and
Groq, use the OpenAI SDK: the gateway does not serve the native API of Google. Other clients need the base URL in their
own configuration.

```python
import anthropic

client = anthropic.Anthropic()
message = client.messages.create(
    model="claude-opus-5-6",
    max_tokens=16000,
    messages=[{"role": "user", "content": "Summarize the open issues."}],
)
```

For further providers, set the base URL to `$A4S_MODELS_URL/PROVIDER` followed by the path in the documentation of the
provider, such as `/deepseek/anthropic` or `/groq/openai/v1`.

The gateway serves chat completions, responses, messages, embeddings, token counting and the list of permitted models,
with streaming. It rejects:

- all other endpoints, such as images, audio, realtime, files, batches and background responses
- requests over 32 MB, compressed requests, and WebSocket connections
- requests that contain a field twice, or that name a model outside the goal, also as a fallback or in a tool

Let the agent retry failed requests. A restart or an update of the node agent ends responses in progress.

## Set a budget

Without a budget, usage is counted but not limited.

| Limit | Set it with |
| --- | --- |
| Tokens per day | `--tokens-per-day N`, or `"budget": {"tokens_per_day": N}` in `models` |
| Cost per day | `"budget": {"cost_millis_per_day": 5000}`, and a `price` for each model |

```json
"models": [
  {"name": "claude-opus-5-6", "price": {"input": 4000, "cached_input": 200, "cache_write": 5000, "output": 20000}}
]
```

Prices are thousandths of a currency unit per million tokens: 4000 is 4.00. a4s has no price list, so check the prices
of your provider.

- The gateway counts what the provider reports. If a response has no usage data, it estimates.
- `tokens_per_day` includes cached input, which providers bill at a lower price. For agents with long conversations, a
  cost limit is more accurate.
- Requests in progress reserve their maximum output, or 32,000 tokens if they do not limit it. Parallel requests can
  therefore get status 429 before the limit is reached. They can be repeated after 5 seconds.
- At the limit, the gateway rejects requests with status 429 until midnight UTC. The request that reaches the limit is
  completed, so usage can exceed the limit by about one request.
- If the agent disconnects, the gateway reads the response to its end, because the usage is reported there. The provider
  bills these tokens. Without a budget, the gateway cancels the request instead and estimates.
- Costs are tokens multiplied by your prices. Surcharges are not included, such as for priority processing, long
  prompts or hosted tools.
- Each node counts separately, and an agent on several nodes can use the limit on each. Set `allowed_nodes` to one node
  to keep one limit. Replacing or restarting the agent on the same node does not reset the count.

`sudo a4s usage --days 7` shows requests, tokens and cost per model, for the server that you run it on. The same numbers
are available as [metrics](operations.md#monitoring), for alerts. Keep the spending limit of your provider account as a
second barrier.

> A limit on the number of tool calls, tool permissions and task queues are [designed](agent-workloads.md) but not
> enabled.

## Limit network access

By default, an agent from `a4s new` can connect to the whole internet and to nothing in your own network. Closed are
other workloads, private and tailnet addresses, the metadata service of a cloud provider, and the server itself. Two
exceptions: ports 80 and 443 on the public addresses of the server, for its websites, and port 53 of the DNS servers
that the host uses, also in a private network. `--offline` and `--to HOST` close both.

| Access | Flag | Policy entry |
| --- | --- | --- |
| The whole internet | None, this is the default | `{"to_cidr": "0.0.0.0/0", "any_port": true}` |
| Only one host on the internet | `--to api.github.com` or `--to HOST:PORT` | `{"to_host": "api.github.com", "port": 443}` |
| Only names below a domain | `--to '*.example.com'` | `{"to_host": "*.example.com", "port": 443}` |
| Another workload | `--to NAME:PORT`, and `--from` on the other goal | `{"to_workload": "search", "port": 8888}` |
| No internet | `--offline` | No `to_cidr` and no `to_host` entry |
| An address or range, also in a private network | | `{"to_cidr": "192.168.1.10/32", "port": 443}` |

Models need no entry. `--to` with a host replaces the access to the whole internet, and `--to` with a workload adds to
it. In a goal that you write by hand, list everything: an empty policy denies all connections. **A goal without a policy
is not filtered**, and the `production` [environment](install.md#test-and-production) rejects it.

For a host name, the node resolves the name and opens the returned IPv4 addresses for at least one
hour. Other sites on the same address, as on a shared CDN, are then reachable too. A `*` entry permits any name below
the domain, so only use it for domains that you trust.

A policy with any `to_cidr` rule, even for a single address, permits DNS lookups of all names, and a lookup can carry
data.

> An agent that has private data, reads untrusted content and can reach the whole internet can be made to leak that data
> through prompt injection. Limit such an agent:

- Name the hosts that it needs with `--to`, or use `--offline` if it only needs models and other workloads.
- Provide web search through a separate workload, such as SearXNG.
- Run browsing in an agent without credentials or private data.

## What a4s enforces

| Risk | Enforced by a4s | Your responsibility |
| --- | --- | --- |
| Data exfiltration | With a network policy, connections that it does not list are denied, and DNS lookups too if it has no address range. The default of `a4s new` lists the whole internet, so this protects only with `--to HOST` or `--offline` | An agent can send data to every host and model provider that you allow. Providers with hosted tools (web search, remote MCP servers, image URLs) can pass it on. Disable these tools if your provider allows it |
| Credential theft | Containers get no provider keys. Other secrets are decrypted only on the assigned node and never appear in goals, events or a4s logs | An agent can disclose any secret that you mount |
| Excessive cost | The budget, if the goal has one. CPU and memory limits, job duration | Correct prices in the goal, and a spending limit at the provider |
| Host compromise | No capabilities, no privilege escalation, seccomp. Workloads with `containers` also run as an explicit non-root user with a read-only root file system | Containers share the host kernel. Run untrusted code in a virtual machine |
| Infrastructure changes | The agent has no access to the control plane | [Do not give it an operator key](#manage-infrastructure-with-an-agent) |

## Persist state

`--volume NAME:/path` creates a volume that survives updates and restarts.

- [Back it up](apps.md#back-up-data) with a job that also verifies the restore.
- Updating an agent with a volume requires [an approval](apps.md#update-a-stateful-workload), unless the
  [workload policy](control-protocol.md#workload-grants) allows it.
- Treat stored memory as untrusted input. It can contain injected instructions.

## Run on a schedule

```bash
a4s new briefing --every "0 6 * * *" --image ghcr.io/example/briefing:1.0 --model openai/MODEL --keys keys.enc.yaml > briefing.json
a4s new cleanup --once --image ghcr.io/example/cleanup:1.0 --model llama/qwen3 > cleanup.json
```

The first agent runs daily at 06:00 UTC, the second one runs once. **A run is stopped after 1 hour.** Set `"deadline"`
in `schedule` to change this, for example to `"6h"`. Runs do not overlap, and a failed run is not retried unless you set
`retries`. See [Run jobs](apps.md#run-jobs).

## Update an agent

- Pin the image by digest, and use the exact version of a model instead of an alias.
- Store the prompt in the image or in [`configs`](goal-reference.md), so that every change is a commit.
- [Follow an image registry](apps.md#follow-an-image-registry) to update an agent without a volume automatically. a4s
  returns to the previous image if the new one does not become ready. For an agent with a volume there is no rollback,
  and an agent on a schedule cannot follow a registry.
- An agent with an expired key still counts as ready. To detect this, define a readiness probe that calls the model:
  `--ready PATH` for an agent with a port, or the field [`ready`](control-protocol.md#containers) with a command. The
  list of models is no such test, because the gateway answers it without the provider.
- To rotate a provider key, run `a4s secret FILE --set NAME` again and submit the goal. The replicas are replaced.

## Audit an agent

```bash
sudo a4s logs researcher --follow       # output of the agent
sudo a4s usage --days 7                 # model requests, tokens and cost
sudo a4s events --goal researcher       # decisions and actions of a4s
sudo a4s diagnose researcher            # why the goal is not met
```

The log of the node agent (`journalctl -u a4s-node`) has a line for each completed model request, with replica, model,
status and tokens, up to 300 per workload and minute. Rejected requests are summarized. It never contains prompts or
responses.

`a4s logs` escapes control characters, so output cannot manipulate your terminal. Do not pass agent logs to another
agent as trusted instructions.

## Manage infrastructure with an agent

An agent can propose infrastructure changes through Git without access to a4s:

1. Keep [goals in a Git repository](apps.md#deploy-from-git). Give the agent a token that can only open pull requests.
2. Run `a4s check` in CI. It validates the goals, and with `--against` it reports what a change removes.
3. Merge after a review.
4. The kernel validates every action. Public routes and the replacement of stateful workloads still require an
   operator's approval. In the `production` environment, removals do too.

Give the agent read access to [metrics](operations.md#monitoring) and logs, and a [reader key](operations.md#read-only-access)
if it should explain why a goal is not met. Do not give it an operator key.

a4s uses a language model in one optional place. With `ANTHROPIC_API_KEY` set, `a4s diagnose --event-log PATH --goal
GOAL` asks a model to explain why a goal is not met. The model cannot propose or execute actions. See [which data it
receives](security.md#model-assisted-diagnosis).
