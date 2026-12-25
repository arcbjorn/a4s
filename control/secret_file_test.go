package control

import (
	"encoding/json"
	"strings"
	"testing"
)

var secretFile = "sha256:" + strings.Repeat("ab", 32)

func fileRef(change func(*SecretRef)) SecretRef {
	ref := SecretRef{Name: "web", Version: secretFile, MountPath: "/run/db", Key: "DB_PASSWORD"}
	if change != nil {
		change(&ref)
	}
	return ref
}

func envRef(names ...string) SecretRef {
	return SecretRef{Name: "web-env", Version: secretFile, Env: names}
}

func TestReferencesToSecretFiles(t *testing.T) {
	tests := map[string]struct {
		refs []SecretRef
		env  []EnvVar
		want string
	}{
		"a key as a file":        {refs: []SecretRef{fileRef(nil)}},
		"variables":              {refs: []SecretRef{envRef("DB_PASSWORD", "API_TOKEN")}},
		"one file for both":      {refs: []SecretRef{fileRef(nil), envRef("API_TOKEN")}},
		"a sealed secret":        {refs: []SecretRef{{Name: "old", Version: "v1", MountPath: "/run/old"}}},
		"next to the plain ones": {refs: []SecretRef{envRef("API_TOKEN")}, env: []EnvVar{{Name: "MODE", Value: "a"}}},

		"nothing picked": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.Key = "" })}, want: "must name the key"},
		"a key that is a path": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.Key = "a/b" })},
			want: "must name the key"},
		"a key without a place": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.MountPath = "" })},
			want: "must be absolute"},
		"a file and variables": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.Env = []string{"A"} })},
			want: "no key and no mount path"},
		"a key of a sealed secret": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.Version = "v1" })},
			want: "must be that file's sha256 digest"},
		"variables from a sealed secret": {refs: []SecretRef{{Name: "a", Version: "v1", Env: []string{"A"}}},
			want: "must be that file's sha256 digest"},
		"half a digest": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.Version = "sha256:abcd" })},
			want: "must be that file's sha256 digest"},
		"a digest in capitals": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.Version = strings.ToUpper(secretFile) })},
			want: "must be that file's sha256 digest"},
		"a value for a name": {refs: []SecretRef{envRef("DB_PASSWORD=hunter2")}, want: "letters, digits, and underscores"},
		"the same twice":     {refs: []SecretRef{envRef("A", "B", "A")}, want: `env "A" is set twice`},
		"the same in two secrets": {refs: []SecretRef{envRef("A"), {Name: "b", Version: secretFile, Env: []string{"A"}}},
			want: `env "A" is set twice`},
		"one that is set in plain text": {refs: []SecretRef{envRef("MODE")}, env: []EnvVar{{Name: "MODE", Value: "a"}},
			want: `env "MODE" is set twice`},
		"one name for two": {refs: []SecretRef{envRef("A"), envRef("B")}, want: "referenced twice"},
		"in the place of a4s": {refs: []SecretRef{fileRef(func(r *SecretRef) { r.MountPath = "/.a4s/env/x" })},
			want: "belongs to a4s"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario := validScenario()
			scenario.Goal.Workload.Secrets, scenario.Goal.Workload.Env = test.refs, test.env
			err := scenario.NormalizeAndValidate()
			if test.want == "" && err != nil {
				t.Fatal(err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("got %v, want %q", err, test.want)
			}
		})
	}
}

// Nothing else may be put where the container looks for the secrets it starts with.
func TestPlaceOfTheNodeIsTaken(t *testing.T) {
	scenario := validScenario()
	scenario.Goal.Workload.Files = []ConfigFile{{Path: NodeDir + "/start", Content: "x"}}
	if err := scenario.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "belongs to a4s") {
		t.Fatalf("got %v", err)
	}
}

// What a copy got from a file is told from anything else it could have got from it.
func TestWhatASecretIsUsedForIsNoticed(t *testing.T) {
	refs := map[string]SecretRef{
		"key": fileRef(nil), "other key": fileRef(func(r *SecretRef) { r.Key = "OTHER" }),
		"env": envRef("A"), "more env": envRef("A", "B"),
	}
	for has, held := range refs {
		for wants, asked := range refs {
			held.Name, asked.Name = "web", "web"
			observed := map[string]string{}
			ObserveSecret(observed, held)
			allocation := &Allocation{Secrets: map[string]string{"web": held.Version}}
			allocation.mounted(secretKey("web"), observed["mounted_at"])
			if got := allocation.hasSecret(asked); got != (has == wants) {
				t.Errorf("a copy with %s has %s: %t", has, wants, got)
			}
		}
	}
}

// The kernel holds a proposal to the whole reference: the same file can hold more than
// what the goal lets this workload have.
func TestMountingMoreThanDeclaredIsDenied(t *testing.T) {
	goal := validScenario().Goal
	goal.Workload.Secrets = []SecretRef{envRef("A")}
	if !goalDeclaresSecret(goal, envRef("A")) {
		t.Error("the declared reference is denied")
	}
	for name, ref := range map[string]SecretRef{
		"another variable": envRef("A", "B"),
		"a file of it":     {Name: "web-env", Version: secretFile, MountPath: "/run/a", Key: "A"},
		"another file":     {Name: "web-env", Version: "sha256:" + strings.Repeat("cd", 32), Env: []string{"A"}},
	} {
		if goalDeclaresSecret(goal, ref) {
			t.Errorf("%s is let through", name)
		}
	}
}

// A goal, and what a gateway is given for one, is stored and compared as JSON. One that
// uses nothing new has to stay the same byte for byte, or an upgrade would break the
// history and start everything again.
func TestGoalsWithoutSecretFilesAndRulesAreUnchanged(t *testing.T) {
	for want, value := range map[string]any{
		`{"name":"db","version":"v1","mount_path":"/run/db"}`:                           SecretRef{Name: "db", Version: "v1", MountPath: "/run/db"},
		`{"host":"a.example","port":443,"exposure":"public"}`:                           RouteSpec{Host: "a.example", Port: 443, Exposure: "public"},
		`{"host":"a.example","workload":"w","port":443,"exposure":"","endpoints":null}`: RouteSnapshot{Host: "a.example", Workload: "w", Port: 443},
	} {
		raw, err := json.Marshal(value)
		if err != nil || string(raw) != want {
			t.Errorf("got  %s\nwant %s", raw, want)
		}
	}
	observed := map[string]string{}
	ObserveRoute(observed, RouteSnapshot{Host: "a.example"})
	if _, said := observed["rules"]; said {
		t.Error("a route without rules says something about rules")
	}
}
