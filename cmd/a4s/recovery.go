package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/arcbjorn/a4s/eventlog"
	"github.com/arcbjorn/a4s/recovery"
)

const recoveryUsage = `a4s recovery create [--config FILE] [--send]   on the controller: pack it, and send that away
  a4s recovery send [--config FILE]              send again what was packed
  a4s recovery receive --dir DIR                 on the machine that keeps the archives, over SSH
  a4s recovery fetch --host HOST --user USER --identity-file KEY --known-hosts FILE
  a4s recovery verify --from ARCHIVE --identity AGEKEY --public-key FILE [--binaries DIR]
  a4s recovery restore --from ARCHIVE --identity AGEKEY --public-key FILE [--binaries DIR]`

// recovery packs a controller for another machine and brings it back there.
//
// create and send run on a timer on the controller, receive on the machine that keeps
// the archives, and fetch, verify and restore wherever a person rebuilds it. Only those
// three need a private key that is kept away from both machines.
func (c *cli) recovery(args []string) error {
	switch args[0] {
	case "create":
		return c.recoveryCreate(args[1:])
	case "send":
		return c.recoverySend(args[1:])
	case "receive":
		return c.recoveryReceive(args[1:])
	case "fetch":
		return c.recoveryFetch(args[1:])
	case "verify":
		return c.recoveryVerify(args[1:])
	case "restore":
		return c.recoveryRestore(args[1:])
	default:
		return fmt.Errorf("recovery has no command %q", args[0])
	}
}

const (
	defaultRecoveryConfig = "/etc/a4s/recovery.json"
	// sendTimeout ends an upload that hangs before the next one is due.
	sendTimeout = 8 * time.Minute
)

func (c *cli) recoveryCreate(args []string) error {
	flags := c.flagSet("recovery create")
	path := flags.String("config", defaultRecoveryConfig, "what goes into the archive and where that goes")
	send := flags.Bool("send", false, "send it as well")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	config, err := recovery.LoadConfig(*path)
	if err != nil {
		return err
	}
	key, err := loadPrivateKey(config.SigningKey)
	if err != nil {
		return err
	}
	receipt, manifest, err := recovery.Create(config, key, buildVersion(), time.Now())
	if err != nil {
		return err
	}
	for _, missing := range manifest.Missing {
		fmt.Fprintf(c.stderr, "not there, so not in the archive: %s\n", missing)
	}
	for _, skipped := range manifest.Skipped {
		fmt.Fprintf(c.stderr, "not a regular file, so not in the archive: %s\n", skipped)
	}
	if *jsonOutput {
		if err := json.NewEncoder(c.stdout).Encode(receipt); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(c.stdout, "wrote %s: %d files, history up to %d, %d bytes\n",
			receipt.Name, len(manifest.Files), manifest.Log.HeadSequence, receipt.Bytes)
	}
	if !*send || len(config.Send) == 0 {
		return nil
	}
	return c.sendArchives(config)
}

func (c *cli) recoverySend(args []string) error {
	flags := c.flagSet("recovery send")
	path := flags.String("config", defaultRecoveryConfig, "where archives go")
	if err := flags.Parse(args); err != nil {
		return err
	}
	config, err := recovery.LoadConfig(*path)
	if err != nil {
		return err
	}
	if len(config.Send) == 0 {
		return fmt.Errorf("%s names no machine to send to", *path)
	}
	return c.sendArchives(config)
}

func (c *cli) sendArchives(config recovery.Config) error {
	signals, stop := signalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(signals, sendTimeout)
	defer cancel()
	if err := recovery.Send(ctx, config); err != nil {
		return err
	}
	names := make([]string, len(config.Send))
	for i, to := range config.Send {
		names[i] = to.Name
	}
	fmt.Fprintf(c.stdout, "stored and read back by %s\n", strings.Join(names, ", "))
	return nil
}

