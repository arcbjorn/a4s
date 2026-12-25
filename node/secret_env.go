package node

import (
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/arcbjorn/a4s/control"
)

// StartWithSecrets is the a4s command that a container starts with when its process
// gets secrets as environment variables.
//
// containerd keeps the environment a container is created with on disk, for as long as
// the container exists. So the values are not in there. They lie in memory next to those
// that are mounted as files, and the process gets them at the last moment: the node's
// own program sets them and then becomes the process that was asked for, with the same
// user, limits, and restrictions.
//
// Every process in the container can read them afterwards, like any environment. A file
// is the better place for a secret where the application can read one.
const StartWithSecrets = "start-with-secrets"

// starterPath is where a container finds the node's program.
const starterPath = control.NodeDir + "/start"

// FindStarter returns the path of the running program, if it can run in a container: one
// that needs libraries of the host cannot.
func FindStarter() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	program, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer program.Close()
	if slices.ContainsFunc(program.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_INTERP }) {
		return "", errors.New("a4s was built with shared libraries; build it with CGO_ENABLED=0")
	}
	return path, nil
}

// starterArgs is what a container starts with instead of its own process. It says which
// secrets there are, because an image that runs as root can put more files beside them.
func starterArgs(spec ContainerSpec, process []string) []string {
	var names []string
	for _, mount := range spec.SecretMounts {
		if name, found := strings.CutPrefix(mount.Destination, secretEnvDir+"/"); found {
			names = append(names, name)
		}
	}
	return append([]string{starterPath, StartWithSecrets, strings.Join(names, ",")}, process...)
}

// StartProcess becomes a program, with secrets of this container in its environment. The
// first of args lists the secrets, and the program follows. It returns only if that fails.
func StartProcess(args []string) error {
	return startProcess(secretEnvDir, args, syscall.Exec)
}

func startProcess(dir string, args []string, become func(string, []string, []string) error) error {
	if len(args) < 2 {
		return errors.New("no program to start")
	}
	environment, err := secretEnvironment(dir, strings.Split(args[0], ","), os.Environ())
	if err != nil {
		return err
	}
	args = args[1:]
	program, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	if err := become(program, args, environment); err != nil {
		return fmt.Errorf("start %s: %w", program, err)
	}
	return nil
}

// secretEnvironment adds the named secrets in a directory to an environment. One takes the
// place of a variable that the image sets, since most programs only see the first of two.
func secretEnvironment(dir string, names, environment []string) ([]string, error) {
	secrets := make(map[string]string)
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("read secrets: %w", err)
		}
		// Without the decoder's words: they can quote a value.
		if err := json.Unmarshal(raw, &secrets); err != nil {
			return nil, fmt.Errorf("secret %q is not a list of env variables", name)
		}
	}
	environment = slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		_, replaced := secrets[name]
		return replaced
	})
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		environment = append(environment, name+"="+secrets[name])
	}
	return environment, nil
}
