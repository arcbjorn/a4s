# Run a local model and an agent

Run a language model on your own server, remove its internet access, and run an agent that can call the model and
nothing else. This takes about 10 minutes, mostly for downloads. You need no GPU and no account.

CI runs every command on this page on a new machine.

## Prerequisites

- a4s 0.5 or later, on a server that meets the [requirements](getting-started.md#prerequisites)
- 3 GB of memory and 5 GB of free disk space

If a4s is not installed:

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
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 \
  -- --silent http://model.a4s.internal:8080/v1/chat/completions \
  --data '{"messages": [{"role": "user", "content": "In one sentence: why should an agent not have the keys to a server?"}]}' > agent.json
sudo a4s submit agent.json --wait
sudo a4s logs agent
```

```text
submitted goal agent
agent completed. Output: a4s logs agent
{"choices":[{"finish_reason":"stop","index":0,"message":{"role":"assistant","content":"An agent should not have access to a server to ensure security and prevent unauthorized access."}}], ...
```

A connection requires permission on both sides: `--to model:8080` in the agent's goal and `--from agent` in the model's
goal.

## 4. Verify the isolation

Let the agent connect to the internet, by name and by address:

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 \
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

## 5. Clean up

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

Any model server that runs in a container and listens on a port works. To use a model outside of a4s, allow its address
in the `egress` policy of the agent: `{"to_cidr": "192.0.2.10/32", "port": 11434}`.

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
| The agent cannot reach the model | Check `--to` and `--from`, and that `sudo a4s status` shows the model as met |
