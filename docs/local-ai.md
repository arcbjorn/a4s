# Run a local model and an agent

Run a language model on your own server, remove its internet access, and run an agent that can call the model and
nothing else. This takes about 10 minutes, mostly for downloads. You need no GPU and no account. To use a model over an
API instead, see [Run an agent on a cloud model](cloud-ai.md).

CI runs these steps on a new machine, with a build of this source.

## Prerequisites

- A server that meets the [requirements](getting-started.md#prerequisites)
- a4s 0.6, which is not released yet. The latest release does not have the model gateway. Until then, build a4s from
  source as shown below
- 2 CPUs, 3 GB of memory and 5 GB of free disk space

If a4s is not installed, build and install it. This requires Git and [Go](https://go.dev/dl/) 1.27:

```bash
git clone https://github.com/arcbjorn/a4s && cd a4s
./scripts/get-parts.sh parts && sudo ./scripts/install.sh parts
```

After the release of v0.6, use the installer instead:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

## 1. Run the model

[llama.cpp](https://github.com/ggml-org/llama.cpp) serves models over an OpenAI-compatible API. Arguments after `--` go
to the container:

```bash
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-v1.1.0 --port 8080 --ready /health \
  --from agent --internet \
  --cpu 1000 --memory 1500 --user 10001:10001 --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --ctx-size 4096 --parallel 1 --reasoning off > model.json
sudo a4s submit model.json --wait --timeout 10m
```

```text
submitted goal model
model is met: model.a4s.internal:8080
```

| Flag | Effect |
| --- | --- |
| `--ready /health` | The goal is met when this path returns a success status. llama.cpp returns an error while it loads the model |
| `--from agent` | Only the workload `agent` can connect to the model |
| `--internet` | The model can connect to ports 80 and 443, to download 409 MB from Hugging Face |
| `--volume models:/models` | The download is kept across restarts |

## 2. Remove internet access

Create the goal again without `--internet` and submit it:

```bash
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-v1.1.0 --port 8080 --ready /health \
  --from agent \
  --cpu 1000 --memory 1500 --user 10001:10001 --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --ctx-size 4096 --parallel 1 --reasoning off > model.json
sudo a4s submit model.json --wait
```

Only the network policy changed, so the model keeps running. After a restart it loads the file from its volume.

![At first, llama.cpp downloads the model from Hugging Face into the models volume. Resubmitting the model goal without --internet removes outbound access. The model stays up and reloads the file from /models after a restart.](assets/model-download.svg)

## 3. Run an agent

This agent is a single `curl` request that runs once. A real agent uses the same goal with its own image.

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --model model/qwen3 --tokens-per-day 100000 \
  -- --silent http://models.node.a4s.internal:7470/model/v1/chat/completions \
  --data '{"model": "qwen3", "messages": [{"role": "user", "content": "In one sentence: why should an agent not have the keys to a server?"}]}' > agent.json
sudo a4s submit agent.json --wait
sudo a4s logs agent
sudo a4s usage
```

```text
submitted goal agent
agent completed. Output: a4s logs agent
{"choices":[{"finish_reason":"stop","index":0,"message":{"role":"assistant","content":"An agent should not have access to a server to ensure security and prevent unauthorized access."}}], ...
DAY          WORKLOAD   MODEL         REQUESTS   INPUT   CACHED   OUTPUT   COST
YYYY-MM-DD   agent      model/qwen3   1          N       N        N        -
```

The request goes to the **model gateway** of the server, which checks the model and the budget, forwards the request and
counts the tokens. `--model model/qwen3` names the workload that serves the model, then the model. The connection
requires permission on both sides: `--model` in the agent's goal and `--from agent` in the model's goal.

The same goal works with a cloud model: replace `model/qwen3` with a provider and add a key, as in [Run an agent on a
cloud model](cloud-ai.md).

## 4. Enforce the budget

Run the agent again with a limit that it has already exceeded today:

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --model model/qwen3 --tokens-per-day 10 \
  -- --silent http://models.node.a4s.internal:7470/model/v1/chat/completions \
  --data '{"model": "qwen3", "messages": [{"role": "user", "content": "One more question."}]}' > agent.json
sudo a4s submit agent.json --wait
sudo a4s logs agent
```

```text
{"error":{"code":"insufficient_quota","message":"a4s: the model budget of this workload is used up: 10 tokens per day; it begins again at YYYY-MM-DDT00:00:00Z", ...
```

The log also contains the answer of the first run.

## 5. Verify the isolation

Let the agent connect to the internet, by name and by address:

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --model model/qwen3 \
  -- --silent --show-error --max-time 5 https://example.com https://1.1.1.1 > agent.json
sudo a4s submit agent.json --wait || sudo a4s logs agent --lines 2
```

```text
submitted goal agent
a4s: agent failed: allocation "agent-0" exited with code 7; 1 of 1 attempts failed. Output: a4s logs agent
curl: (6) Could not resolve host: example.com
curl: (7) Failed to connect to 1.1.1.1 port 443 after 0 ms: Could not connect to server
```

Both attempts fail. a4s also blocks the DNS lookup, because a query for an external name can carry data to the owner of
that name.

```bash
sudo a4s status
sudo a4s events --goal agent --limit 8
```

## 6. Clean up

```bash
sudo a4s remove agent --reason "tutorial finished"
```

Removing the model requires [an approval](apps.md#approve-a-change), because it has a volume. To remove a4s and all its
data:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

## Choose a model

The tutorial uses a 0.6B model to keep the download small. Its answers are often wrong. Measured on three shared vCPUs:
13 tokens per second and 0.9 GB of memory, with a 0.4 GB file and a context of 4096 tokens.

| Setting | Guidance |
| --- | --- |
| Model | `-hf` accepts any Hugging Face repository with GGUF files. For gated models, provide `HF_TOKEN` as a [secret](apps.md#use-secrets) |
| `--memory` | A hard limit. Allow for the file size plus the context, and check [`a4s_allocation_memory_bytes`](operations.md#monitoring) |
| `--cpu` | A hard limit, in thousandths of a CPU. `1000` is one CPU. Increase it for faster answers |
| Startup time | A replica has 3 minutes to become ready. For larger downloads set `"health": {"startup": "30m"}` in the goal |
| GPU | See [GPUs](gpus.md) |

Any model server works that runs in a container and serves an OpenAI-compatible API over HTTP below `/v1`. For a model
server on another host, set [`base_url`](agents.md#choose-a-model) to its IPv4 address, such as
`http://192.168.1.10:11434/v1`. The gateway rejects names that resolve to private addresses, and all addresses of its
own server: run a model server of the same server as a workload.

## Next steps

- [Run your own agent](agents.md)
- [Run the model on a GPU](gpus.md)
- [Add a login to a route](apps.md#protect-a-route-with-a-login), to use the llama.cpp web interface in a browser
- [Security model](security.md)

## Troubleshooting

| Problem | Action |
| --- | --- |
| The model is not met | Run `sudo a4s logs model` to see the download progress or the error |
| The model is killed while it loads | Increase `--memory` |
| The agent cannot reach the model | Check `--model` and `--from`, and that `sudo a4s status` shows the model as met |
