package main

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/server"
)

// approvalRequest is one decision an operator asked for on the command line.
type approvalRequest struct {
	id, goal, scope, reason string
	lifetime                time.Duration
	workload, from, to      string
	subject, decision       string
	// owner is the workload of the goal, as the log has it.
	owner           string
	issuedBy, keyID string
	key             ed25519.PrivateKey
}

// approve issues an operator-signed grant for one gated decision.
//
// A running server owns its event log, so the grant is sent to it. With the
// server stopped the same grant can be written to the log directly.
//
// The signing key is read from a file rather than an argument, for the same
// reason secret material is: a command line is visible in shell history and in
// process listings on a shared host.
func (c *cli) approve(args []string) error {
	flags := c.flagSet("approve")
	address := flags.String("server", "", "operator API address of a running server")
	eventLog := flags.String("event-log", "", "absolute path to the event log of a stopped server")
	goalID := flags.String("goal", "", "goal the approval authorizes")
	scope := flags.String("scope", "", "decision to authorize")
	issuedBy := flags.String("operator", "", "operator principal issuing the approval; defaults to the key id")
	keyPath := flags.String("key", "", "path to the operator private key")
	flags.StringVar(keyPath, "operator-key", "", "same as --key, as the other remote commands spell it")
	keyID := flags.String("key-id", "", "identifier of the signing key")
	reason := flags.String("reason", "", "why this is being approved")
	lifetime := flags.Duration("lifetime", control.DefaultApprovalLifetime,
		"how long the approval stands")
	id := flags.String("id", "", "approval id; defaults to goal-scope")
	revoke := flags.Bool("revoke", false, "withdraw a previously granted approval")
	listScopes := flags.Bool("scopes", false, "list the decisions that can be approved")
	workload := flags.String("workload", "", "workload a rollback approval applies to")
	from := flags.String("from", "", "image being rolled back from (defaults to the failing one)")
	to := flags.String("to", "", "expected known-good image to roll back to")
	subject := flags.String("subject", "", "attempt at an init step that is decided about, as a4s names it: copy/step/attempt")
	decision := flags.String("decision", "", "what that attempt did: succeeded, or retry to let the step run again")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *listScopes {
		return c.printScopes()
	}
	if *address != "" && *eventLog != "" {
		return fmt.Errorf("give either server, for a running server, or event-log, for a stopped one")
	}
	if *goalID == "" || *scope == "" {
		return fmt.Errorf("goal and scope are required")
	}
	connection := clientFlags{address: address, keyID: keyID, issuedBy: issuedBy, keyPath: keyPath}
	if *eventLog != "" {
		connection.address = new(string) // the settings may name a server, and this is not about it
	}
	if err := connection.fill(); err != nil {
		return err
	}
	if *address == "" && *eventLog == "" {
		return fmt.Errorf("give server, for a running server, or event-log, for a stopped one")
	}
	if *keyPath == "" || *keyID == "" {
		return fmt.Errorf("key and key-id are required")
	}
	if _, known := control.ApprovalScopes[*scope]; !known {
		return fmt.Errorf("scope %q is not one the kernel gates on; run --scopes to list them", *scope)
	}
	key, err := loadPrivateKey(*keyPath)
	if err != nil {
		return err
	}
	request := approvalRequest{
		id: *id, goal: *goalID, scope: *scope, reason: *reason, lifetime: *lifetime,
		workload: *workload, from: *from, to: *to, subject: *subject, decision: *decision,
		issuedBy: *issuedBy, keyID: *keyID, key: key,
	}
	if *scope == control.ScopeInitStep && *revoke {
		return fmt.Errorf("a decision about an init step took effect when it was given and cannot be withdrawn")
	}
	if request.id == "" {
		request.id = request.goal + "-" + request.scope
	}
	if request.issuedBy == "" {
		request.issuedBy = request.keyID
	}
	if *address != "" {
		return c.approveRemotely(*address, request, *revoke)
	}
	return c.approveOffline(*eventLog, request, *revoke)
}

