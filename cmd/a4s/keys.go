package main

import (
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

const keysUsage = `a4s keys init --keyset FILE --key-id control-1 --out PATH
  a4s keys rotate --keyset FILE --key-id control-2 --out PATH
  a4s keys retire --keyset FILE --key-id control-1
  a4s keys list --keyset FILE [--json]`

// keys manages controller signing key custody.
//
// Rotation is deliberately three steps rather than one. A key that stops
// signing must keep verifying until every envelope it signed has expired and
// every node has seen the new keyset; only then is retiring it safe. Collapsing
// that into a single command would make the unsafe path the easy one.
func (c *cli) keys(args []string) error {
	switch args[0] {
	case "init":
		return c.keysInit(args[1:])
	case "rotate":
		return c.keysRotate(args[1:])
	case "retire":
		return c.keysRetire(args[1:])
	case "list":
		return c.keysList(args[1:])
	default:
		return fmt.Errorf("unknown keys subcommand %q", args[0])
	}
}

func (c *cli) keysInit(args []string) error {
	flags := c.flagSet("keys init")
	keysetPath := flags.String("keyset", "", "path to write the controller keyset to")
	keyID := flags.String("key-id", "control-1", "identifier for the first signing key")
	out := flags.String("out", "", "path to write the new private signing key to")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keysetPath == "" || *out == "" {
		return fmt.Errorf("keyset and out are required")
	}
	if _, err := os.Stat(*keysetPath); err == nil {
		// Overwriting a keyset would silently strip the trust an existing fleet
		// depends on, so it must be a deliberate act rather than a re-run.
		return fmt.Errorf("keyset %s already exists; use keys rotate", *keysetPath)
	}

	public, private, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		return fmt.Errorf("generate signing key: %w", err)
	}
	// The keyset is built before anything touches disk, so a rejected key id
	// leaves no orphaned private key behind to block the corrected re-run.
	set, err := control.NewKeySet(*keyID, public, nowUTC())
	if err != nil {
		return err
	}
	if err := writeKeypair(*out, public, private); err != nil {
		return err
	}
	if err := writeKeySet(*keysetPath, set); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "initialized keyset %s with active key %s\n", *keysetPath, *keyID)
	fmt.Fprintf(c.stdout, "private key written to %s\n", *out)
	return nil
}

func (c *cli) keysRotate(args []string) error {
	flags := c.flagSet("keys rotate")
	keysetPath := flags.String("keyset", "", "path to the controller keyset")
	keyID := flags.String("key-id", "", "identifier for the new signing key")
	out := flags.String("out", "", "path to write the new private signing key to")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keysetPath == "" || *keyID == "" || *out == "" {
		return fmt.Errorf("keyset, key-id, and out are required")
	}

	set, err := readKeySet(*keysetPath)
	if err != nil {
		return err
	}
	previous, err := set.Active()
	if err != nil {
		return err
	}
	public, private, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		return fmt.Errorf("generate signing key: %w", err)
	}
	// Rotation is validated before the key is written. A refused rotation, such
	// as a reused key id, must not leave a private key on disk that nothing
	// trusts and that blocks the next attempt at the same path.
	rotated, err := set.Rotate(*keyID, public, nowUTC())
	if err != nil {
		return err
	}
	// The private key is written before the keyset that trusts it. The reverse
	// order could leave nodes trusting an active key whose private half was
	// never stored, which no one could ever sign with.
	if err := writeKeypair(*out, public, private); err != nil {
		return err
	}
	if err := writeKeySet(*keysetPath, rotated); err != nil {
		return err
	}

	fmt.Fprintf(c.stdout, "rotated: %s is now active, %s still verifies\n", *keyID, previous.KeyID)
	fmt.Fprintf(c.stdout, "private key written to %s\n", *out)
	fmt.Fprintf(c.stdout, "\nDistribute the keyset to every node, restart the server with the new\n")
	fmt.Fprintf(c.stdout, "signing key, and only then run:\n  a4s keys retire --keyset %s --key-id %s\n",
		*keysetPath, previous.KeyID)
	return nil
}

func (c *cli) keysRetire(args []string) error {
	flags := c.flagSet("keys retire")
	keysetPath := flags.String("keyset", "", "path to the controller keyset")
	keyID := flags.String("key-id", "", "key to stop trusting")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keysetPath == "" || *keyID == "" {
		return fmt.Errorf("keyset and key-id are required")
	}

	set, err := readKeySet(*keysetPath)
	if err != nil {
		return err
	}
	retired, err := set.Retire(*keyID, nowUTC())
	if err != nil {
		return err
	}
	if err := writeKeySet(*keysetPath, retired); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "retired %s; envelopes signed by it are no longer accepted\n", *keyID)
	fmt.Fprintf(c.stdout, "distribute the updated keyset to every node\n")
	return nil
}

func (c *cli) keysList(args []string) error {
	flags := c.flagSet("keys list")
	keysetPath := flags.String("keyset", "", "path to the controller keyset")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keysetPath == "" {
		return fmt.Errorf("keyset is required")
	}
	set, err := readKeySet(*keysetPath)
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(c.stdout).Encode(set)
	}
	fmt.Fprintf(c.stdout, "%-16s  %-9s  %-20s  %s\n", "KEY ID", "STATE", "CREATED", "NOTE")
	for _, key := range set.Sorted() {
		note := ""
		switch key.State {
		case control.KeyAccepted:
			note = "verifies but no longer signs"
		case control.KeyRetired:
			note = "no longer trusted"
		case control.KeyActive:
			note = "signs new envelopes"
		}
		fmt.Fprintf(c.stdout, "%-16s  %-9s  %-20s  %s\n", key.KeyID, key.State,
			key.CreatedAt.Format("2006-01-02 15:04:05"), note)
	}
	return nil
}

func readKeySet(path string) (control.KeySet, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return control.KeySet{}, fmt.Errorf("read keyset: %w", err)
	}
	return control.DecodeKeySet(raw)
}

func writeKeySet(path string, set control.KeySet) error {
	encoded, err := json.MarshalIndent(set, "", "  ")
	if err != nil {
		return fmt.Errorf("encode keyset: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create keyset directory: %w", err)
	}
	// The keyset is public material, but it decides what a node trusts, so it
	// is written read-only to others to make tampering require intent. It is
	// replaced atomically: a crash mid-write must leave the previous keyset,
	// not a truncated one no node can parse.
	if err := fsutil.WriteFileAtomic(path, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write keyset: %w", err)
	}
	return nil
}

// encodeBase64 matches the encoding keygen uses, so keys produced by either
// command load through the same path.
func encodeBase64(raw []byte) string {
	return base64.RawStdEncoding.EncodeToString(raw)
}

func nowUTC() time.Time { return time.Now().UTC() }

// keygen writes an Ed25519 keypair to disk. Keys are written to files with
// restrictive permissions and never printed, because a private key echoed to a
// terminal ends up in scrollback and shell history.
func (c *cli) keygen(args []string) error {
	flags := c.flagSet("keygen")
	out := flags.String("out", "", "path for the private key; the public key gets a .pub suffix")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("out is required")
	}
	public, private, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		return fmt.Errorf("generate key: %w", err)
	}
	if err := writeKeypair(*out, public, private); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "wrote %s and %s.pub\n", *out, *out)
	return nil
}
