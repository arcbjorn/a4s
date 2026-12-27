# Glossary

| Term | Definition |
| --- | --- |
| Action | One typed operation on a node or in the control plane, such as `pull_image` or `create_allocation` |
| Agent | An AI agent that runs as a workload. Not to be confused with a planner |
| Allocation | The protocol name for the slot of a replica on a node, such as `shop-0` |
| Approval | An operator's signed authorization for one scope of one goal version |
| Control plane | The `a4s server` process: goals, planners, kernel and event log |
| Dispatch | Sending a signed action to a node and receiving its evidence |
| Epoch | Number of the control plane that writes the event log. It increases after a restore or a promotion, and nodes reject lower ones |
| Event log | Append-only, hash-chained record of goals, decisions, actions and evidence |
| Evidence | A structured observation from a node or a probe that proves a result |
| Gateway | The Caddy instance on a node that serves routes |
| Generation | Version number of a goal. Every change creates a new one |
| Goal | The JSON document that declares one workload, its limits, its network policy and its route |
| Grant | Permission of a planner to propose an action kind, or of a workload to exceed the default sandbox |
| Idempotency key | Identifier that lets a node execute an action at most once |
| Inventory | File that lists the nodes, their capacity, GPUs and labels |
| Kernel | The deterministic component that simulates and authorizes plans |
| Lease | Exclusive, time-limited right to change one target |
| Met | State of a goal whose expected evidence is present and current |
| Model gateway | The part of the node agent that forwards requests of workloads to language models, adds the key and enforces the budget |
| Network policy | The connections that a workload may accept (`ingress`) and open (`egress`) |
| Node | A host that runs the node agent, `a4s node` |
| Operator | A person or system with an operator key |
| Planner | Built-in component that proposes plans. Called *control agent* in the protocol |
| Probe | A check that measures whether a replica or a route works |
| Proposal | A planner's ordered plan, bound to one world revision |
| Replica | One running instance of a workload |
| Revision | Version number of the world |
| Route | A host name and path that the gateway serves for a workload |
| Workload | What a goal runs: a service, a job or an agent |
| World | The current state, computed from the event log |
