package control

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// RouteLogin is what a gateway asks for before it passes anything on, by HTTP Basic
// (RFC 7617). It says where the password is and never what it is.
type RouteLogin struct {
	// User is the name that a visitor has to give.
	User string `json:"user"`
	// Secret, Version and Key name the password like a SecretRef does: an entry of an
	// encrypted file, or a secret that was sealed for the node with the gateway.
	Secret string `json:"secret"`
	// Version is the version of the secret with the password.
	Version string `json:"version"`
	// From names an encrypted file beside the goal instead of the version.
	From string `json:"from,omitempty"`
	// Key is the entry of the secret, if it has several.
	Key string `json:"key,omitempty"`
	// Except lists paths that everybody may ask for, such as one that a program calls
	// with a token of its own. A * at the end stands for whatever follows.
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
