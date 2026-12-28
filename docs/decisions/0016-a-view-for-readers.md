# ADR 0016: Reader keys, and one view that is all they can read

- Status: Accepted
- Date: 2026-12-28

## Context

Every operator key can submit goals and approve anything. A web page that shows the state of the servers, or an agent
that explains why something is down, needs to read and must not hold such a key: a web page is reachable by more people,
and an agent follows text that others wrote.

The endpoints for reading return the goal documents and the event log as they are. Both contain the text of settings
files and the values of environment variables. a4s asks its users to keep secrets out of them, and cannot verify it.

## Decision

- A **reader key** is a key pair of its own, in a directory of its own (`--reader-keys`). It signs requests in the same way
  as an operator key.
- It is accepted for two endpoints only, `GET /v1/view` and `GET /v1/view/GOAL`. All others know operator keys only, so a new
  endpoint is closed to readers until somebody opens it.
- The view is a **document of its own** (package `operatorapi`) and not a filtered goal. Each field is copied by name. A new
  field of a goal does not appear until somebody adds it.
- A reader key may have 2,000 requests that have not expired, so that it cannot fill the memory of the server.
- The view is also served on the address of the metrics, because the operator API listens on loopback only. There it
  needs a signature, which `/metrics` does not.
- A key in both directories, or one name for two keys, stops the server at startup.

## Consequences

- A stolen reader key shows what runs, on which images, and what fails. It changes nothing.
- A reader sees all goals. There are no rights for some of them.
- Reasons and events are free text. What a node or a program says when it fails can quote a command or a variable. The
  server therefore replaces all strings in messages that occur in the settings of the goal, in this version or an
  earlier one. For a refused file, whose settings are not known, it replaces everything in quotes. A program that
  prints a setting in another form, such as in base64, is not caught.
- The server keeps the last events of each goal in memory for the view. Reading the event log for each request would
  delay the control loop, and a dashboard asks every few seconds.
- Fields of the view stay compatible, because programs outside of this repository read them.

## Alternatives

- **A flag "read-only" for operator keys.** Each endpoint would have to remember to check it, and goals would still
  show their settings.
- **Metrics only.** They say that a goal is not met, and not why.
- **A web page inside a4s.** A page shows one control plane, while its user often has several. A fault in it would be a
  fault in the program that holds the signing key.

## Revisit when

- Several teams share a control plane, and one must not see the goals of another.
