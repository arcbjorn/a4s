package release

import (
	"crypto/ed25519"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// payloadType names what is signed, so that a signature over something else with the same
// key is never taken for one over a release.
const payloadType = "application/vnd.a4s.release+json"

// Envelope carries a manifest and its signatures in one file, in the form of DSSE
// (https://github.com/secure-systems-lab/dsse). One file, because two could come from two
// different releases when somebody publishes one in between.
type Envelope struct {
	PayloadType string      `json:"payloadType"`
	Payload     []byte      `json:"payload"`
	Signatures  []Signature `json:"signatures"`
}

// Signature is one signature over a manifest.
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   []byte `json:"sig"`
}

// Keys are the public keys that may sign a release, by their name.
type Keys map[string]ed25519.PublicKey

//go:embed keys/*.pub
var builtIn embed.FS

// BuiltInKeys are the keys that this build takes updates from. There is more than one so
// that one can be given up: a release signed with the other brings the next pair.
func BuiltInKeys() (Keys, error) {
	keys := make(Keys)
	entries, err := fs.ReadDir(builtIn, "keys")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		raw, err := builtIn.ReadFile(path.Join("keys", entry.Name()))
		if err != nil {
			return nil, err
		}
		// `a4s keygen` leaves the padding out.
		key, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(string(raw)), "="))
		if err != nil || len(key) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("release key %s is not an Ed25519 public key", entry.Name())
		}
		keys[strings.TrimSuffix(entry.Name(), ".pub")] = key
	}
	return keys, nil
}

// signedBytes is what a signature is made over: the pre-authentication encoding of DSSE,
// in which neither the type nor the payload can run into the other.
func signedBytes(payload []byte) []byte {
	return fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(payloadType), payloadType, len(payload), payload)
}

// Sign signs a manifest that makes sense.
func Sign(manifest []byte, keyID string, key ed25519.PrivateKey) (Signature, error) {
	if _, err := ParseManifest(manifest); err != nil {
		return Signature{}, err
	}
	if !partName.MatchString(keyID) {
		return Signature{}, fmt.Errorf("a key is called %q", keyID)
	}
	return Signature{KeyID: keyID, Sig: ed25519.Sign(key, signedBytes(manifest))}, nil
}

// Seal puts a manifest and its signatures into an envelope, if one of them is good.
func Seal(manifest []byte, signatures []Signature, keys Keys) ([]byte, error) {
	envelope := Envelope{PayloadType: payloadType, Payload: manifest, Signatures: signatures}
	if _, err := envelope.open(keys); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// Open returns the manifest in an envelope if one of these keys has signed it.
func Open(raw []byte, keys Keys) (Manifest, error) {
	if len(raw) > 2*maxManifest {
		return Manifest{}, errors.New("the release file is too large")
	}
	var envelope Envelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Manifest{}, fmt.Errorf("read the release file: %w", err)
	}
	return envelope.open(keys)
}

func (e Envelope) open(keys Keys) (Manifest, error) {
	if e.PayloadType != payloadType {
		return Manifest{}, fmt.Errorf("the release file holds %q", e.PayloadType)
	}
	for _, signature := range e.Signatures {
		key, known := keys[signature.KeyID]
		if known && len(key) == ed25519.PublicKeySize && ed25519.Verify(key, signedBytes(e.Payload), signature.Sig) {
			// Read only now: nothing of an unsigned manifest is looked at.
			return ParseManifest(e.Payload)
		}
	}
	var by []string
	for _, signature := range e.Signatures {
		by = append(by, signature.KeyID)
	}
	slices.Sort(by)
	return Manifest{}, fmt.Errorf("no key that this a4s trusts has signed the release (signatures: %q)", by)
}

const (
	blockBegin = "-----BEGIN A4S RELEASE SIGNATURE-----"
	blockEnd   = "-----END A4S RELEASE SIGNATURE-----"
)

var blockLine = regexp.MustCompile(`^([a-z][a-z0-9-]{0,39}) ([A-Za-z0-9+/=]+)$`)

// FormatSignatures writes signatures as text, for the message of a git tag. The tag then
// says what the release has to look like before anybody else has built it.
func FormatSignatures(signatures []Signature) string {
	lines := []string{blockBegin}
	for _, signature := range signatures {
		lines = append(lines, signature.KeyID+" "+base64.StdEncoding.EncodeToString(signature.Sig))
	}
	return strings.Join(append(lines, blockEnd), "\n") + "\n"
}

// ParseSignatures finds the signatures in a text that may say more, such as a tag message.
func ParseSignatures(text string) ([]Signature, error) {
	_, rest, found := strings.Cut(text, blockBegin+"\n")
	block, _, ended := strings.Cut(rest, blockEnd)
	if !found || !ended {
		return nil, errors.New("there is no release signature")
	}
	var signatures []Signature
	for _, line := range strings.Split(strings.TrimSpace(block), "\n") {
		match := blockLine.FindStringSubmatch(line)
		if match == nil {
			return nil, fmt.Errorf("the release signature has a line %q", line)
		}
		sig, err := base64.StdEncoding.DecodeString(match[2])
		if err != nil {
			return nil, fmt.Errorf("signature of %s: %w", match[1], err)
		}
		signatures = append(signatures, Signature{KeyID: match[1], Sig: sig})
	}
	return signatures, nil
}
