# Examples

Each file has a goal and the servers it is for, so that it can be tried without any:

```bash
a4s simulate examples/local-agent.json
```

| File | Shows |
| --- | --- |
| [local-agent.json](local-agent.json) | An agent that reaches a local model and a search engine, and nothing else, and remembers on a volume |
| [local-model.json](local-model.json) | The model for it: only that agent may call it, and it has no way out |
| [gpu-model.json](gpu-model.json) | A model on a GPU of its own, on a host with two of different size |
| [web-service.json](web-service.json) | A site with one copy, a public address and the approval for it |
| [spread-service.json](spread-service.json) | Three copies that never share a rack |
| [canary-rollout.json](canary-rollout.json) | A new version that gets a small share of the visitors first |
| [containers.json](containers.json) | Several containers, init steps, configs, secrets and a shared volume |
| [postgres.json](postgres.json) | PostgreSQL that follows its minor versions, with its data on a volume |
| [scheduled-job.json](scheduled-job.json) | A job that runs every night |
| [agent-workload.json](agent-workload.json) | Agents with a budget in tokens, tools and a queue. [Only to simulate yet](../docs/agent-workloads.md) |
| [workload-policy.json](workload-policy.json) | What a server allows single apps beyond the rest: a file for `--workload-policy`, and no goal |
| [kubernetes](kubernetes) | Manifests, and the goals that `a4s convert` makes of them |

The images have a digest of zeros and cannot be pulled. For a goal that runs, begin with
`a4s new NAME --image IMAGE`, or with [the tutorial](../docs/local-ai.md). [Every field](../docs/goal-reference.md) has a line in the reference.
