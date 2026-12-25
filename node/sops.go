package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

// SopsFiles opens files that were encrypted for this node with sops.
//
// The format and the program are the ones people already keep secrets in git with, so
// a4s brings none of its own. The node holds an age key that never leaves it.
type SopsFiles struct {
	Files secretfile.Store
	// Command is the sops program.
	Command string
	// KeyFile holds the node's age key, in the format of age-keygen.
	KeyFile string
}

const sopsLimit = 30 * time.Second

// Exit codes of sops.
const (
	sopsNoKey   = 128
	sopsAltered = 51
)

// notText is what sops writes in the place of a byte that is not text.
const notText = "\uFFFD"

// Fetch opens the file a reference pins and returns what the reference picks from it:
// the value of its key, or a JSON object of its env variables. Without either it is the
// object of everything in the file.
//
// No error repeats what is in the file, nor what sops has to say about it.
func (f *SopsFiles) Fetch(ctx context.Context, ref control.SecretRef) (SecretMaterial, error) {
	if f == nil {
		return SecretMaterial{}, errors.New("this node opens no secret files")
	}
	content, err := f.Files.Get(ref.Version)
	if err != nil {
		return SecretMaterial{}, err
	}
	values, err := f.open(ctx, content)
	if err != nil {
		return SecretMaterial{}, err
	}
	if ref.Key != "" {
		value, err := pick(values, ref.Key)
		return SecretMaterial{value: []byte(value)}, err
	}
	picked := make(map[string]string)
	names := ref.Env
	if len(names) == 0 {
		names = keysOf(values)
	}
	for _, name := range names {
		if picked[name], err = pick(values, name); err != nil {
			return SecretMaterial{}, err
		}
	}
	document, err := json.Marshal(picked)
	return SecretMaterial{value: document}, err
}

func keysOf(values map[string]any) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	return names
}

// pick returns one value. A number or a yes would not be the text that was written: sops
// turns 1.50 into 1.5.
func pick(values map[string]any, name string) (string, error) {
	value, held := values[name]
	if !held {
		return "", fmt.Errorf("the secret file has no key %q", name)
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("the value of %q in the secret file is not text; put it in quotes", name)
	}
	if strings.Contains(text, notText) || strings.ContainsRune(text, 0) {
		return "", fmt.Errorf("the value of %q in the secret file is not text; encode it, for example in base64", name)
	}
	return text, nil
}

var dotenvFile = regexp.MustCompile(`(?m)^sops_mac=`)

// open decrypts a file and returns its entries. Those of a Kubernetes Secret are the
// ones under stringData, so a manifest works as it is.
func (f *SopsFiles) open(ctx context.Context, content []byte) (map[string]any, error) {
	format := "yaml" // which JSON is, too
	if dotenvFile.Match(content) {
		format = "dotenv"
	}
	ctx, cancel := context.WithTimeout(ctx, sopsLimit)
	defer cancel()
	command := exec.CommandContext(ctx, f.Command, "decrypt",
		"--input-type", format, "--output-type", "json", "/dev/stdin")
	// It gets this node's key and nothing else: no other keys, no home, no programs, and
	// no network. A file can name a key service anywhere for sops to ask.
	command.Env = []string{"SOPS_AGE_KEY_FILE=" + f.KeyFile}
	command.Dir = "/"
	command.Stdin = bytes.NewReader(content)
	command.SysProcAttr = withoutNetwork()
	output, err := command.Output()
	if err != nil {
		return nil, f.refusal(err)
	}
	var values map[string]any
	decoder := json.NewDecoder(bytes.NewReader(output))
	if err := decoder.Decode(&values); err != nil {
		return nil, errors.New("the secret file is not a list of keys and values")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("the secret file holds more than one document")
	}
	if manifest, ok := values["stringData"].(map[string]any); ok {
		values = manifest
	}
	return values, nil
}

func (f *SopsFiles) refusal(err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("run sops: %w", err)
	}
	switch exit.ExitCode() {
	case sopsNoKey:
		return fmt.Errorf("the secret file is not encrypted for this node; its public key is in %s", f.KeyFile)
	case sopsAltered:
		return errors.New("the secret file was changed after it was encrypted")
	}
	return fmt.Errorf("sops cannot open the secret file: %s", exit)
}

// EnsureAgeKey makes the key that secret files are encrypted for, unless there is one.
// It is safe against a quantum computer, which could open a file that is copied today.
// It reports whether it made one.
func EnsureAgeKey(path string) (bool, error) {
	if !filepath.IsAbs(path) {
		return false, errors.New("the path of the age key must be absolute")
	}
	if _, err := os.Stat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		return false, fmt.Errorf("make an age key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, fmt.Errorf("create directory for the age key: %w", err)
	}
	document := fmt.Sprintf("# created: %s\n# public key: %s\n%s\n",
		time.Now().UTC().Format(time.RFC3339), identity.Recipient(), identity)
	if err := fsutil.WriteFileExclusive(path, []byte(document), 0o600); err != nil {
		return false, fmt.Errorf("write the age key: %w", err)
	}
	return true, nil
}
