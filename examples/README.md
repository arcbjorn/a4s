# Examples

Each file contains a goal and the nodes to simulate it on:

```bash
a4s simulate examples/local-agent.json
```

| File | Content |
| --- | --- |
| [cloud-agent.json](cloud-agent.json) | Agent that uses Claude, with a daily cost limit, a volume, a search engine and access to one host |
| [local-agent.json](local-agent.json) | The same agent with a local model |
| [local-model.json](local-model.json) | Language model without internet access, reachable by one agent |
| [gpu-model.json](gpu-model.json) | Language model on an exclusive GPU |
| [web-service.json](web-service.json) | Public web application with the approval for its route |
| [spread-service.json](spread-service.json) | Three replicas in separate failure domains |
| [canary-rollout.json](canary-rollout.json) | Gradual rollout of a new version |
| [containers.json](containers.json) | Several containers with init steps, configs, secrets and a shared volume |
| [postgres.json](postgres.json) | PostgreSQL with a volume and automatic minor updates |
| [scheduled-job.json](scheduled-job.json) | Nightly job |
| [agent-workload.json](agent-workload.json) | Agent with a token budget, tools and a queue. [Simulation only](../docs/agent-workloads.md) |
| [workload-policy.json](workload-policy.json) | Grants for single workloads, for the server flag `--workload-policy`. Not a goal |
| [kubernetes](kubernetes) | Kubernetes manifests and the goals that `a4s convert` creates from them |

The image digests are placeholders. To create a goal that runs, use `a4s new NAME --image IMAGE`. The
[goal reference](../docs/goal-reference.md) describes all fields.
