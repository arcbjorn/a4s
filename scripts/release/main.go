// Command release makes the files that say what a release of a4s is.
//
//	release manifest --version v0.3.0 --commit C --date D --dist dist > dist/release.json
//	release sign --key FILE --key-id release-1 dist/release.json      > signature
//	release seal --signatures FILE dist/release.json                  > dist/release.dsse
//	release notes --version v0.3.0 CHANGELOG.md
//	release parts --add-on kube --into DIR                            for a test on a machine
//
// It is not part of a4s: only whoever makes a release needs it. docs/releasing.md says how
// these fit together.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/arcbjorn/a4s/release"
	"github.com/arcbjorn/a4s/update"
)

const downloads = "https://github.com/arcbjorn/a4s/releases/download"

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("manifest, sign, seal, notes or parts")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	version := flags.String("version", "", "the version, such as v0.3.0")
	commit := flags.String("commit", "", "the commit it is built from")
	date := flags.String("date", "", "the time of that commit")
	from := flags.String("from", "", "the oldest version that may be updated to it directly")
	security := flags.Bool("security", false, "it closes a known hole")
	dist := flags.String("dist", "dist", "the directory with the built files")
	parts := flags.String("parts", "release/parts.json", "what other projects make")
	keyFile := flags.String("key", "", "the private key to sign with")
	keyID := flags.String("key-id", "", "its name")
	signatures := flags.String("signatures", "", "a file with the signatures, such as a tag message")
	into := flags.String("into", "", "directory to put the parts of others into")
	addOn := flags.String("add-on", "", "the parts of an add-on in the place of those that every host has")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "manifest":
		raw, err := manifest(*version, *commit, *date, *from, *security, *dist, *parts)
		if err != nil {
			return err
		}
		_, err = out.Write(raw)
		return err
	case "sign":
		return sign(flags.Arg(0), *keyFile, *keyID, out)
	case "seal":
		return seal(flags.Arg(0), *signatures, out)
	case "notes":
		return notes(flags.Arg(0), *version, out)
	case "parts":
		return others(*parts, *addOn, *into)
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// others gets the parts of other projects as they are pinned here, without a release.
func others(partsFile, addOn, into string) error {
	if into == "" {
		return errors.New("into is required")
	}
	raw, err := os.ReadFile(partsFile)
	if err != nil {
		return err
	}
	var manifest release.Manifest
	if err := json.Unmarshal(raw, &manifest.Parts); err != nil {
		return err
	}
	place, err := update.NewSource("")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(into, 0o755); err != nil {
		return err
	}
	return place.FetchAll(context.Background(), manifest, addOn, into)
}

// built are the files that build-release.sh makes, such as a4s-0.3.0-linux-amd64.
var built = regexp.MustCompile(`^(a4s|a4s-convert|a4s-kube)-(\d.*)-(linux|darwin)-(amd64|arm64)$`)

// manifest says the same for the same files, wherever it is made: everything in it is
// taken from the arguments, the files and the repository, in a fixed order.
func manifest(version, commit, date, from string, security bool, dist, partsFile string) ([]byte, error) {
	made := release.Manifest{
		APIVersion: release.APIVersion, Version: version, Commit: commit, Date: date, From: from, Security: security,
		Notes: "https://github.com/arcbjorn/a4s/releases/tag/" + version,
	}
	raw, err := os.ReadFile(partsFile)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &made.Parts); err != nil {
		return nil, fmt.Errorf("read %s: %w", partsFile, err)
	}
	entries, err := os.ReadDir(dist)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		match := built.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		if "v"+match[2] != version {
			return nil, fmt.Errorf("%s does not belong to %s", entry.Name(), version)
		}
		content, err := os.ReadFile(filepath.Join(dist, entry.Name()))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(content)
		part := release.Part{
			Name: match[1], Version: version, OS: match[3], Arch: match[4],
			URL: downloads + "/" + version + "/" + entry.Name(), SHA256: hex.EncodeToString(sum[:]), Size: int64(len(content)),
		}
		if part.OS == "linux" && part.Name != "a4s-convert" {
			part.Files = map[string]string{".": "bin/" + part.Name}
		}
		if part.Name == "a4s-kube" {
			part.AddOn = "kube"
		}
		made.Parts = append(made.Parts, part)
	}
	slices.SortFunc(made.Parts, func(a, b release.Part) int {
		return strings.Compare(a.Name+"/"+a.OS+"/"+a.Arch, b.Name+"/"+b.OS+"/"+b.Arch)
	})
	encoded, err := json.MarshalIndent(made, "", "  ")
	if err != nil {
		return nil, err
	}
	encoded = append(encoded, '\n')
	if _, err := release.ParseManifest(encoded); err != nil {
		return nil, err
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if !slices.ContainsFunc(made.For("linux", arch), func(part release.Part) bool { return part.Name == "a4s" }) {
			return nil, fmt.Errorf("there is no a4s for linux/%s in %s", arch, dist)
		}
	}
	return encoded, nil
}

func sign(manifestFile, keyFile, keyID string, out io.Writer) error {
	content, err := os.ReadFile(manifestFile)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(keyFile)
	if err != nil {
		return err
	}
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(string(raw)), "="))
	if err != nil || len(decoded) != ed25519.PrivateKeySize {
		return errors.New("the key is not a private key of a4s keygen")
	}
	key := ed25519.PrivateKey(decoded)
	keys, err := release.BuiltInKeys()
	if err != nil {
		return err
	}
	// A signature that no running a4s would take is worse than none.
	if public, known := keys[keyID]; !known || !bytes.Equal(public, key.Public().(ed25519.PublicKey)) {
		return fmt.Errorf("the key is not the one in release/keys/%s.pub", keyID)
	}
	signature, err := release.Sign(content, keyID, key)
	if err != nil {
		return err
	}
	_, err = io.WriteString(out, release.FormatSignatures([]release.Signature{signature}))
	return err
}

func seal(manifestFile, signaturesFile string, out io.Writer) error {
	content, err := os.ReadFile(manifestFile)
	if err != nil {
		return err
	}
	text, err := os.ReadFile(signaturesFile)
	if err != nil {
		return err
	}
	signatures, err := release.ParseSignatures(string(text))
	if err != nil {
		return err
	}
	keys, err := release.BuiltInKeys()
	if err != nil {
		return err
	}
	sealed, err := release.Seal(content, signatures, keys)
	if err != nil {
		return fmt.Errorf("%w. If the names are right, what was built here is not what was signed", err)
	}
	_, err = out.Write(sealed)
	return err
}

// notes prints what the changelog says about one version. A preview has the notes of the
// version that it comes before.
func notes(changelog, version string, out io.Writer) error {
	version, _, _ = strings.Cut(version, "-")
	raw, err := os.ReadFile(changelog)
	if err != nil {
		return err
	}
	var section []string
	inside := false
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "## ") {
			if inside {
				break
			}
			inside = strings.HasPrefix(line, "## "+version+" ") || line == "## "+version
			continue
		}
		if inside {
			section = append(section, line)
		}
	}
	text := strings.TrimSpace(strings.Join(section, "\n"))
	if text == "" {
		return fmt.Errorf("%s says nothing about %s", changelog, version)
	}
	_, err = fmt.Fprintln(out, text)
	return err
}
