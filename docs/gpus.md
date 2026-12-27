# Use GPUs

Give a workload one or more GPUs, exclusively or shared. a4s supports every vendor whose toolkit writes
[Container Device Interface](https://github.com/cncf-tags/container-device-interface) (CDI) files.

> **Untested on real GPUs.** CI verifies discovery, scheduling, device injection and driver changes with substitute
> devices. [Report](https://github.com/arcbjorn/a4s/issues/new/choose) results from real hardware.

## Prepare a host

1. Install the GPU driver and the container toolkit of the vendor.

   | Vendor | Toolkit | CDI files |
   | --- | --- | --- |
   | NVIDIA | [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/cdi-support.html) | Generated automatically since 1.18. Earlier versions: `nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml` |
   | AMD | [AMD Container Toolkit](https://instinct.docs.amd.com/projects/container-toolkit/en/latest/container-runtime/cdi-guide.html) | `amd-ctk cdi generate` |

2. List the GPUs that a4s detects:

   ```bash
   a4s gpus
   ```

   ```text
   GPU                MEMORY     ALIASES                   CDI FILE
   nvidia.com/gpu=0   24564 MB   nvidia.com/gpu=GPU-8a7…   /var/run/cdi/nvidia.yaml
   ```

3. Run the [installer](install.md) again. It adds the GPUs to the inventory and to the node agent.

By default, all detected GPUs are available. Set `GPUS` to change this: `GPUS=none`, or `GPUS="nvidia.com/gpu=1"`. Run
the installer again after you add, remove or partition a GPU.

## Request a GPU

```bash
a4s new model --image ghcr.io/ggml-org/llama.cpp:server-cuda-v1.1.0 --port 8080 --ready /health \
  --from agent --internet \
  --gpus 1 --gpu-kind nvidia.com/gpu --gpu-memory 20000 --cpu 2000 --memory 8000 --user 10001:10001 \
  --volume models:/models --env LLAMA_CACHE=/models \
  -- -hf ggml-org/Qwen3-0.6B-GGUF:Q4_0 --n-gpu-layers 99 > model.json
```

The resulting field in the goal:

```json
"gpu": {"count": 1, "kind": "nvidia.com/gpu", "memory_mb": 20000}
```

| Field | Description | Default |
| --- | --- | --- |
| `count` | Number of GPUs, all of one kind | Required |
| `kind` | Vendor and class. Set it if a host has GPUs of several vendors | Any |
| `memory_mb` | Minimum memory of each GPU. With `shared`, the amount that the replica uses | No minimum |
| `shared` | Allows other shared workloads on the same GPU | `false` |

In a workload with `containers`, set `gpu` on the one container that uses it.

![In the gpu-model simulation, the model needs one exclusive NVIDIA GPU with at least 20,000 MB. GPU 0 has 8,192 MB. Only GPU 1 fits, with 24,564 MB. The planner proposes GPU 1 and the kernel checks it. At runtime the node verifies the device and applies the vendor’s CDI settings at launch.](assets/gpu-placement.svg)

a4s assigns the smallest GPU that satisfies the request. The kernel records the assignment in the event log and never
assigns an exclusive GPU twice. If no GPU is available, the goal waits. `a4s diagnose` reports the reason:

```text
node "gpu-1" has no GPU left for workload "model": whisper-0 has nvidia.com/gpu=0 alone
```

## Share a GPU

Set `shared` and the memory that the replica uses. Replicas share a GPU as long as the sum fits:

```json
"gpu": {"count": 1, "memory_mb": 9000, "shared": true}
```

![On a 24,000 MB GPU an exclusive model keeps the entire device. With sharing enabled for both models, two requests of 9,000 MB leave 6,000 MB. An 8,000 MB request must wait. a4s accounts for reservations without enforcing memory limits on the card.](assets/gpu-sharing.svg)

**The memory limit is accounted, not enforced.** A process can allocate more than it declared and cause out-of-memory
errors in other workloads. Set a limit in the model server too, and share a GPU only between trusted workloads.

NVIDIA MIG partitions enforce the limit in hardware. a4s treats each partition as a separate GPU. Declare its memory,
which a4s cannot detect:

```bash
GPUS="nvidia.com/gpu=0:0,9728 nvidia.com/gpu=0:1,9728"
```

## Updates

| Change | Behavior |
| --- | --- |
| New version of a workload, no spare GPU | The old replica stops before the new one starts |
| New version of a workload, spare GPU or shared memory | The new replica becomes ready before the old one stops |
| New GPU driver | Running containers are unchanged. The next start creates a new container for the new driver |
| Host reboot | Workloads wait until the CDI files exist |

## Security

A container with a GPU can access the vendor's kernel driver, which increases the attack surface of the host. Assign the
GPU to the model server, not to the agent. The agent reaches the model over the network.

CDI files can define hooks that run as root. The node agent rejects CDI files that users other than root can write.

## Limitations

- GPU utilization and memory use are not measured. The metric `a4s_gpu_copies` reports the replicas assigned to each
  GPU.
- GPU failures are not detected. A replica that stops responding is restarted like any other.
- Compute time on a shared GPU cannot be divided.

## Troubleshooting

| Problem | Action |
| --- | --- |
| `a4s gpus` lists nothing | Check `/etc/cdi` and `/var/run/cdi`. The vendor toolkit must create a file there |
| A GPU is listed but not assigned | Run the installer again to update the inventory |
| "the inventory does not say how much memory" | Declare the memory in `GPUS`, for example `GPUS="nvidia.com/gpu=0,24564"` |
| "no file ... describes GPU" | The CDI file is missing. Check the driver and the toolkit |
| The model is slow | Use an image with GPU support and offload layers, for example with `--n-gpu-layers` |
