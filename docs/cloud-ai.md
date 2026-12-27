# Run an agent on a cloud model

Run an agent that uses a model over an API, such as Claude, GPT, DeepSeek or Qwen. Its container gets no API key, has a
daily budget, and can connect only to the hosts that you list. This takes about 5 minutes.

CI runs these steps on a new machine, with a build of this source and a key that Anthropic rejects. The sample answers
of the model below are illustrations.

## Prerequisites

- A server that meets the [requirements](getting-started.md#prerequisites)
- a4s 0.6, which is not released yet. The latest release does not have the model gateway. Until then, build a4s from
  source as shown below
- An API key of a [supported provider](agents.md#choose-a-model). This page uses Anthropic

If a4s is not installed, build and install it. This requires Git and [Go](https://go.dev/dl/) 1.27:

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
./scripts/get-parts.sh parts && sudo ./scripts/install.sh parts
```

After the release of v0.6, use the installer instead:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

## 1. Store the API key

```bash
sudo a4s secret keys.enc.yaml --set ANTHROPIC_API_KEY
```

The command asks for the key and writes it to `keys.enc.yaml`, encrypted for this server. You can commit this file to
Git. To add a key for another provider, repeat the command with the [name of the provider](agents.md#choose-a-model) in
capitals and `_API_KEY`, such as `QWEN_API_KEY`.

## 2. Run an agent

This agent is a single `curl` request that runs once. A real agent uses the same goal with its own image.

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 \
  --model anthropic/claude-opus-5-6 --keys keys.enc.yaml --tokens-per-day 200000 \
  -- --silent http://models.node.a4s.internal:7470/anthropic/v1/messages \
  --header 'content-type: application/json' --header 'anthropic-version: 2026-10-21' \
  --data '{"model": "claude-opus-5-6", "max_tokens": 16000, "messages": [{"role": "user", "content": "In one sentence: why should an agent not have the keys to a server?"}]}' > agent.json
sudo a4s submit agent.json --wait
sudo a4s logs agent
```

```text
submitted goal agent
agent completed. Output: a4s logs agent
{"model":"claude-opus-5-6","type":"message","role":"assistant","content":[{"type":"text","text":"ANSWER"}], ...
```

The request contains no key. It goes to the **model gateway** of the server, which adds the key, forwards the request to
the provider and counts the tokens:

| Flag | Effect |
| --- | --- |
| `--model anthropic/claude-opus-5-6` | The agent can call this model of this provider. The gateway rejects all others |
| `--keys keys.enc.yaml` | The gateway reads the key from this file. The container has no access to it |
| `--tokens-per-day 200000` | The gateway rejects requests with status 429 once the limit is reached |

A program that uses the Anthropic or OpenAI SDK needs no address either. a4s sets
[the variables that the SDKs read](agents.md#connect-the-agent).

Show the requests and tokens of each workload on this server:

```bash
sudo a4s usage
```

```text
DAY          WORKLOAD   MODEL                       REQUESTS   INPUT   CACHED   OUTPUT   COST
YYYY-MM-DD   agent      anthropic/claude-opus-5-6   1          N       N        N        -
```

Rejected requests are not counted. The column `COST` has a value if the goal contains [prices](agents.md#set-a-budget).

## 3. Allow one host

The container can connect to nothing except the model gateway. Allow a host by its name:

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to api.github.com \
  -- sh -c 'for host in api.github.com example.com; do
    echo "$host: $(curl --silent --max-time 10 --output /dev/null --write-out "%{http_code}" "https://$host/zen")"
  done' > agent.json
sudo a4s submit agent.json --wait
sudo a4s logs agent
```

```text
submitted goal agent
agent completed. Output: a4s logs agent
api.github.com: 200
example.com: 000
```

The log also contains the output of the earlier run. The node opens the addresses of `api.github.com` on port 443. It
does not resolve other names, because a DNS query can carry data to the owner of a name.

These rules apply to the container. A model provider can open connections of its own if the agent asks for it, for
example with a web search tool or the URL of an image. See [what a4s enforces](agents.md#what-a4s-enforces).

## 4. Clean up

```bash
sudo a4s remove agent --reason "tutorial finished"
```

To remove a4s and all its data:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

## Next steps

- [Run your own agent](agents.md), with a volume, a schedule or a different provider
- [Run a local model](local-ai.md) and use it through the same gateway
- [Deploy from Git](apps.md#deploy-from-git)

## Troubleshooting

| Problem | Action |
| --- | --- |
| `authentication_error`, or status 401 | The provider rejects the key. Set it again and submit the goal |
| `does not allow model` | Add the model with `--model`. The name must match the request |
| `could not be reached` | The server has no connection to the provider. Run `sudo journalctl -u a4s-node` |
| `not encrypted for this node` | The file was encrypted for another server. See [Use secrets](apps.md#use-secrets) |
