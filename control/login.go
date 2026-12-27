package control

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// RouteLogin protects a route with a user name and a password (HTTP Basic, RFC 7617). The
// password must have 12 to 72 characters.
type RouteLogin struct {
	// Required. Name that clients log in with: letters, digits and any of `. _ @ -`, at most
	// 64 characters.
	User string `json:"user"`
	// Required. Identifier of the secret that holds the password. For a secret from `a4s
	// seal`, the name that it was sealed under.
	Secret string `json:"secret"`
	// Pinned version: `sha256:` and the digest of the encrypted file, or the version given to
	// `a4s seal`. The node that serves the route must be able to decrypt it. Required unless
	// From is set.
	Version string `json:"version"`
	// Encrypted file beside the goal document, as a path relative to the document. Replaces
	// Version. The file name must contain `.enc.`, as in `web.enc.yaml`.
	From string `json:"from,omitempty"`
	// Entry of the encrypted file that holds the password. Required for an encrypted file,
	// rejected for a secret from `a4s seal`.
	Key string `json:"key,omitempty"`
	// Paths that need no login, at most 16. A `*` at the end matches everything that starts
	// with the path. The start of the route always needs it.
	Except []string `json:"except,omitempty"`
}

// loginUserPattern leaves out the colon, which ends the name in a request, and what a
// gateway reads as more than a character.
var loginUserPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)

// Ref is the reference that a node opens the password by.
func (l RouteLogin) Ref() SecretRef {
	return SecretRef{Name: l.Secret, Version: l.Version, Key: l.Key}
}

// LoginFingerprint identifies who a gateway lets in. It is empty for everybody.
func LoginFingerprint(login *RouteLogin) string {
	if login == nil {
		return ""
	}
	// Strings always marshal.
	raw, _ := json.Marshal(login)
	return digestOf(string(raw))
}

func (l RouteLogin) validate(port int, below string) error {
	if err := l.validateExcept(below); err != nil {
		return err
	}
	if !loginUserPattern.MatchString(l.User) {
		return fmt.Errorf("route login user %q must be letters, digits, and any of . _ @ -", l.User)
	}
	if err := validateSecretRef(l.Ref()); err != nil {
		return fmt.Errorf("route login: %w", err)
	}
	if port == plainPort {
		return fmt.Errorf("route login needs HTTPS, and port %d has none", plainPort)
	}
	return nil
}

// SecretFiles lists the encrypted files a goal needs, each one once.
func (g Goal) SecretFiles() []string {
	refs := g.Workload.Secrets
	if g.Route != nil && g.Route.Login != nil {
		refs = append(refs[:len(refs):len(refs)], g.Route.Login.Ref())
	}
	return secretFiles(refs)
}

// SecretFile is the version of the encrypted file that a node needs for an action, if it
// needs one.
func (a Action) SecretFile() string {
	ref := a.Secret
	if a.Route != nil && a.Route.Login != nil {
		login := a.Route.Login.Ref()
		ref = &login
	}
	if ref == nil || !IsSecretFile(ref.Version) {
		return ""
	}
	return ref.Version
}
