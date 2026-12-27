// Package recovery packs what a controller and its node cannot be rebuilt without into
// one encrypted file, takes it off the machine, and puts it back on another one.
//
// The event log alone is not enough. It says what should run and what was observed, and
// not who the controller is, which nodes it knows, or where the encrypted secrets are.
// All of that is in one archive, taken at one moment.
//
// The archive is encrypted for recovery keys that are kept somewhere else, and signed by
// the controller. So neither the machine it is stored on nor the one that made it can
// read it afterwards, and nobody can pass off another one for it.
package recovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"filippo.io/age"
)

// Config says what goes into an archive and where that goes.
type Config struct {
	EventLog string `json:"event_log"`
	Anchor   string `json:"anchor,omitempty"`
	// Include lists the files and directories that go along: configuration, keys,
	// encrypted secrets, and what the node remembers about its copies and volumes.
	Include []string `json:"include"`
	// ControllerState is the file in which the node on this machine remembers the latest
	// controller it has served, so that one restored here comes after that. Empty means
	// that there is no node here.
	ControllerState string `json:"controller_state,omitempty"`
	// Binaries are the programs that ran, each stored once per version beside the
	// archives. They are named in every archive by their digest.
	Binaries []string `json:"binaries,omitempty"`
	// Recipients are the age public keys an archive is encrypted for. Their private
	// halves must not be on this machine.
	Recipients []string `json:"recipients"`
	// SigningKey is the controller's key, and KeyID its name.
	SigningKey string `json:"signing_key"`
	KeyID      string `json:"key_id"`
	// Directory is where archives are written before they are sent.
	Directory string `json:"directory"`
	// Keep is how many archives stay there. Zero means DefaultKeep.
	Keep int `json:"keep,omitempty"`
	// Send lists the machines that get every archive.
	Send []Destination `json:"send,omitempty"`
	// Status is where the outcome is noted, for the server to report. Empty means
	// status.json in Directory.
	Status string `json:"status,omitempty"`
}

// DefaultKeep is how many archives stay on the machine that makes them.
const DefaultKeep = 12

// Destination is a machine that receives archives over SSH.
type Destination struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Port int    `json:"port,omitempty"`
	User string `json:"user"`
	// Identity is the SSH key for this and nothing else, and KnownHosts a file with
	// the machine's own.
	Identity   string `json:"identity"`
	KnownHosts string `json:"known_hosts"`
}

var (
	namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// hostPattern leaves no room for an option of ssh.
	hostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)
	userPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

// LoadConfig reads and checks a configuration.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read recovery configuration: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var config Config
	if err := decoder.Decode(&config); err != nil {
		return Config{}, fmt.Errorf("decode recovery configuration %s: %w", path, err)
	}
	if err := config.validate(); err != nil {
		return Config{}, fmt.Errorf("recovery configuration %s: %w", path, err)
	}
	return config, nil
}

func (c *Config) validate() error {
	for name, value := range map[string]string{
		"event_log": c.EventLog, "signing_key": c.SigningKey, "directory": c.Directory,
	} {
		if !filepath.IsAbs(value) {
			return fmt.Errorf("%s needs an absolute path", name)
		}
	}
	for _, value := range append(append([]string{}, c.Include...), c.Binaries...) {
		if !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" {
			return fmt.Errorf("%q must be an absolute and clean path", value)
		}
	}
	if c.Anchor != "" && !filepath.IsAbs(c.Anchor) || c.ControllerState != "" && !filepath.IsAbs(c.ControllerState) {
		return errors.New("anchor and controller_state need absolute paths")
	}
	if c.KeyID == "" {
		return errors.New("key_id is required")
	}
	if c.Keep < 0 {
		return errors.New("keep cannot be negative")
	}
	if c.Keep == 0 {
		c.Keep = DefaultKeep
	}
	if c.Status == "" {
		c.Status = filepath.Join(c.Directory, "status.json")
	}
	if _, err := c.recipients(); err != nil {
		return err
	}
	names := make(map[string]bool)
	for i, to := range c.Send {
		checked, err := to.Checked()
		if err != nil {
			return err
		}
		if names[to.Name] {
			return fmt.Errorf("two destinations are named %q", to.Name)
		}
		names[to.Name], c.Send[i] = true, checked
	}
	return nil
}

// Checked returns the destination with its defaults, if ssh can be given it.
func (d Destination) Checked() (Destination, error) {
	if d.Port == 0 {
		d.Port = 22
	}
	switch {
	case !namePattern.MatchString(d.Name):
		return d, fmt.Errorf("destination name %q must be lowercase letters, digits, and dashes", d.Name)
	case !hostPattern.MatchString(d.Host):
		return d, fmt.Errorf("destination %q has no usable host", d.Name)
	case !userPattern.MatchString(d.User):
		return d, fmt.Errorf("destination %q has no usable user", d.Name)
	case d.Port < 1 || d.Port > 65535:
		return d, fmt.Errorf("destination %q has port %d", d.Name, d.Port)
	case !filepath.IsAbs(d.Identity) || !filepath.IsAbs(d.KnownHosts):
		return d, fmt.Errorf("destination %q needs absolute paths for the SSH key and the known hosts", d.Name)
	}
	return d, nil
}

// parseRecipient takes both kinds of age keys. The longer ones also hold against somebody who
// keeps an archive until there are quantum computers.
func parseRecipient(line string) (age.Recipient, error) {
	if strings.HasPrefix(line, "age1pq1") {
		return age.ParseHybridRecipient(line)
	}
	//lint:ignore SA1019 the usual kind, which every version of age reads
	return age.ParseX25519Recipient(line)
}

func (c Config) recipients() ([]age.Recipient, error) {
	if len(c.Recipients) == 0 {
		return nil, errors.New("recipients is empty, and an archive is never written in plain text")
	}
	recipients := make([]age.Recipient, 0, len(c.Recipients))
	for _, line := range c.Recipients {
		recipient, err := parseRecipient(line)
		if err != nil {
			return nil, fmt.Errorf("recipient %q: %w", line, err)
		}
		recipients = append(recipients, recipient)
	}
	return recipients, nil
}

// Status is what became of the latest archives. The server reports it as metrics, so
// that a backup which stopped is noticed by somebody.
type Status struct {
	// Created is the latest archive that was written.
	Created Receipt `json:"created"`
	// Sent has the latest archive each destination confirmed. One that never
	// confirmed any is in it as well, with no time.
	Sent map[string]Receipt `json:"sent,omitempty"`
}

// Receipt names an archive and says when it was taken.
type Receipt struct {
	Name string `json:"name,omitempty"`
	// TakenAt is when what is in the archive was read, which is what its age is
	// counted from, however long the way took.
	TakenAt time.Time `json:"taken_at,omitzero"`
	SHA256  string    `json:"sha256,omitempty"`
	Bytes   int64     `json:"bytes,omitempty"`
}

// ReadStatus returns the status, which is empty before the first archive.
func ReadStatus(path string) (Status, error) {
	var status Status
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return status, nil
	}
	if err != nil {
		return status, fmt.Errorf("read recovery status: %w", err)
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return status, fmt.Errorf("decode recovery status %s: %w", path, err)
	}
	return status, nil
}