// grant builds and signs the decision against the world and the version of the goal that it
// is made for.
func (c *cli) grant(request approvalRequest, world control.World, generation uint64, revoke bool,
	now time.Time) (control.SignedApproval, error) {

	grant := control.ApprovalGrant{
		ID: request.id, GoalID: request.goal, Scope: request.scope, IssuedBy: request.issuedBy,
		IssuedAt: now, ExpiresAt: now.Add(request.lifetime),
		Revision: world.Revision, Reason: request.reason, Generation: generation,
	}
	if request.scope == control.ScopeInitStep {
		grant.Subject, grant.Decision = request.subject, request.decision
	}
	// A rollback grant names both versions, so the decision stays bound to one
	// specific revert. They are read from the world rather than typed by the
	// operator: the point of the approval is to authorize what the cluster
	// actually observed failing, not an image someone remembered.
	if request.scope == "rollback" && !revoke {
		failed, target, err := rollbackVersions(world, request.workload, request.from, request.to)
		if err != nil {
			return control.SignedApproval{}, err
		}
		grant.Subject = failed
		grant.Rollback = target
		fmt.Fprintf(c.stdout, "rolling back %s\n  from %s\n    to %s\n", request.workload, failed, target)
	}
	return control.SignApproval(grant, request.keyID, request.key)
}

func (c *cli) reportGrant(grant control.ApprovalGrant) {
	fmt.Fprintf(c.stdout, "approved %s: %s for goal %s, generation %d\n",
		grant.ID, grant.Scope, grant.GoalID, grant.Generation)
	fmt.Fprintf(c.stdout, "issued by %s, expires %s\n",
		grant.IssuedBy, grant.ExpiresAt.Format(time.RFC3339))
}

func (c *cli) reportRevocation(request approvalRequest) {
	fmt.Fprintf(c.stdout, "revoked %s (%s for %s)\n", request.id, request.scope, request.goal)
}

// approveRemotely sends a signed decision to a running server, which verifies
// it against the operator keys it trusts before recording it.
func (c *cli) approveRemotely(address string, request approvalRequest, revoke bool) error {
	client := newOperatorClient(address, request.keyID, request.issuedBy, request.key)
	world, err := client.worldFor(request, revoke)
	if err != nil {
		return err
	}
	var generation uint64
	if !revoke {
		state, err := client.goalState(request.goal)
		if err != nil {
			return err
		}
		generation = state.Generation
	}
	signed, err := c.grant(request, world, generation, revoke, time.Now().UTC())
	if err != nil {
		return err
	}
	if revoke {
		if _, err := client.do(http.MethodPost, "/v1/approvals/revoke", signed); err != nil {
			return err
		}
		c.reportRevocation(request)
		return nil
	}
	answer, err := client.do(http.MethodPost, "/v1/approvals", signed)
	if err != nil {
		return err
	}
	var recorded control.ApprovalGrant
	if err := json.Unmarshal(answer, &recorded); err != nil {
		return fmt.Errorf("the approval was sent, but the answer could not be read: %w", err)
	}
	c.reportGrant(recorded)
	return nil
}

// worldFor fetches what a decision has to be made against.
//
// Only a rollback has to know what is running. Everything else needs the
// revision alone, and the world of a large cluster outgrows a response.
func (c *operatorClient) worldFor(request approvalRequest, revoke bool) (control.World, error) {
	var world control.World
	if request.scope == "rollback" && !revoke {
		answer, err := c.do(http.MethodGet, "/v1/world", nil)
		if err != nil {
			return world, err
		}
		if err := json.Unmarshal(answer, &world); err != nil {
			return world, fmt.Errorf("decode world: %w", err)
		}
		return world, nil
	}
	answer, err := c.do(http.MethodGet, "/v1/status", nil)
	if err != nil {
		return world, err
	}
	var status server.Status
	if err := json.Unmarshal(answer, &status); err != nil {
		return world, fmt.Errorf("decode status: %w", err)
	}
	world.Revision = status.Revision
	return world, nil
}

