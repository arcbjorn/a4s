package control

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
)

// Inlined returns the goal with everything in it that names a file beside the goal: the
// text of a config, and the version of an encrypted secret file.
//
// Whoever reads a goal document does this, a git source or the command line, because only
// they know what lies beside it. The server and history never see such a name. They hold the
// goal as it was meant at that moment, so a file that changes is a goal that changes, and
// an old goal can be submitted again without the file that it once named.
//
// The names are relative to the document and cannot lead out of its directory.
func (g Goal) Inlined(read func(name string) ([]byte, error)) (Goal, error) {
	if !g.namesFiles() {
		return g, nil
	}
	g = g.Clone()
	text := func(what, name string, content *string) error {
		if name == "" {
			return nil
		}
		if *content != "" {
			return fmt.Errorf("%s has content and names the file %q as well", what, name)
		}
		if isEncrypted(name) {
			return fmt.Errorf("%s names the encrypted file %q; name it in secrets", what, name)
		}
		raw, err := readBeside(read, what, name)
		if err != nil {
			return err
		}
		if strings.ToValidUTF8(string(raw), "") != string(raw) {
			return fmt.Errorf("%s: the file %q is not text", what, name)
		}
		*content = string(raw)
		return nil
	}
	version := func(what, name string, version *string) error {
		if name == "" {
			return nil
		}
		if *version != "" {
			return fmt.Errorf("%s has a version and names the file %q as well", what, name)
		}
		// What is not encrypted must not become a secret, and the git source takes
		// these files along by their name.
		if !isEncrypted(name) {
			return fmt.Errorf("%s: the name of an encrypted file has .enc. in it, like web.enc.yaml, and %q has not", what, name)
		}
		raw, err := readBeside(read, what, name)
		if err != nil {
			return err
		}
		*version = SecretFileVersion(raw)
		return nil
	}
	for i := range g.Workload.Configs {
		config := &g.Workload.Configs[i]
		if err := text(fmt.Sprintf("config %q", config.Name), config.From, &config.Content); err != nil {
			return Goal{}, err
		}
		config.From = ""
	}
	for i := range g.Workload.Files {
		file := &g.Workload.Files[i]
		if err := text(fmt.Sprintf("file %q", file.Path), file.From, &file.Content); err != nil {
			return Goal{}, err
		}
		file.From = ""
	}
	for i := range g.Workload.Secrets {
		secret := &g.Workload.Secrets[i]
		if err := version(fmt.Sprintf("secret %q", secret.Name), secret.From, &secret.Version); err != nil {
			return Goal{}, err
		}
		secret.From = ""
	}
	if g.Route != nil && g.Route.Login != nil {
		login := g.Route.Login
		if err := version("the login of the route", login.From, &login.Version); err != nil {
			return Goal{}, err
		}
		login.From = ""
	}
	return g, nil
}

// namesFiles reports whether something in the goal is still the name of a file.
func (g Goal) namesFiles() bool {
	for _, config := range g.Workload.Configs {
		if config.From != "" {
			return true
		}
	}
	for _, file := range g.Workload.Files {
		if file.From != "" {
			return true
		}
	}
	for _, secret := range g.Workload.Secrets {
		if secret.From != "" {
			return true
		}
	}
	return g.Route != nil && g.Route.Login != nil && g.Route.Login.From != ""
}

func readBeside(read func(string) ([]byte, error), what, name string) ([]byte, error) {
	if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00\n") {
		return nil, fmt.Errorf("%s: %q must be the plain name of a file beside the goal or in a directory below it", what, name)
	}
	raw, err := read(name)
	if err != nil {
		return nil, fmt.Errorf("%s: read %q: %w", what, name, err)
	}
	return raw, nil
}

// isEncrypted goes by the name that such files have by custom.
func isEncrypted(name string) bool { return strings.Contains(path.Base(name), ".enc.") }
