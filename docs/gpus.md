# GPUs

How a model gets a graphics processor, alone or together with others. [A local model and an agent](local-ai.md) has the
steps without one, and they stay the same.

> **Tried with devices that stand in for GPUs, and not with a real one yet.** CI has none. There, everything but the
> computing is real: finding them, counting them, putting them into a container, and a new driver. If you have a card,
> [say how it went](https://github.com/arcbjorn/a4s/issues/new/choose).

## Set up a host

1. Install the driver, and the container toolkit of the vendor. It writes a file about each GPU, in the format of the
   [Container Device Interface](https://github.com/cncf-tags/container-device-interface) (CDI). a4s reads those files and
   knows no vendor.

   | Vendor | Toolkit | Its files |
   | --- | --- | --- |
   | NVIDIA | [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/cdi-support.html) | From 1.18 on it keeps them up to date by itself. Before that: `nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml` |
   | AMD | [AMD Container Toolkit](https://instinct.docs.amd.com/projects/container-toolkit/en/latest/container-runtime/cdi-guide.html) | `amd-ctk cdi generate` |

2. See what a4s finds:

   ```bash
   a4s gpus
   ```

   ```text
   GPU                MEMORY     ALSO                      DESCRIBED BY
   nvidia.com/gpu=0   24564 MB   nvidia.com/gpu=GPU-8a7…   /var/run/cdi/nvidia.yaml
   ```

3. Run the [installer](install.md), also if a4s is there already. It writes the GPUs into the inventory of the server, which
   counts them, and into the settings of the node, which hands out no others. `GPUS=none` hands out none, and
   `GPUS="nvidia.com/gpu=1"` only that one.

After a card was put in or taken out, or was divided differently, run the installer again.

## Ask for one

```bash
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-cuda-v1.1.0 --port 8080 --from agent --internet \
  --gpus 1 --gpu-kind nvidia.com/gpu --gpu-memory 20000 --cpu 2000 --memory 8000 --user 10001:10001 \
  --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --n-gpu-layers 99 > model.json
```

In the goal that is:

```json
"gpu": {"count": 1, "kind": "nvidia.com/gpu", "memory_mb": 20000}
```

| Field | Says | Without it |
| --- | --- | --- |
| `count` | How many, all of one kind | |
| `kind` | Whose. An image for CUDA does nothing with a card of AMD, so name it where a host has both | any |
| `memory_mb` | How much memory each has to have | any size |
| `shared` | Others may use it too, see below | the copy has it alone |

A workload with `containers` has `gpu` in the one that uses it. a4s takes the smallest that will do, so the large one is there
for whoever needs it.

![In the gpu-model simulation, the model needs one exclusive NVIDIA GPU with at least 20,000 MB. GPU 0 has 8,192 MB. Only GPU 1 fits, with 24,564 MB. The planner proposes GPU 1 and the kernel checks it. At runtime the node verifies the device and applies the vendor’s CDI settings at launch.](assets/gpu-placement.svg)

Which copy has which GPU is decided by the kernel and part of the history. If none is free, the goal waits, and
`a4s diagnose model` says who has them:

```text
node "box" has no GPU left for workload "model": whisper-0 has nvidia.com/gpu=0 alone
```

## Several models on one card

Most cards have room for more than one model. With `shared`, `memory_mb` is what the copy takes, and as many run on one
card as fit:

```json
"gpu": {"count": 1, "memory_mb": 9000, "shared": true}
```

**This is counted and not enforced.** A card does not keep a program from taking more than it said, and then its
neighbour runs out of memory. So give the model server a limit of its own, such as its context size, and share only between
programs that you trust. Everybody on a card has to say `shared`; one that does not has it alone.

![On a 24,000 MB GPU an exclusive model keeps the entire device. With sharing enabled for both models, two requests of 9,000 MB leave 6,000 MB. An 8,000 MB request must wait. a4s accounts for reservations without enforcing memory limits on the card.](assets/gpu-sharing.svg)

An NVIDIA card that can be divided in hardware (MIG) does enforce it. Each part is a GPU of its own here, with a name such as
`nvidia.com/gpu=0:1`. Nothing measures how much memory a part has, so say it: `GPUS="nvidia.com/gpu=0:0,9728 nvidia.com/gpu=0:1,9728"`.

## Updates

- **A new version of a model with one card:** the old version stops first, because there is no card for a second one. With a
  free card, or enough memory on a shared one, the new version loads before the old one stops.
- **A new driver:** what runs goes on with the files it has. The next time a container starts, it is made anew for the driver that is
  there. A new driver often wants the host restarted anyway.
- **After a boot** a model waits until the files about the GPUs are there again.

## What a GPU opens

A container with a GPU talks to the driver in the kernel of the host, which is a large and complicated program. So **the model server gets
the GPU, and the agent does not**: it reaches the model over the network, and needs no more.

What is in the files of the vendor runs as root before a container starts. The node refuses a file that others than root
can write.

## What is not there

- Nobody watches how much memory or time of a card is really used. The metric `a4s_gpu_copies` says how many copies have each one.
- A card that fails is not noticed as such. What runs on it stops answering, and is repaired like anything else.
- A share of the computing time cannot be set.

## If something does not work

| | |
| --- | --- |
| `a4s gpus` finds nothing | The toolkit has written no file. `ls /etc/cdi /var/run/cdi` |
| It finds one, and goals do not get it | The inventory does not have it: run the installer again |
| "the inventory does not say how much memory" | Nothing measured it. Say it in `GPUS`, as for the parts of a card |
| The model runs and is slow | The image is one without support for the card, or `--n-gpu-layers` is missing. `a4s logs model` says what it found |
| "no file describes GPU" | It was there when a4s was installed. Look at the driver, then at the files |