// approveOffline writes a signed decision to the event log of a stopped server.
func (c *cli) approveOffline(eventLog string, request approvalRequest, revoke bool) error {
	store, err := eventlog.Open(eventLog)
	if err != nil {
		return err
	}
	defer store.Close()
	projector, err := control.NewDurableProjector(control.World{}, store)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var generation uint64
	if !revoke {
		events, err := store.ReplayEvents()
		if err != nil {
			return err
		}
		generation = 1
		if _, last := control.LatestGoal(events, request.goal); last != nil {
			generation, request.owner = last.Generation, last.Workload.Name
		} else {
			fmt.Fprintf(c.stdout, "goal %s is not in this event log yet; this approves the first version of it that is submitted\n", request.goal)
		}
	}
	signed, err := c.grant(request, projector.World(), generation, revoke, now)
	if err != nil {
		return err
	}
	// The signature is verified here even though this process just produced it.
	// Signing and accepting are separate steps everywhere else in a4s, and a
	// path that skipped verification would be the one place a malformed grant
	// could enter the log.
	public, ok := request.key.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("operator key is not an ed25519 key")
	}
	verified, err := control.VerifyApproval(signed,
		map[string]ed25519.PublicKey{request.keyID: public}, now)
	if err != nil {
		return fmt.Errorf("refusing to record an approval that does not verify: %w", err)
	}

	if revoke {
		if _, granted := projector.World().Approvals[verified.ID]; !granted {
			return fmt.Errorf("approval %q was never granted", verified.ID)
		}
		revocation := control.Evidence{
			Kind: control.EvidenceApprovalRevoked, Target: verified.ID,
			Source:     "operator:" + verified.IssuedBy,
			ObservedAt: control.RevocationTime(verified, now),
			Observed: map[string]string{
				"goal": verified.GoalID, "scope": verified.Scope,
				"revoked_by": verified.IssuedBy, "reason": verified.Reason,
			},
		}
		if err := recordOperatorDecision(store, projector, verified, revocation,
			"approval revoked"); err != nil {
			return err
		}
		c.reportRevocation(request)
		return nil
	}

	if err := control.CheckRegrant(projector.World().Approvals[verified.ID], verified); err != nil {
		return err
	}
	evidence := verified.Evidence()
	if verified.Scope == "rollback" {
		evidence.Observed["rollback_workload"] = request.workload
	}
	if verified.Scope == control.ScopeInitStep && request.owner != "" {
		evidence.Observed["init_workload"] = request.owner
	}
	if err := recordOperatorDecision(store, projector, verified, evidence,
		"approval granted"); err != nil {
		return err
	}
	c.reportGrant(verified)
	return nil
}

// recordOperatorDecision appends an operator decision to durable history and
// applies it to the projection.
//
// The log is written first. A projection updated without a durable record would
// vanish on restart, silently withdrawing an authorization the operator was
// told had been granted — the failure mode that matters most here, because the
// operator has already moved on believing the decision stands.
func recordOperatorDecision(store *eventlog.File, projector *control.DurableProjector,
	grant control.ApprovalGrant, evidence control.Evidence, message string) error {

	return projector.ProjectWithRecord(evidence, func(uint64) error {
		if err := store.Append(control.Event{
			Sequence: store.NextSequence(), At: evidence.ObservedAt,
			Type: control.EventObservationRecorded, Actor: "operator:" + grant.IssuedBy,
			GoalID: grant.GoalID, Target: grant.ID, Kind: evidence.Kind,
			Message: message + ": " + grant.Scope, Evidence: &evidence,
		}); err != nil {
			return fmt.Errorf("record operator decision: %w", err)
		}
		return nil
	})
}

