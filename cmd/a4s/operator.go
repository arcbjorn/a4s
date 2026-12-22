package main

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/server"
)

// approve issues an operator-signed grant for one gated decision.
//
// The signing key is read from a file rather than an argument, for the same
// reason secret material is: a command line is visible in shell history and in
// process listings on a shared host.
func (c *cli) approve(args []string) error {
	flags := c.flagSet("approve")
	eventLog := flags.String("event-log", "", "absolute path to the durable event log")
	goalID := flags.String("goal", "", "goal the approval authorizes")
	scope := flags.String("scope", "", "decision to authorize")
	issuedBy := flags.String("operator", "", "operator principal issuing the approval")
	keyPath := flags.String("key", "", "path to the operator private key")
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
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *listScopes {
		return c.printScopes()
	}
	if *eventLog == "" || *goalID == "" || *scope == "" {
		return fmt.Errorf("event-log, goal, and scope are required")
	}
	if *issuedBy == "" || *keyPath == "" || *keyID == "" {
		return fmt.Errorf("operator, key, and key-id are required")
	}
	if _, known := control.ApprovalScopes[*scope]; !known {
		return fmt.Errorf("scope %q is not one the kernel gates on; run --scopes to list them", *scope)
	}

	key, err := loadPrivateKey(*keyPath)
	if err != nil {
		return err
	}
	approvalID := *id
	if approvalID == "" {
		approvalID = *goalID + "-" + *scope
	}

	store, err := eventlog.Open(*eventLog)
	if err != nil {
		return err
	}
	defer store.Close()
	projector, err := control.NewDurableProjector(control.World{}, store)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	grant := control.ApprovalGrant{
		ID: approvalID, GoalID: *goalID, Scope: *scope, IssuedBy: *issuedBy,
		IssuedAt: now, ExpiresAt: now.Add(*lifetime),
		Revision: projector.World().Revision, Reason: *reason,
	}

	// A rollback grant names both versions, so the decision stays bound to one
	// specific revert. They are read from the world rather than typed by the
	// operator: the point of the approval is to authorize what the cluster
	// actually observed failing, not an image someone remembered.
	if *scope == "rollback" && !*revoke {
		failed, target, err := rollbackVersions(projector.World(), *workload, *from, *to)
		if err != nil {
			return err
		}
		grant.Subject = failed
		grant.Rollback = target
		fmt.Fprintf(c.stdout, "rolling back %s\n  from %s\n    to %s\n", *workload, failed, target)
	}
	signed, err := control.SignApproval(grant, *keyID, key)
	if err != nil {
		return err
	}
	// The signature is verified here even though this process just produced it.
	// Signing and accepting are separate steps everywhere else in a4s, and a
	// path that skipped verification would be the one place a malformed grant
	// could enter the log.
	public, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("operator key is not an ed25519 key")
	}
	verified, err := control.VerifyApproval(signed,
		map[string]ed25519.PublicKey{*keyID: public}, now)
	if err != nil {
		return fmt.Errorf("refusing to record an approval that does not verify: %w", err)
	}

	if *revoke {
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
		fmt.Fprintf(c.stdout, "revoked %s (%s for %s)\n", verified.ID, verified.Scope, verified.GoalID)
		return nil
	}

	if err := control.CheckRegrant(projector.World().Approvals[verified.ID], verified); err != nil {
		return err
	}
	evidence := verified.Evidence()
	if verified.Scope == "rollback" {
		evidence.Observed["rollback_workload"] = *workload
	}
	if err := recordOperatorDecision(store, projector, verified, evidence,
		"approval granted"); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "approved %s: %s for goal %s\n", verified.ID, verified.Scope, verified.GoalID)
	fmt.Fprintf(c.stdout, "issued by %s, expires %s\n",
		verified.IssuedBy, verified.ExpiresAt.Format(time.RFC3339))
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

	return projector.ProjectWithRecord(evidence, func() error {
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
