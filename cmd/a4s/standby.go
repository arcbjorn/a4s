package main

import (
	"cmp"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/internal/secretfile"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/server"
)

// DefaultFollowInterval is how often a standby asks the primary for new records.
const DefaultFollowInterval = 5 * time.Second

// standby follows a primary's history into a local replica.
//
// Losing the control plane does not stop workloads; nodes keep running what they
// were told to run. What is lost is the ability to change anything, and that is
// what a follower shortens. It is not consensus and holds no election: there is
// one writer, and promotion is a decision a person or a supervisor makes.
//
// What this adds is the part that is easy to get wrong by hand. A replica that
// had fallen behind and was promoted anyway would silently roll history
// backwards, resurrecting revoked approvals and forgetting allocations that
// exist. Every record is re-derived against the follower's own chain rather than
// copied, and the head it reaches is witnessed in an anchor, so a later `a4s
// server` against the same log and anchor refuses to start if it is behind.
//
// Promotion is therefore not a mode of this command: it is `a4s takeover` on the
// replica's log, which starts a new epoch, and then `a4s server` on that log and anchor,
// which runs the same recovery, verification, and anchor check as any other start. A
// promotion-only shortcut would be a second path nothing else exercises. Until somebody
// has taken control over, a server refuses to start on a replica.
func (c *cli) standby(args []string) error {
	flags := c.flagSet("standby")
	connection := registerClientFlags(flags)
	eventLog := flags.String("event-log", "", "absolute path to this replica's event log")
	anchorPath := flags.String("anchor", "",
		"absolute path to this replica's chain-head anchor; required")
	file := flags.String("file", "",
		"scenario supplying the same base world the primary was started with")
	interval := flags.Duration("interval", DefaultFollowInterval,
		"how often to ask the primary for new records")
	secretFiles := flags.String("secret-files", "",
		"directory for the encrypted secret files that goals name (default: secret-files next to the event log)")
	publicKey := flags.String("public-key", "", "public half of the primary's signing key, to know its history by")
	publicKeyID := flags.String("public-key-id", "control-1", "the name of that key")
	keyset := flags.String("keyset", "", "controller keyset to trust (supersedes --public-key)")
	unsigned := flags.Bool("accept-unsigned", false, "take history nobody has signed, from a primary of an older version")
	once := flags.Bool("once", false, "sync once and report, rather than following")
	logLevel := flags.String("log-level", "info", "log verbosity: debug, info, warn, or error")
	logFormat := flags.String("log-format", "text", "log format: text or json")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *eventLog == "" || *anchorPath == "" {
		return fmt.Errorf("event-log and anchor are required")
	}
	logger, err := obs.New(obs.Config{
		Level: *logLevel, Format: obs.Format(*logFormat), Component: "standby",
	})
	if err != nil {
		return err
	}
	client, err := connection.client()
	if err != nil {
		return err
	}
	// Whatever is in the history is what a promoted replica believes, approvals and
	// goals among it. So it has to be the primary's.
	var trusted map[string]ed25519.PublicKey
	switch {
	case *keyset != "":
		set, err := readKeySet(*keyset)
		if err != nil {
			return err
		}
		if trusted, err = set.TrustMap(); err != nil {
			return err
		}
	case *publicKey != "":
		key, err := loadPublicKey(*publicKey)
		if err != nil {
			return err
		}
		trusted = map[string]ed25519.PublicKey{*publicKeyID: key}
	case !*unsigned:
		return fmt.Errorf("public-key or keyset is required, to know the primary's history from somebody else's")
	}

	// The base world carries what the log does not: node inventory, capacity,
	// and any approval granted outside recorded history. A follower configured
	// without it promotes successfully and comes up missing exactly those
	// facts, which is a quiet failure rather than a loud one.
	base := control.World{}
	if *file != "" {
		var err error
		if base, _, err = loadInventory(*file); err != nil {
			return err
		}
	} else {
		logger.Warn("no base scenario supplied; a promoted replica will have no node inventory")
	}

	follower, err := server.OpenStandby(server.Config{
		EventLog: *eventLog, Anchor: *anchorPath, Base: base,
	})
	if err != nil {
		return err
	}
	defer follower.Close()
	files := secretfile.Store{Dir: cmp.Or(*secretFiles, defaultSecretFiles(*eventLog))}

	if *once {
		return syncStandby(logger, client, trusted, follower, files)
	}

	ctx, stop := signalContext()
	defer stop()
	ticker := time.NewTicker(*interval)
	defer ticker.Stop()
	logger.Info("following primary",
		slog.String("event_log", *eventLog), slog.Duration("interval", *interval))
	// The first sync happens now rather than one interval from now: a standby
	// is usually started because the operator wants a current replica, and an
	// idle first tick is a window in which promotion would refuse for no
	// reason other than nobody having asked yet.
	if err := followTick(logger, client, trusted, follower, files); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			logger.Info("shutting down")
			return nil
		case <-ticker.C:
			if err := followTick(logger, client, trusted, follower, files); err != nil {
				return err
			}
		}
	}
}