func (c *cli) printScopes() error {
	names := make([]string, 0, len(control.ApprovalScopes))
	for scope := range control.ApprovalScopes {
		names = append(names, scope)
	}
	sort.Strings(names)
	for _, scope := range names {
		fmt.Fprintf(c.stdout, "  %-22s %s\n", scope, control.ApprovalScopes[scope])
	}
	return nil
}

// history answers what happened, narrowed to what the operator asked about.
//
// The unfiltered log stops being readable on the first busy day, and an
// operator who cannot find the relevant entries will stop consulting it, which
// defeats the point of keeping durable history at all.
func (c *cli) history(args []string) error {
	flags := c.flagSet("history")
	eventLog := flags.String("event-log", "", "absolute path to the durable event log")
	goalID := flags.String("goal", "", "only events for this goal")
	target := flags.String("target", "", "only events naming this target")
	kind := flags.String("kind", "", "only this event type or evidence kind")
	since := flags.Duration("since", 0, "only events within this window")
	until := flags.Duration("until", 0, "only events older than this")
	limit := flags.Int("limit", 0, "keep at most this many of the most recent events")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *eventLog == "" {
		return fmt.Errorf("event-log is required")
	}

	events, err := readEvents(*eventLog)
	if err != nil {
		return err
	}

	// The filter itself lives in the server package and is shared with the
	// operator API, so reading a log directly and querying a running control
	// plane cannot answer the same question differently.
	query := server.HistoryQuery{
		GoalID: *goalID, Target: *target, Kind: *kind, Limit: *limit,
	}
	now := time.Now()
	if *since > 0 {
		query.Since = now.Add(-*since)
	}
	if *until > 0 {
		query.Until = now.Add(-*until)
	}
	matched := query.Apply(events)

	if *jsonOutput {
		return json.NewEncoder(c.stdout).Encode(matched)
	}
	if len(matched) == 0 {
		fmt.Fprintln(c.stdout, "no matching events")
		return nil
	}
	for _, event := range matched {
		line := fmt.Sprintf("%02d  %s  %-22s %-16s %s",
			event.Sequence, event.At.UTC().Format(time.RFC3339),
			event.Type, event.Actor, event.Message)
		if event.Target != "" {
			line += fmt.Sprintf(" [%s]", event.Target)
		}
		fmt.Fprintln(c.stdout, strings.TrimRight(line, " "))
	}
	return nil
}

// rollbackVersions resolves which two images a rollback approval names.
//
// Reading them from the world is what makes the approval trustworthy: an
// operator authorizes the revert the cluster actually observed needing, and a
// typo becomes a refusal rather than a workload pinned to an image nobody
// checked. An explicit target must agree with the recorded observation.
func rollbackVersions(world control.World, workload, from, to string) (string, string, error) {
	if workload == "" {
		return "", "", fmt.Errorf("workload is required to approve a rollback")
	}
	failed := from
	if failed == "" {
		// Allocations are visited in id order. With two failing images on
		// record, map order would make the image an operator approves rolling
		// back from differ between runs of the same command.
		ids := make([]string, 0, len(world.Allocations))
		for id := range world.Allocations {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			allocation := world.Allocations[id]
			if allocation.Workload == workload && allocation.Phase == control.AllocationStopped &&
				(allocation.ExitCode != 0 || allocation.Restarts > 0) {
				failed = allocation.Image
				break
			}
		}
	}
	if failed == "" {
		return "", "", fmt.Errorf(
			"no failing allocation of %q was observed; pass --from to name the version explicitly", workload)
	}

	target := to
	if target == "" {
		target = world.KnownGood[workload]
	}
	if target == "" {
		return "", "", fmt.Errorf(
			"no known-good image is recorded for %q", workload)
	}
	if target == failed {
		return "", "", fmt.Errorf("refusing to roll %q back to the version that failed", workload)
	}
	if target != world.KnownGood[workload] {
		return "", "", fmt.Errorf("target does not match the known-good image for %q", workload)
	}
	return failed, target, nil
}
