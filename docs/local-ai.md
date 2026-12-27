# A local model and an agent

A language model that runs on your own machine, and an agent that may talk to it and to nothing else. It takes about
ten minutes, most of them for downloads, and needs no GPU and no account anywhere. Every command on this page is run by
CI on a new machine, for every change of a4s.

It needs a4s 0.5, and a machine like the one in [getting started](getting-started.md#what-you-need) with 3 GB of memory
and 5 GB of free disk.

## 1. Install

If a4s is not there yet:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/install.sh | sudo bash
```

## 2. Run a model

[llama.cpp](https://github.com/ggml-org/llama.cpp) serves models from a file, on the processor. What follows `--` is for
the program and not for a4s:

```bash
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-v1.1.0 --port 8080 --from agent --internet \
  --cpu 1000 --memory 1500 --user 10001:10001 --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --ctx-size 4096 --parallel 1 --reasoning off > model.json
sudo a4s submit model.json --wait --timeout 10m
```

```text
submitted goal model
model is met: model.a4s.internal:8080
```

- `--from agent` lets the workload `agent` call it, and nobody else. There is none yet.
- `--internet` lets it fetch its model, 409 MB, from Hugging Face.
- `--volume` keeps the model, so it is fetched once.

## 3. Close the door

![At first, llama.cpp downloads the model from Hugging Face into the models volume. Resubmitting the model goal without --internet removes outbound access. The model stays up and reloads the file from /models after a restart.](assets/model-download.svg)

It has its file and needs nothing more from outside. So write the goal again without `--internet`:

```bash
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-v1.1.0 --port 8080 --from agent \
  --cpu 1000 --memory 1500 --user 10001:10001 --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --ctx-size 4096 --parallel 1 --reasoning off > model.json
sudo a4s submit model.json --wait
```

Only its network policy has changed, so the model goes on running. From here on, whatever somebody types into it cannot
leave this machine through it. When it is started again, it takes the file from its volume.

## 4. Run an agent

An agent that does one thing and ends is a job. This one is only `curl` with a question, and yours is an image with
your own loop. The goal is the same:

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 \
  -- --silent http://model.a4s.internal:8080/v1/chat/completions \
  --data '{"messages": [{"role": "user", "content": "In one sentence: why should an agent not have the keys to a server?"}]}' > agent.json
sudo a4s submit agent.json --wait
sudo a4s logs agent
```

```text
submitted goal agent
agent has run; a4s logs agent has what it printed
{"choices":[{"finish_reason":"stop","index":0,"message":{"role":"assistant","content":"An agent should not have access to a server to ensure security and prevent unauthorized access."}}], ...
```

Both sides had to agree to this call: `--to model:8080` here, and `--from agent` in the goal of the model.

## 5. Watch it fail to do anything else

Now somebody has talked the agent into sending something away:

```bash
a4s new agent --once --image docker.io/curlimages/curl:8.24.0 --to model:8080 \
  -- --silent --show-error --max-time 5 https://example.com https://1.1.1.1 > agent.json
sudo a4s submit agent.json --wait || sudo a4s logs agent --lines 2
```

```text
submitted goal agent
a4s: agent failed: allocation "agent-0" exited with code 7; 1 of 1 attempts failed; a4s logs agent has what it printed
curl: (6) Could not resolve host: example.com
curl: (7) Failed to connect to 1.1.1.1 port 443 after 0 ms: Could not connect to server
```

It gets no answer about the name, and no connection to the address. The first matters as much as the second: a question
for a name travels to the server of whoever owns it, and can carry a secret in it.

What was asked for, what was decided and what came of it is all there:

```bash
sudo a4s status
sudo a4s events --goal agent --limit 8
```

## 6. Take it away

```bash
sudo a4s remove agent --reason "it was a test"
```

The model has a volume, so taking it away as well needs [an approval](apps.md#approve-a-step). To take away a4s with
everything it keeps, the model too:

```bash
curl -fsSL https://github.com/arcbjorn/a4s/releases/latest/download/uninstall.sh | sudo bash -s -- --yes
```

## Choosing a model

The model above is there to try things. It writes a clean sentence and gets facts wrong. We measured it on a cloud server
on three shared processors: 13 tokens a second, with 0.9 GB of memory for a file of 0.4 GB and a context of 4096 tokens.

- **Memory:** the file has to fit, and the context comes on top. `--memory` is a limit, and a model that goes over it is
  stopped. The metric
  [`a4s_allocation_memory_bytes`](operations.md) says what it takes.
- **Processor:** `--cpu` is a share and no limit. The model uses what others leave.
- **Another one:** `-hf` takes any repository on Hugging Face that has GGUF files. For one that wants a token, give it
  `HF_TOKEN` as a [secret](apps.md#giving-a-service-its-secrets).
- **A big one:** a copy has three minutes to answer after its start. Where the download takes longer, put
  `"health": {"startup": "30m"}` into the goal.

Any server that runs in a container and listens on a port will do. Most of them, like this one, speak the API of OpenAI.
So an agent needs only the address, `http://model.a4s.internal:8080/v1`, and any key.

## On a GPU

Take an image that is made for it, such as `ghcr.io/ggml-org/llama.cpp:server-cuda-v1.1.0`, and add `--gpus 1` before the
two dashes and `--n-gpu-layers 99` after them. [GPUs](gpus.md) has what the host needs, and how several models share one card.

If the model runs somewhere else, on a machine without a4s, let the agent reach that one address. This goes into `egress` in
its goal:

```json
{"to_cidr": "192.0.2.10/32", "port": 11434}
```

The firewall of that machine has to let it in, and a4s does not look after what runs there.

## Where to go from here

| You want to | Read |
| --- | --- |
| run an agent of your own, with keys and a memory | [Running agents](agents.md) |
| let it run every morning | [Time](agents.md#how-long-and-how-often) |
| chat with the model in a browser | Add `--host chat.example.com` to its goal: llama.cpp has a page for that. Put [a password](apps.md#a-password-in-front-of-a-site) in front |
| let more agents use it | A `--from` for each |
| run it on a GPU | [GPUs](gpus.md) |
| know what the walls are made of | [The security model](security.md#container-baseline) |

## If something does not work

| | |
| --- | --- |
| The model is not met | `sudo a4s logs model` says how far the download is, or what llama.cpp did not like |
| It is killed while it loads | It has gone over `--memory` |
| The agent cannot reach the model | Both goals have to allow it. `sudo a4s status` shows whether the model is met |
| Something else | [Getting started](getting-started.md#if-something-does-not-work) |
