package control

import (
	"errors"
	"strings"
	"testing"
)

func besideFiles(files map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		content, ok := files[name]
		if !ok {
			return nil, errors.New("no such file")
		}
		return []byte(content), nil
	}
}

func TestFilesBesideAGoalAreTakenIn(t *testing.T) {
	files := besideFiles(map[string]string{"rules/web.yaml": "groups: []\n", "web.enc.yaml": "sealed", "login.enc.yaml": "sealed too"})
	goal := Goal{ID: "web", Workload: WorkloadSpec{
		Name:       "web",
		LaunchSpec: LaunchSpec{Files: []ConfigFile{{Path: "/etc/a", From: "rules/web.yaml"}, {Path: "/etc/b", Content: "own"}}},
		Secrets:    []SecretRef{{Name: "web", From: "web.enc.yaml"}, {Name: "old", Version: "v1"}},
		ContainerGroup: ContainerGroup{
			Configs: []Config{{Name: "rules", From: "rules/web.yaml"}, {Name: "own", Content: "own"}},
		},
	}, Route: &RouteSpec{Host: "example.com", Login: &RouteLogin{User: "ops", Secret: "login", From: "login.enc.yaml"}}}
	got, err := goal.Inlined(files)
	if err != nil {
		t.Fatal(err)
	}
	if got.namesFiles() {
		t.Error("a name of a file is left")
	}
	w := got.Workload
	if w.Files[0].Content != "groups: []\n" || w.Files[1].Content != "own" || w.Configs[0].Content != "groups: []\n" || w.Configs[1].Content != "own" {
		t.Errorf("files %+v, configs %+v", w.Files, w.Configs)
	}
	if w.Secrets[0].Version != SecretFileVersion([]byte("sealed")) || w.Secrets[1].Version != "v1" ||
		got.Route.Login.Version != SecretFileVersion([]byte("sealed too")) {
		t.Errorf("secrets %+v, login %+v", w.Secrets, got.Route.Login)
	}
	if goal.Workload.Configs[0].From == "" || goal.Workload.Secrets[0].Version != "" || goal.Route.Login.Version != "" {
		t.Error("the document itself was changed")
	}
}

// Whatever a goal names stays in its directory, a secret stays encrypted, and nobody has
// to guess which of two answers counts.
func TestFilesBesideAGoalAreRefused(t *testing.T) {
	files := besideFiles(map[string]string{"a.yaml": "text", "a.enc.yaml": "sealed", "raw": "\xff\xfe", "../a.yaml": "x", "/etc/passwd": "x", "a.json": "x"})
	config := func(name, content string) Goal {
		return Goal{Workload: WorkloadSpec{ContainerGroup: ContainerGroup{Configs: []Config{{Name: "c", From: name, Content: content}}}}}
	}
	secret := func(name, version string) Goal {
		return Goal{Workload: WorkloadSpec{Secrets: []SecretRef{{Name: "s", From: name, Version: version}}}}
	}
	for name, c := range map[string]struct {
		goal Goal
		says string
	}{
		"outside":              {config("../a.yaml", ""), "beside the goal"},
		"absolute":             {config("/etc/passwd", ""), "beside the goal"},
		"another commit":       {config("HEAD:a.yaml", ""), "beside the goal"},
		"the directory":        {config(".", ""), "beside the goal"},
		"missing":              {config("b.yaml", ""), "no such file"},
		"not text":             {config("raw", ""), "not text"},
		"both":                 {config("a.yaml", "mine"), "as well"},
		"a secret as a config": {config("a.enc.yaml", ""), "encrypted"},
		"a secret in plain":    {secret("a.yaml", ""), ".enc."},
		"a secret with both":   {secret("a.enc.yaml", "v1"), "as well"},
		"a secret outside":     {secret("../a.enc.yaml", ""), "beside the goal"},
		"a missing secret":     {secret("b.enc.yaml", ""), "no such file"},
	} {
		if _, err := c.goal.Inlined(files); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The server cannot read such a file, and must not take the goal for one without it.
func TestAGoalThatNamesAFileIsNotAccepted(t *testing.T) {
	for name, change := range map[string]func(*Goal){
		"file":   func(g *Goal) { g.Workload.Files = []ConfigFile{{Path: "/etc/a", From: "a"}} },
		"secret": func(g *Goal) { g.Workload.Secrets = []SecretRef{{Name: "s", MountPath: "/run/s", From: "a.enc.yaml"}} },
		"config": func(g *Goal) { g.Workload.Configs = []Config{{Name: "a", From: "a"}} },
		"login":  func(g *Goal) { g.Route.Login = &RouteLogin{User: "a", Secret: "s", From: "a.enc.yaml"} },
	} {
		scenario := validScenario()
		if scenario.Goal.Route == nil {
			t.Fatal("the scenario has no route")
		}
		change(&scenario.Goal)
		if err := scenario.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "names a file beside it") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
