package source

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSyncTellsWhichCommitChangedWhat(t *testing.T) {
	withFile := strings.Replace(goalJSON("web", 1), `"replicas": 1,`, `"replicas": 1, "configs": [{"name": "page", "from": "web/page.txt"}],`, 1)
	withFile = strings.Replace(withFile, `"port": 8080,`, `"port": 8080, "containers": [{"name": "web", "image": "`+testImage+`", "requests": {"cpu_millis": 100, "memory_mb": 128}, "mounts": [{"config": "page", "path": "/page.txt"}]}],`, 1)
	withFile = strings.Replace(withFile, `"image": "`+testImage+`",
	    "replicas"`, `"replicas"`, 1)
	git, dir := upstream(t, map[string]string{"goals/web.json": withFile, "goals/web/page.txt": "one", "goals/old.json": goalJSON("old", 1), "README.md": "x"})
	commitFiles(t, git, dir, map[string]string{"README.md": "nothing for a goal"}, "docs: a word")
	commitFiles(t, git, dir, map[string]string{"goals/web/page.txt": "two"}, "feat: another page\x1f with a mark")
	commitFiles(t, git, dir, map[string]string{"goals/web/page.txt": "three"}, "feat(web): \"quotes\" and ümlauts")
	if _, err := git.Run(t.Context(), dir, "rm", "--quiet", "goals/old.json"); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, git, dir, map[string]string{"goals/new.json": goalJSON("new", 1)}, "feat: new instead of old")

	repository := newRepository(t, git, dir, &recordingSubmitter{})
	first, err := repository.Sync(t.Context())
	if err != nil || len(first.Rejected) > 0 {
		t.Fatal(err, first.Rejected)
	}
	// A new mirror starts with one commit. The next one brings what was before it.
	commitFiles(t, git, dir, map[string]string{"goals/web/page.txt": "four"}, "fix(web): the page")
	result, err := repository.Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, commit := range result.Commits {
		said = append(said, commit.Subject+" ["+strings.Join(commit.Goals, " ")+"]")
		if len(commit.ID) != 40 || commit.Author == "" || time.Since(commit.At) > time.Hour {
			t.Errorf("%+v", commit)
		}
	}
	if len(said) != 0 {
		t.Fatalf("nobody knows what the first commit of a new mirror changed: %q", said)
	}
	if again, err := repository.Sync(t.Context()); err != nil || again.Changed || again.Commits != nil {
		t.Errorf("without a change: %v %+v", err, again)
	}

	// The same with all of the history there.
	if _, err := git.Run(t.Context(), repository.Source.Dir, "fetch", "--quiet", "--unshallow", dir, "main"); err != nil && !strings.Contains(err.Error(), "complete") {
		t.Fatal(err)
	}
	all, err := repository.commits(t.Context(), result.Commit, map[string][]string{"goals/web.json": {"web"}, "goals/web/page.txt": {"web"}, "goals/new.json": {"new"}})
	if err != nil {
		t.Fatal(err)
	}
	said = nil
	for _, commit := range all {
		said = append(said, commit.Subject+" ["+strings.Join(commit.Goals, " ")+"]")
	}
	want := []string{
		"fix(web): the page [web]", "feat: new instead of old [new old]", `feat(web): "quotes" and ümlauts [web]`, "initial [old web]",
	}
	if !slices.Equal(said, want) {
		t.Errorf("got  %q\nwant %q", said, want)
	}
}

func TestAddressOfARemote(t *testing.T) {
	for remote, want := range map[string]string{
		"git@example.com:team/servers.git":                 "example.com/team/servers",
		"ssh://git@example.com:22/team/servers.git":        "example.com:22/team/servers",
		"https://somebody:TOKEN@example.com/team/servers/": "example.com/team/servers",
		"https://example.com/team/servers.git":             "example.com/team/servers",
		"https://to:k@en@example.com/servers":              "example.com/servers",
		"/srv/git/servers.git":                             "/srv/git/servers",
		"file:///srv/git/servers":                          "/srv/git/servers",
		"./servers:odd":                                    "./servers:odd",
		"https://example.com/team/servers.git?token=TOKEN": "example.com/team/servers",
		"https://example.com/team/servers.git#TOKEN":       "example.com/team/servers",
	} {
		if got := Address(remote); got != want {
			t.Errorf("%s: %s, not %s", remote, got, want)
		}
	}
}

func TestCommitsWithOddNamesAndMerges(t *testing.T) {
	git, dir := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1), "goals/README.md": "x"})
	run := func(args ...string) {
		t.Helper()
		if _, err := git.Run(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	commitFiles(t, git, dir, map[string]string{`goals/a "b" ü.txt`: "one"}, "odd name")
	commitFiles(t, git, dir, map[string]string{"goals/README.md": "y"}, "docs only")
	run("checkout", "--quiet", "-b", "side")
	commitFiles(t, git, dir, map[string]string{"goals/web.json": goalJSON("web", 2)}, "on the side")
	run("checkout", "--quiet", "main")
	commitFiles(t, git, dir, map[string]string{"goals/other.json": goalJSON("other", 1)}, "on main")
	run("-c", "user.name=t", "-c", "user.email=t@example.com", "merge", "--quiet", "--no-ff", "-m", "merge the side", "side")

	repository := newRepository(t, git, dir, &recordingSubmitter{})
	repository.Source.Dir = filepath.Join(dir, ".git")
	commits, err := repository.commits(t.Context(), "main", map[string][]string{"goals/web.json": {"web"}, "goals/other.json": {"other"}, `goals/a "b" ü.txt`: {"web"}})
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, commit := range commits {
		said[commit.Subject] = strings.Join(commit.Goals, " ")
	}
	want := map[string]string{"merge the side": "web", "on main": "other", "on the side": "web", "odd name": "web", "initial": "web"}
	if !maps.Equal(said, want) {
		t.Errorf("got %v, want %v", said, want)
	}
}
