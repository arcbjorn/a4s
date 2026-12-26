package main

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/arcbjorn/a4s/eventlog"
)

// backup writes a verified copy of authoritative controller state.
//
// The event log is the only authoritative state a4s holds; everything else is
// derived from it. Backing it up is therefore the whole disaster-recovery
// story, and verifying the chain during the copy is what keeps a recovery point
// from being a guess.
func (c *cli) backup(args []string) error {
	flags := c.flagSet("backup")
	eventLog := flags.String("event-log", "", "absolute path to the durable event log")
	out := flags.String("out", "", "absolute path to write the backup to")
	verifyOnly := flags.String("verify", "", "verify an existing backup and exit")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}

	if *verifyOnly != "" {
		manifest, err := eventlog.VerifyBackup(*verifyOnly)
		if err != nil {
			return err
		}
		return c.reportManifest(manifest, *jsonOutput, "verified")
	}

	if *eventLog == "" || *out == "" {
		return fmt.Errorf("event-log and out are required")
	}
	store, err := eventlog.OpenReader(*eventLog)
	if err != nil {
		return err
	}
	defer store.Close()

	manifest, err := store.Backup(*out)
	if err != nil {
		return err
	}
	return c.reportManifest(manifest, *jsonOutput, "wrote")
}

// restore installs a verified backup.
//
// Verification happens before the destination is touched, so an operator
// recovering from a bad backup finds their existing log intact rather than
// overwritten by something unusable.
func (c *cli) restore(args []string) error {
	flags := c.flagSet("restore")
	from := flags.String("from", "", "absolute path to the backup archive")
	eventLog := flags.String("event-log", "", "absolute path to restore the log to")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *from == "" || *eventLog == "" {
		return fmt.Errorf("from and event-log are required")
	}

	// The log that is moved aside may be in a later epoch than the backup.
	before, err := eventlog.EpochAt(*eventLog)
	if err != nil {
		fmt.Fprintf(c.stderr, "warning: cannot tell which epoch the log that was here is in: %v; "+
			"if a node refuses this controller, stop it and run a4s takeover\n", err)
	}
	manifest, err := eventlog.Restore(*from, *eventLog)
	if err != nil {
		return err
	}
	// Reopening proves the restored file is a log this build can actually
	// recover from, rather than only bytes that verified.
	store, err := eventlog.Open(*eventLog)
	if err != nil {
		return fmt.Errorf("restored log does not open: %w", err)
	}
	defer store.Close()
	// Whoever wrote this history may still be running somewhere.
	if _, err := store.TakeOver("operator", "restored from a backup taken at "+manifest.TakenAt.Format(time.RFC3339), time.Now(), before); err != nil {
		return err
	}

	return c.reportManifest(manifest, *jsonOutput, "restored")
}

func (c *cli) reportManifest(manifest eventlog.BackupManifest, asJSON bool, verb string) error {
	if asJSON {
		return json.NewEncoder(c.stdout).Encode(manifest)
	}
	fmt.Fprintf(c.stdout, "%s backup: %d records, head %d, %d bytes, taken %s\n",
		verb, manifest.Records, manifest.HeadSequence, manifest.Bytes,
		manifest.TakenAt.Format("2006-01-02 15:04:05 UTC"))
	if manifest.HeadHash != "" {
		fmt.Fprintf(c.stdout, "head hash: %s\n", manifest.HeadHash)
	}
	return nil
}