func (c *cli) recoveryReceive(args []string) error {
	flags := c.flagSet("recovery receive")
	dir := flags.String("dir", "", "absolute path to keep archives in")
	keep := flags.Int("keep", 144, "how many of the newest archives stay")
	keepDays := flags.Int("keep-days", 30, "for how many days the first archive of each day stays")
	maxFile := flags.Int64("max-file-mb", 1024, "how large one file may be")
	maxTotal := flags.Int64("max-total-mb", 20480, "how much all of them may take")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if !filepath.IsAbs(*dir) {
		return fmt.Errorf("dir needs an absolute path")
	}
	receiver := recovery.Receiver{
		Directory: *dir, Keep: *keep, KeepDays: *keepDays,
		MaxBytes: *maxFile << 20, MaxTotal: *maxTotal << 20, Now: time.Now,
	}
	return receiver.Serve(c.stdin, c.stdout)
}

func (c *cli) recoveryFetch(args []string) error {
	flags := c.flagSet("recovery fetch")
	host := flags.String("host", "", "machine that keeps the archives")
	port := flags.Int("port", 22, "its SSH port")
	user := flags.String("user", "", "the account that receives them")
	identity := flags.String("identity-file", "", "SSH key that account admits")
	knownHosts := flags.String("known-hosts", "", "file with that machine's SSH host key")
	name := flags.String("name", "", "which file to get (default: the newest archive)")
	out := flags.String("out", ".", "directory to write it to")
	if err := flags.Parse(args); err != nil {
		return err
	}
	to, err := recovery.Destination{
		Name: "source", Host: *host, Port: *port, User: *user, Identity: *identity, KnownHosts: *knownHosts,
	}.Checked()
	if err != nil {
		return err
	}
	directory, err := filepath.Abs(*out)
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	connection, err := recovery.Dial(ctx, to)
	if err != nil {
		return err
	}
	path, err := connection.Fetch(*name, directory)
	if err = errors.Join(err, connection.Close()); err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, path)
	return nil
}

// archiveFlags are what every command that opens an archive needs.
type archiveFlags struct{ from, identity, signer, staging *string }

func (f archiveFlags) open() (*recovery.Archive, error) {
	if *f.from == "" || *f.identity == "" || *f.signer == "" {
		return nil, fmt.Errorf("from, identity and public-key are required")
	}
	signer, err := loadPublicKey(*f.signer)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(*f.identity)
	if err != nil {
		return nil, fmt.Errorf("read recovery key: %w", err)
	}
	defer file.Close()
	identities, err := age.ParseIdentities(file)
	if err != nil {
		return nil, fmt.Errorf("read recovery key: %w", err)
	}
	staging, err := filepath.Abs(*f.staging)
	if err != nil {
		return nil, err
	}
	return recovery.Open(*f.from, staging, identities, signer)
}