// followTick runs one sync, separating the failure that ends following from
// the ones retrying exists to absorb.
//
// A primary that is unreachable is the case a standby exists for: retrying is
// the whole job, so transport failures are logged and swallowed. A divergence
// is the opposite case. The two logs were never the same history, this replica
// can never legitimately become the primary, and a loop that kept warning
// every few seconds would bury the one failure its operator most needs to act
// on. Exiting is what makes a supervisor restart it loudly or a person notice.
func followTick(logger *slog.Logger, client *operatorClient, trusted map[string]ed25519.PublicKey,
	follower *server.Standby, files secretfile.Store) error {

	err := syncStandby(logger, client, trusted, follower, files)
	if err == nil {
		return nil
	}
	if errors.Is(err, eventlog.ErrDiverged) {
		return fmt.Errorf("this replica is not a copy of the primary's history: %w", err)
	}
	logger.Warn("sync failed", slog.Any("error", err))
	return nil
}

// syncStandby fetches everything the follower is missing and applies it.
//
// It loops rather than making one request because the primary batches: a
// follower that had been down for a day would otherwise catch up one batch per
// tick and never converge on a busy cluster.
//
// With keys to know the primary by, nothing is stored that it has not signed. Without
// them the caller has agreed to that.
func syncStandby(logger *slog.Logger, client *operatorClient, trusted map[string]ed25519.PublicKey,
	follower *server.Standby, files secretfile.Store) error {

	applied := 0
	for {
		head := follower.Head()
		answer, err := client.ask(http.MethodGet,
			fmt.Sprintf("/v1/records?after=%d&limit=%d", head.Sequence, server.MaxRecordBatch), nil)
		if err != nil {
			return err
		}
		var records []eventlog.Record
		if err := json.Unmarshal(answer.body, &records); err != nil {
			return fmt.Errorf("decode records: %w", err)
		}
		if trusted != nil {
			if err := server.VerifyHead(answer.header.Get(server.HeadHeader), answer.nonce, trusted, head, records); err != nil {
				return fmt.Errorf("history after %d: %w", head.Sequence, err)
			}
		}
		if len(records) == 0 {
			break
		}
		count, err := follower.Ingest(records)
		if err != nil {
			// A divergence is not a transient failure. The two logs are not the
			// same history, and continuing to pull would be pulling from a
			// primary this replica can never legitimately become.
			return fmt.Errorf("ingest records after %d: %w", head.Sequence, err)
		}
		applied += count
		if count == 0 {
			// Nothing new was appended despite records arriving, which means
			// the follower already held them. Stop rather than spin.
			break
		}
	}

	head := follower.Head()
	if applied > 0 {
		logger.Info("replicated history",
			slog.Int("records", applied), slog.Uint64("head", head.Sequence))
	} else {
		logger.Debug("already caught up", slog.Uint64("head", head.Sequence))
	}
	return syncSecretFiles(client, files)
}

// syncSecretFiles copies the encrypted files that the goals name. They are not part of
// the history, and without them a promoted replica could start no copy on a new node.
func syncSecretFiles(client *operatorClient, files secretfile.Store) error {
	answer, err := client.do(http.MethodGet, "/v1/goals", nil)
	if err != nil {
		return err
	}
	var goals []control.Goal
	if err := json.Unmarshal(answer, &goals); err != nil {
		return fmt.Errorf("decode goals: %w", err)
	}
	for _, goal := range goals {
		for _, version := range goal.SecretFiles() {
			if _, err := files.Get(version); err == nil {
				continue
			}
			answer, err := client.do(http.MethodGet, "/v1/secrets/"+version, nil)
			if err != nil {
				return err
			}
			var body server.SecretFileBody
			if err := json.Unmarshal(answer, &body); err != nil {
				return fmt.Errorf("decode secret file: %w", err)
			}
			if got := control.SecretFileVersion(body.File); got != version {
				return fmt.Errorf("the primary sent secret file %s for %s", got, version)
			}
			if _, err := files.Put(body.File); err != nil {
				return err
			}
		}
	}
	return nil
}
