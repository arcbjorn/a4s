# ADR 0005: Single-server event log first

- Status: Accepted
- Date: 2026-07-22

## Context

Consensus can improve control-plane availability, but it also adds membership,
quorum, split-brain, snapshot, upgrade, and recovery complexity. The initial
target is a small environment where workloads should continue during a control
server outage.

The project first needs correct event ordering, materialized-state rebuilding,
action recovery, backup, and restore on one server.

## Decision

Build a single-server append-only event architecture first. The spike uses a
hash-chained JSONL file. The next server milestone may use embedded SQLite WAL
with rebuildable projections. Nodes continue last accepted allocations when the
server is unavailable and reject expired new actions.

Do not introduce Raft or another consensus layer until single-server recovery
is proven and measured availability requirements justify it.

## Consequences

Benefits:

- Backup, restore, and action recovery remain understandable.
- Event semantics stabilize before replication semantics.
- Smaller bootstrap and operational footprint.

Costs:

- New control decisions pause when the single server is unavailable.
- Operator API availability is limited by one server.
- Audit anchoring and off-host backup are required to protect history.

## Recovery evidence (2026-12-22)

A snapshot's recorded checksum and the handoff phase belong to the observed
history. A simulated action cannot establish that bytes exist on a node.
Authorize each recovery step against recorded state and check its result
before projection. Replaying a historical verification with no checksum
leaves the backup due for verification. A conflicting checksum fails replay.
An attachment records stateful ownership even after the writer detaches.

The same ordering applies to node state. Stage the next map, replace and
sync its file, then publish the map while still holding the store lock. This
costs a temporary copy of the index and keeps retries from taking an
idempotent success path for a change that failed to persist.

## Writer ownership (2026-12-22)

Writers take an exclusive nonblocking advisory lock on a permanent sidecar
before migration or replay. Restore and archive replacement take the same
destination lock. SQLite still checks the head in each append transaction.
Readers pin a read-only WAL transaction. Online backup derives its manifest
from the actual archive because commits can arrive between opening the reader
and copying the database. Locks coordinate cooperating processes on one
host. They provide no leader election or protection from an external editor.

The server validates each local observation on a cloned world while holding
the projection lock. It records and witnesses the observation before making
that clone visible. A validation failure leaves both log and world unchanged.
A witness failure after append still requires checking the anchor and replay.

## Goals in history (2026-12-22)

A submitted goal is authority, and authority that lives only in memory is lost
by the recovery this design depends on. History therefore records the whole
goal document, its source, and its withdrawal, before either takes effect. The
latest record for a goal is what the server drives. A goal is validated again
on recovery, and one that fails is suspended and reported, because one bad
document must not stop the others from being driven.

The scenario file is a statement made once and takes effect when it changes. A
git source is a standing order and is applied on every commit and every start.

This raised the log schema to version 2. The tables are the same, but an older
build would drop the goal while re-hashing and report intact history as corrupt.

## What history leaves out (2026-12-22)

Goals are driven continuously, and recording every run made the log grow by
about 34,000 events a day for each goal at rest. The log is loaded and verified
in full at every start and is never compacted. Two things are now left out:

- A run that dispatched nothing, observed no change, and explained itself exactly
  as the goal's previous run did.
- A readiness renewal that moves only the expiry, while one version is running.

Neither can change a rebuilt world except by letting readiness lapse, which a
starting server measures before acting on. Dispatches, evidence and operator
decisions are always recorded, and an authorization is always written before
the dispatch it allowed. The cost is that silence in the log no longer shows
that the server was running. Metrics show that.

## One anchor writer (2026-12-22)

The file lock covers one host, so it cannot stop a primary that is still running
elsewhere after its standby was promoted. The anchor is the one file both can
reach. A server checks that the anchor still ends with its own record before it
reconciles or records a decision, and stops if it does not. This detects a
second writer after it has written. It is not a lease, and it does not replace
stopping the old primary.

## Revisit when

Revisit after the single-server implementation survives tested crash recovery,
backup restore, and node reconnection, and when a concrete recovery-time or
availability target cannot be met by fast restart on another host.
