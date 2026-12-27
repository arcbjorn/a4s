# Examples

Each file has a goal and the servers it is for, so that it can be tried without any:

```bash
a4s simulate examples/web-service.json
```

| File | Shows |
| --- | --- |
| [web-service.json](web-service.json) | A site with one copy, a public address and the approval for it |
| [spread-service.json](spread-service.json) | Three copies that never share a rack |
| [canary-rollout.json](canary-rollout.json) | A new version that gets a small share of the visitors first |
| [containers.json](containers.json) | Several containers, init steps, configs, secrets and a shared volume |
| [postgres.json](postgres.json) | PostgreSQL that follows its minor versions, with its data on a volume |
| [scheduled-job.json](scheduled-job.json) | A job that runs every night |
| [agent-workload.json](agent-workload.json) | A workload that spends tokens, with a budget |
| [workload-policy.json](workload-policy.json) | What a server allows single apps beyond the rest: a file for `--workload-policy`, and no goal |
| [kubernetes](kubernetes) | Manifests, and the goals that `a4s convert` makes of them |

The images have a digest of zeros and cannot be pulled. For a goal that runs, begin with
`a4s new NAME --image IMAGE --port PORT`. [Every field](../docs/goal-reference.md) has a line in the reference.
