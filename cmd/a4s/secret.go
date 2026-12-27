package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/term"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/internal/secretfile"
	"github.com/arcbjorn/a4s/server"
)

// secret writes a value into an encrypted file, or hands such a file to a server and prints
// the version by which a goal names it.
func (c *cli) secret(args []string) error {
	flags := c.flagSet("secret")
	connection := registerClientFlags(flags)
	file := flags.String("file", "", "file encrypted with sops; its name contains .enc., as in keys.enc.yaml")
	set := flags.String("set", "", "`name` of an entry to set in the file, which is created if it does not exist; the value is read from the terminal or from standard input")
	recipients := flags.String("recipients", "", "age public `keys` that can decrypt a new file, separated by commas (default: the rules in .sops.yaml, or else the key of this node)")
	ageKey := flags.String("age-key", "/var/lib/a4s/age-key.txt", "age key of this node")
	sops := flags.String("sops", installedSops(), "sops program")
	if err := parse(flags, args, "file"); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("file is required")
	}
	if *set != "" {
		return c.setSecret(secretEntry{file: *file, name: *set, recipients: *recipients, ageKey: *ageKey, sops: *sops})
	}
	content, err := os.ReadFile(*file)
	if err != nil {
		return fmt.Errorf("read secret file: %w", err)
	}
	client, err := connection.client()
	if err != nil {
		return err
	}
	version, err := uploadSecret(client, *file, content)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stdout, version)
	return nil
}

// uploadSecret hands an encrypted file to a server. The version is the same as the file's
// sha256sum, so a goal can be written without this.
func uploadSecret(client *operatorClient, name string, content []byte) (string, error) {
	// The server checks this as well, but by then a file in plain text has left.
	if err := secretfile.Check(content); err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	answer, err := client.do(http.MethodPost, "/v1/secrets", server.SecretFileBody{File: content})
	if err != nil {
		return "", err
	}
	var stored server.SecretFileBody
	if err := json.Unmarshal(answer, &stored); err != nil {
		return "", fmt.Errorf("decode answer: %w", err)
	}
	return stored.Version, nil
}

// secretEntry is one value of an encrypted file, and what it takes to put it there.
type secretEntry struct{ file, name, recipients, ageKey, sops string }

var (
	entryName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,252}$`)
	nodeKeyLine  = regexp.MustCompile(`(?m)^# public key: (age1[a-z0-9]+)$`)
	sopsRuleFile = ".sops.yaml"
)

// setSecret runs sops, which alone knows how its files are made. The value goes there through
// a pipe: neither the list of processes nor the disk ever has it in plain text.
func (c *cli) setSecret(entry secretEntry) error {
	if !strings.Contains(filepath.Base(entry.file), ".enc.") {
		return fmt.Errorf("the name of an encrypted file has .enc. in it, like keys.enc.yaml, and %q has not", entry.file)
	}
	if !entryName.MatchString(entry.name) {
		return fmt.Errorf("%q is not a name for an entry: use letters, digits, dots, dashes and underscores", entry.name)
	}
	_, err := os.Stat(entry.file)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if exists && entry.recipients != "" {
		return errors.New("--recipients is for a new file; use sops updatekeys for one that exists")
	}
	var arguments []string
	if exists {
		content, err := os.ReadFile(entry.file)
		if err != nil {
			return err
		}
		if err := secretfile.Check(content); err != nil {
			return fmt.Errorf("%s: %w", entry.file, err)
		}
		arguments = []string{"set", "--value-stdin", entry.file, `["` + entry.name + `"]`}
	} else {
		// JSON goes in, because every value can be written in it, and the file has the format
		// that its name says.
		arguments = []string{"encrypt", "--filename-override", entry.file, "--input-type", "json"}
		if entry.recipients == "" && !hasSopsRules() {
			if entry.recipients, err = nodeRecipient(entry.ageKey); err != nil {
				return err
			}
		}
		if entry.recipients != "" {
			arguments = append(arguments, "--age", entry.recipients)
		}
	}
	value, err := c.readValue(entry.name)
	if err != nil {
		return err
	}
	var input any = value
	if !exists {
		input = map[string]string{entry.name: value}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	command := exec.Command(entry.sops, arguments...)
	command.Stdin = bytes.NewReader(raw)
	command.Env = os.Environ()
	if _, err := os.Stat(entry.ageKey); err == nil && os.Getenv("SOPS_AGE_KEY_FILE") == "" {
		command.Env = append(command.Env, "SOPS_AGE_KEY_FILE="+entry.ageKey)
	}
	var out, problem bytes.Buffer
	command.Stdout, command.Stderr = &out, &problem
	if err := command.Run(); err != nil {
		return fmt.Errorf("sops: %w: %s", err, strings.TrimSpace(problem.String()))
	}
	if !exists {
		if err := secretfile.Check(out.Bytes()); err != nil {
			return err
		}
		// Whoever can read it can do nothing with it, and git has to be able to.
		if err := fsutil.WriteFileExclusive(entry.file, out.Bytes(), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(c.stdout, "%s is set in %s\n", entry.name, entry.file)
	return nil
}

// readValue asks for a value without showing it, or reads it from a pipe. The end of the line
// is not a part of it.
func (c *cli) readValue(name string) (string, error) {
	var raw []byte
	var err error
	if file, is := c.stdin.(*os.File); is && term.IsTerminal(int(file.Fd())) {
		fmt.Fprintf(c.stderr, "%s: ", name)
		raw, err = term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(c.stderr)
	} else {
		raw, err = io.ReadAll(io.LimitReader(c.stdin, secretfile.MaxSize))
	}
	if err != nil {
		return "", fmt.Errorf("read the value: %w", err)
	}
	value := strings.TrimRight(string(raw), "\r\n")
	if value == "" {
		return "", errors.New("the value is empty")
	}
	if strings.ToValidUTF8(value, "") != value {
		return "", errors.New("the value is not text; encode it, for example in base64")
	}
	return value, nil
}

// hasSopsRules looks for the rules of sops where sops does: here and in every directory above.
func hasSopsRules() bool {
	directory, err := os.Getwd()
	if err != nil {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, sopsRuleFile)); err == nil {
			return true
		}
		above := filepath.Dir(directory)
		if above == directory {
			return false
		}
		directory = above
	}
}

// nodeRecipient is the public key of the node on this host.
func nodeRecipient(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrPermission) {
		return "", fmt.Errorf("%w; the key of the node belongs to root, so try it with sudo, or name the --recipients", err)
	}
	if err != nil {
		return "", fmt.Errorf("find who can decrypt the file: %w; name the --recipients", err)
	}
	found := nodeKeyLine.FindSubmatch(raw)
	if found == nil {
		return "", fmt.Errorf("%s names no public key; name the --recipients", path)
	}
	return string(found[1]), nil
}

// installedSops prefers the one that the node agent uses.
func installedSops() string {
	if _, err := os.Stat("/opt/a4s/bin/sops"); err == nil {
		return "/opt/a4s/bin/sops"
	}
	return "sops"
}

// encryptedBeside returns the encrypted files that a goal document names.
func encryptedBeside(goal control.Goal) []string {
	var files []string
	for _, ref := range goal.Workload.Secrets {
		if ref.From != "" {
			files = append(files, ref.From)
		}
	}
	return files
}