func (c *cli) recoveryVerify(args []string) error {
	flags := c.flagSet("recovery verify")
	opened := archiveFlags{
		from: flags.String("from", "", "archive to check"), identity: flags.String("identity", "", "file with the age recovery key"),
		signer:  flags.String("public-key", "", "public half of the controller's signing key"),
		staging: flags.String("staging", os.TempDir(), "where to unpack it for the moment"),
	}
	programs := flags.String("binaries", "", "directory that must have the programs the archive needs")
	jsonOutput := flags.Bool("json", false, "emit the manifest as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	archive, err := opened.open()
	if err != nil {
		return err
	}
	defer archive.Close()
	if *jsonOutput {
		err = json.NewEncoder(c.stdout).Encode(archive.Manifest)
	} else {
		c.describe(archive)
	}
	if err != nil || len(archive.Manifest.Binaries) == 0 {
		return err
	}
	directory := cmp.Or(*programs, filepath.Dir(*opened.from))
	said := fmt.Sprintf("programs: in %s, and what the archive says", directory)
	if err := archive.CheckPrograms(directory); err != nil {
		if *programs != "" {
			return fmt.Errorf("the archive is intact, and cannot be restored with its program: %w", err)
		}
		said = "programs: NOT beside the archive; get what is named above as well"
	}
	if !*jsonOutput {
		fmt.Fprintln(c.stdout, said)
	}
	return nil
}

func (c *cli) describe(archive *recovery.Archive) {
	manifest := archive.Manifest
	fmt.Fprintf(c.stdout, "archive %s of %s, made by a4s %s, is intact\n", manifest.Generation, manifest.Host, manifest.Build)
	fmt.Fprintf(c.stdout, "history: %d records, %d goals, %d allocations, %d volumes\n",
		manifest.Log.Records, archive.Goals, archive.Allocations, archive.Volumes)
	fmt.Fprintf(c.stdout, "files: %d\n", len(manifest.Files))
	for _, binary := range manifest.Binaries {
		fmt.Fprintf(c.stdout, "program: %s is %s\n", binary.Path, binary.Object())
	}
	for _, missing := range manifest.Missing {
		fmt.Fprintf(c.stdout, "was not there: %s\n", missing)
	}
	if manifest.Moving {
		fmt.Fprintln(c.stdout, "history went on while the files were read; compare the node's copies with a4s status after a restore")
	}
}

func (c *cli) recoveryRestore(args []string) error {
	flags := c.flagSet("recovery restore")
	opened := archiveFlags{
		from: flags.String("from", "", "archive to restore"), identity: flags.String("identity", "", "file with the age recovery key"),
		signer:  flags.String("public-key", "", "public half of the controller's signing key"),
		staging: flags.String("staging", os.TempDir(), "where to unpack it for the moment"),
	}
	root := flags.String("root", "/", "directory to restore under")
	only := flags.String("only", "", "comma-separated paths to limit it to, such as the controller's own on a node that is still there")
	replace := flags.Bool("replace", false, "move files aside that are in the way")
	binaries := flags.String("binaries", "", "directory with the stored programs, to put those back as well")
	reason := flags.String("reason", "", "why, for the history")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	archive, err := opened.open()
	if err != nil {
		return err
	}
	defer archive.Close()
	placement := recovery.Placement{Root: *root, Replace: *replace, Reason: *reason, Binaries: *binaries}
	if *only != "" {
		placement.Only = strings.Split(*only, ",")
	}
	restored, err := archive.Restore(placement, time.Now())
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(c.stdout).Encode(restored)
	}
	c.describe(archive)
	fmt.Fprintf(c.stdout, "restored %d files under %s\n", len(restored.Files), *root)
	for _, aside := range restored.Replaced {
		fmt.Fprintf(c.stdout, "moved aside: %s\n", aside)
	}
	for _, warning := range restored.Warnings {
		fmt.Fprintf(c.stderr, "warning: %s\n", warning)
	}
	if restored.Epoch != "" {
		fmt.Fprintf(c.stdout, "event log: %s, in epoch %s\n", restored.EventLog, restored.Epoch)
		fmt.Fprintln(c.stdout, "a node that this controller reaches first refuses the one it replaces from then on")
	}
	return nil
}

// takeover makes the replica of a standby, or any other copy of a history, the one that
// is in control.
func (c *cli) takeover(args []string) error {
	flags := c.flagSet("takeover")
	eventLog := flags.String("event-log", "", "absolute path to the event log that goes on")
	anchorPath := flags.String("anchor", "", "absolute path to the anchor that the other controller wrote to")
	reason := flags.String("reason", "", "why, for the history")
	behind := flags.Bool("accept-loss", false, "go on although the anchor has seen history that this log lacks, and begin another anchor")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *eventLog == "" || *reason == "" {
		return fmt.Errorf("event-log and reason are required")
	}
	store, err := eventlog.Open(*eventLog)
	if err != nil {
		return err
	}
	defer store.Close()
	lost := false
	if *anchorPath != "" {
		anchor, err := eventlog.OpenAnchor(*anchorPath)
		if err != nil {
			return err
		}
		if err := anchor.Check(store); err != nil {
			if !*behind {
				return fmt.Errorf("this log is not the latest there is: %w", err)
			}
			lost = true
		}
	}
	epoch, err := store.TakeOver("operator", *reason, time.Now())
	if err != nil {
		return err
	}
	if lost {
		// The old one stands for history that nobody has any more, and a server would not
		// start with it.
		head := store.Head()
		aside, err := eventlog.ReplaceAnchor(*anchorPath, head.Sequence, head.Hash)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "the anchor that has seen more is at %s, and a new one begins here\n", aside)
	}
	fmt.Fprintf(c.stdout, "started epoch %s\n", epoch)
	return nil
}
