package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arcbjorn/a4s/source"
)

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"

func run(t *testing.T, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, diagnostics bytes.Buffer
	c := &cli{stdin: strings.NewReader(stdin), stdout: &out, stderr: &diagnostics}
	err = c.convert(args)
	return out.String(), diagnostics.String(), err
}

const examples = "../../examples/kubernetes"

// The example is what the documentation shows, so it has to come out as it is written there.
func TestExample(t *testing.T) {
	out := t.TempDir()
	_, said, err := run(t, "", "--to", "goals", "--file", filepath.Join(examples, "shop.yaml"), "--out", out,
		"--secret", "shop-login=sha256:"+strings.Repeat("1", 64), "--route-node", "main")
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	want, err := os.ReadDir(filepath.Join(examples, "goals"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadDir(out)
	if len(got) != len(want) {
		t.Errorf("%d goals, and %d are expected", len(got), len(want))
	}
	for _, entry := range want {
		expected, err := os.ReadFile(filepath.Join(examples, "goals", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		made, err := os.ReadFile(filepath.Join(out, entry.Name()))
		if err != nil {
			t.Error(err)
			continue
		}
		if !bytes.Equal(expected, made) {
			t.Errorf("%s is another one now; look at it, and then: go run ./cmd/a4s-convert --to goals ... --replace\n%s", entry.Name(), made)
		}
		if _, err := source.DecodeGoal(made); err != nil {
			t.Errorf("a server does not read %s: %v", entry.Name(), err)
		}
	}

	// And back, without any change.
	manifests, said, err := run(t, "", "--to", "kubernetes", "--file", out)
	if err != nil || said != "" {
		t.Fatalf("the way back: %v\n%s", err, said)
	}
	for _, part := range []string{"team: checkout", "emptyDir:", "nodePort", "Secret"} {
		if strings.Contains(manifests, part) != (part == "team: checkout" || part == "emptyDir:") {
			t.Errorf("%q in the objects is not as it should be", part)
		}
	}
}

const small = `{apiVersion: apps/v1, kind: Deployment, metadata: {name: web}, spec: {selector: {matchLabels: {a: b}}, template: {metadata: {labels: {a: b}}, spec: {
  containers: [{name: web, image: "example.com/web@sha256:` + zeros + `", securityContext: {runAsUser: 1, runAsGroup: 1}, resources: {limits: {cpu: 1, memory: 1Mi}}}]}}}}`

func TestStdinAndStdout(t *testing.T) {
	goal, said, err := run(t, small, "--to", "goals", "--file", "-")
	if err != nil || said != "" {
		t.Fatalf("%v\n%s", err, said)
	}
	if strings.Contains(goal, `"image": ""`) || strings.Contains(goal, `"port": 0`) {
		t.Errorf("there are empty fields in it:\n%s", goal)
	}
	objects, said, err := run(t, goal, "--to", "kubernetes", "--file", "-")
	if err != nil || said != "" || !strings.HasPrefix(objects, "apiVersion: apps/v1\nkind: Deployment\n") {
		t.Fatalf("%v\n%s\n%s", err, said, objects)
	}
}

func TestNothingIsWrittenWithAnError(t *testing.T) {
	out := filepath.Join(t.TempDir(), "goals")
	_, said, err := run(t, strings.Replace(small, "spec: {\n", "spec: {hostNetwork: true,\n", 1), "--to", "goals", "--file", "-", "--out", out)
	if err == nil || !strings.Contains(said, "Deployment default/web spec.template.spec.hostNetwork") {
		t.Errorf("%v\n%s", err, said)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("something was written")
	}
	_, said, err = run(t, strings.Replace(small, "spec: {\n", "spec: {hostNetwork: true,\n", 1), "--to", "goals", "--file", "-", "--json")
	var findings []map[string]string
	if err == nil || json.Unmarshal([]byte(said), &findings) != nil || len(findings) != 1 || findings[0]["level"] != "error" || findings[0]["path"] != "spec.template.spec.hostNetwork" {
		t.Errorf("%v\n%s", err, said)
	}
}

func TestStrict(t *testing.T) {
	warned := strings.Replace(small, "spec: {\n", "spec: {priorityClassName: high,\n", 1)
	if _, said, err := run(t, warned, "--to", "goals", "--file", "-"); err != nil || !strings.HasPrefix(said, "warning: ") {
		t.Errorf("a warning is an error, or nobody hears of it: %v\n%s", err, said)
	}
	if out, _, err := run(t, warned, "--to", "goals", "--file", "-", "--strict"); err == nil || out != "" {
		t.Errorf("a warning passes with --strict: %q", out)
	}
}

// A file may be what somebody has changed by hand.
func TestNoFileIsWrittenOver(t *testing.T) {
	out := t.TempDir()
	file := filepath.Join(out, "web.json")
	for range 2 {
		// Writing the same again is no change.
		if _, _, err := run(t, small, "--to", "goals", "--file", "-", "--out", out); err != nil {
			t.Fatal(err)
		}
	}
	made, _ := os.ReadFile(file)
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run(t, small, "--to", "goals", "--file", "-", "--out", out); err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Errorf("the file is gone: %v", err)
	}
	if now, _ := os.ReadFile(file); string(now) != "{}" {
		t.Error("the file is another one")
	}
	if _, _, err := run(t, small, "--to", "goals", "--file", "-", "--out", out, "--replace"); err != nil {
		t.Error(err)
	}
	if now, _ := os.ReadFile(file); !bytes.Equal(now, made) {
		t.Error("the file is not the new one")
	}
}

func TestDirectory(t *testing.T) {
	in := t.TempDir()
	for name, text := range map[string]string{
		"web.yaml": small, "again.yml": strings.ReplaceAll(small, "name: web", "name: again"),
		"kustomization.yaml": "resources: [web.yaml]", "README.md": "no object",
	} {
		if err := os.WriteFile(filepath.Join(in, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := run(t, "", "--to", "goals", "--file", in); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Errorf("two goals went to stdout: %v", err)
	}
	listed, said, err := run(t, "", "--to", "goals", "--file", in, "--out", filepath.Join(in, "goals"))
	if err != nil || strings.Count(listed, "\n") != 2 {
		t.Errorf("%v\n%s\n%s", err, said, listed)
	}
	if err := os.WriteFile(filepath.Join(in, "broken.yaml"), []byte("a: b: c"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run(t, "", "--to", "goals", "--file", in); err == nil || !strings.Contains(err.Error(), "broken.yaml") {
		t.Errorf("nobody hears which file is broken: %v", err)
	}
}

// A config or a secret that is in a file beside the goal stays there.
func TestFilesBesideAGoal(t *testing.T) {
	directory := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(directory, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("rules.yaml", "limit: 5\n")
	write("web.enc.yaml", "TOKEN: ENC[x]\n")
	write("web.json", `{"api_version": "a4s.io/v1alpha1", "id": "web", "objective": "Serve.", "constraints": {}, "workload": {"name": "web", "replicas": 1,
		"configs": [{"name": "rules", "from": "rules.yaml"}], "secrets": [{"name": "web", "from": "web.enc.yaml", "format": "map"}],
		"containers": [{"name": "web", "image": "example.com/web@sha256:`+zeros+`", "user": {"uid": 1, "gid": 1}, "requests": {"cpu_millis": 1, "memory_mb": 1},
			"env": [{"name": "TOKEN", "secret": {"name": "web", "key": "TOKEN"}}], "mounts": [{"config": "rules", "path": "/etc/rules.yaml"}]}]}}`)
	objects, said, err := run(t, "", "--to", "kubernetes", "--file", directory)
	if err != nil || !strings.Contains(objects, "limit: 5") || strings.Contains(objects, "ENC[") {
		t.Fatalf("%v\n%s\n%s", err, said, objects)
	}
	back := func(objects string) (string, string) {
		t.Helper()
		if _, said, err = run(t, objects, "--to", "goals", "--file", "-", "--onto", directory, "--out", directory, "--replace"); err != nil {
			t.Fatalf("%v\n%s", err, said)
		}
		goal, _ := os.ReadFile(filepath.Join(directory, "web.json"))
		return string(goal), said
	}
	goal, said := back(strings.Replace(objects, "memory: 1Mi", "memory: 7Mi", 1))
	if !strings.Contains(goal, `"from": "rules.yaml"`) || !strings.Contains(goal, `"from": "web.enc.yaml"`) ||
		strings.Contains(goal, "limit: 5") || strings.Contains(goal, "sha256:"+zeros[:8]+"\"") || !strings.Contains(goal, `"memory_mb": 7`) {
		t.Errorf("the files are written out, or the change is gone:\n%s\n%s", goal, said)
	}
	goal, said = back(strings.Replace(objects, "limit: 5", "limit: 6", 1))
	if !strings.Contains(goal, `"content": "limit: 6\n"`) || strings.Contains(goal, `"from": "rules.yaml"`) || !strings.Contains(said, "was in the file rules.yaml") {
		t.Errorf("the goal names a file that says something else:\n%s\n%s", goal, said)
	}
}

func TestWrongUse(t *testing.T) {
	for want, args := range map[string][]string{
		"--to is required":          {"--file", "-"},
		"goals or kubernetes, not":  {"--file", "-", "--to", "helm"},
		"--file is required":        {"--to", "goals"},
		"unexpected argument":       {"--to", "goals", "--file", "-", "web.yaml"},
		"--scratch-size must be":    {"--to", "goals", "--file", "-", "--scratch-size", "much"},
		"NAME=VALUE":                {"--to", "goals", "--file", "-", "--secret", "login"},
		"nothing to convert":        {"--to", "goals", "--file", "-", "--skip", "Deployment"},
		"no such file or directory": {"--to", "goals", "--file", "gone.yaml"},
	} {
		if _, _, err := run(t, small, args...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v", args, err)
		}
	}
}
