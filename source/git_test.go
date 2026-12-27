package source

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/agentic-git/pkg/gitcmd"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/secretfile"
)

const testImage = "registry.example/web@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// recordingSubmitter stands in for the server's admission path.
type recordingSubmitter struct {
	goals []control.Goal
	files []string
	err   error
	// kept is what the repository was said to have, each time, and leaving the answer.
	kept    []string
	leaving []string
	keepErr error
}

func (s *recordingSubmitter) Keep(present []string) ([]string, error) {
	s.kept = append(s.kept, strings.Join(present, " "))
	return s.leaving, s.keepErr
}

func (s *recordingSubmitter) Submit(goal control.Goal) error {
	if s.err != nil {
		return s.err
	}
	s.goals = append(s.goals, goal)
	return nil
}

func (s *recordingSubmitter) AddSecretFile(content []byte) (string, error) {
	if err := secretfile.Check(content); err != nil {
		return "", err
	}
	version := control.SecretFileVersion(content)
	s.files = append(s.files, version)
	return version, nil
}

func goalJSON(id string, replicas int) string {
	return `{
	  "api_version": "a4s.io/v1alpha1",
	  "id": "` + id + `",
	  "objective": "keep ` + id + ` serving",
	  "workload": {
	    "name": "` + id + `",
	    "image": "` + testImage + `",
	    "replicas": ` + strconv.Itoa(replicas) + `,
	    "port": 8080,
	    "resources": {"cpu_millis": 100, "memory_mb": 128}
	  }
	}`
}

// upstream creates a real repository, so these tests exercise git end to end.
func upstream(t *testing.T, files map[string]string) (*gitcmd.Runner, string) {
	t.Helper()
	git := &gitcmd.Runner{Timeout: 30 * time.Second}
	if err := git.Available(); err != nil {
		t.Skipf("git unavailable: %v", err)
	}
	dir := t.TempDir()
	if _, err := git.Run(context.Background(), dir, "init", "--quiet", "-b", "main"); err != nil {
		t.Fatalf("init: %v", err)
	}
	commitFiles(t, git, dir, files, "initial")
	return git, dir
}

func commitFiles(t *testing.T, git *gitcmd.Runner, dir string,
	files map[string]string, message string) {

	t.Helper()
	for name, content := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := git.Run(ctx, dir, "add", "-A"); err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := git.Run(ctx, dir,
		"-c", "user.name=test", "-c", "user.email=test@example.com",
		"commit", "--quiet", "-m", message); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func newRepository(t *testing.T, git *gitcmd.Runner, remote string,
	submitter Submitter) *Repository {

	t.Helper()
	source := gitcmd.NewSource(git, filepath.Join(t.TempDir(), "mirror.git"), remote, "main")
	return NewRepository(git, source, "goals", submitter)
}

// The wanted release of a4s lies beside the goals and is not one of them.
func TestSyncReadsTheWantedRelease(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1), "release/one.json": "{}\n"})
	for file, want := range map[string]string{"release/one.json": "{}\n", "release/two.json": "", "release": ""} {
		repository := newRepository(t, git, remote, &recordingSubmitter{})
		repository.Release = file
		result, err := repository.Sync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if string(result.Release) != want || (result.Release == nil) != (want == "") || len(result.Goals) != 1 {
			t.Errorf("%s: %q, goals %v", file, result.Release, result.Goals)
		}
	}
}

// The headline case: goals in a repository reach the control plane's admission
// path.
func TestSyncSubmitsGoalsFromRepository(t *testing.T) {
	git, remote := upstream(t, map[string]string{
		"goals/web.json": goalJSON("web", 1),
		"goals/api.json": goalJSON("api", 2),
		"README.md":      "not a goal",
	})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	result, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !result.Changed {
		t.Fatal("the first sync reported no change")
	}
	if len(submitter.goals) != 2 {
		t.Fatalf("expected two goals, got %d: %+v", len(submitter.goals), result)
	}
	if result.Message != "initial" {
		t.Fatalf("commit message not attributed: %q", result.Message)
	}
	// Order is stable so history and logs are reproducible.
	if result.Goals[0] != "api" || result.Goals[1] != "web" {
		t.Fatalf("goals were not submitted in a stable order: %v", result.Goals)
	}
}

// Polling an unchanged ref must not resubmit, or every tick would rewrite the
// accepted goal set.
func TestSyncSkipsAnUnchangedCommit(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	if _, err := repository.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Changed {
		t.Fatal("an unchanged ref reported a change")
	}
	if len(submitter.goals) != 1 {
		t.Fatalf("the goal was submitted %d times", len(submitter.goals))
	}
}

// A new commit is picked up, which is what makes this a deployment mechanism.
func TestSyncObservesNewCommits(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	if _, err := repository.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, git, remote,
		map[string]string{"goals/web.json": goalJSON("web", 3)}, "scale web to three")

	result, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.Message != "scale web to three" {
		t.Fatalf("the new commit was not observed: %+v", result)
	}
	if len(submitter.goals) != 2 {
		t.Fatalf("expected a resubmission, got %d goals", len(submitter.goals))
	}
	if submitter.goals[1].Workload.Replicas != 3 {
		t.Fatalf("the updated goal was not read: %+v", submitter.goals[1])
	}
}

// One broken file must not stop the rest of a repository from converging, and
// the operator must be told which one broke.
func TestSyncRejectsBadGoalsIndividually(t *testing.T) {
	git, remote := upstream(t, map[string]string{
		"goals/web.json":    goalJSON("web", 1),
		"goals/broken.json": `{"id": "broken", "nonsense_field": true}`,
	})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	result, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatalf("one bad file failed the whole sync: %v", err)
	}
	if len(result.Goals) != 1 || result.Goals[0] != "web" {
		t.Fatalf("the good goal was not applied: %+v", result)
	}
	reason, rejected := result.Rejected["goals/broken.json"]
	if !rejected {
		t.Fatalf("the bad goal was not reported: %+v", result.Rejected)
	}
	if !strings.Contains(reason, "nonsense_field") {
		t.Fatalf("the rejection did not name the problem: %q", reason)
	}
}

// A revision where everything failed is not recorded as applied, so fixing the
// repository is enough to retry.
func TestSyncDoesNotApplyAFullyBrokenRevision(t *testing.T) {
	git, remote := upstream(t, map[string]string{
		"goals/broken.json": `{"id": "broken", "nonsense_field": true}`,
	})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	if _, err := repository.Sync(context.Background()); err == nil {
		t.Fatal("a revision with no applicable goal succeeded")
	}
	if repository.Applied() != "" {
		t.Fatal("a fully broken revision was recorded as applied")
	}

	// Fixing the file makes the next sync apply it, without a new commit being
	// required to reset any state.
	commitFiles(t, git, remote,
		map[string]string{"goals/broken.json": goalJSON("broken", 1)}, "fix the goal")
	result, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatalf("the corrected revision was refused: %v", err)
	}
	if len(result.Goals) != 1 {
		t.Fatalf("the corrected goal was not applied: %+v", result)
	}
}

// A goal the server refuses is reported, not swallowed. The repository is a
// transport, so admission stays the server's decision.
func TestSyncReportsSubmitterRejection(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &recordingSubmitter{err: errRefused{}}
	repository := newRepository(t, git, remote, submitter)

	result, err := repository.Sync(context.Background())
	if err == nil {
		t.Fatal("a refused goal reported success")
	}
	if len(result.Rejected) != 1 {
		t.Fatalf("the refusal was not reported: %+v", result)
	}
}

type errRefused struct{}

func (errRefused) Error() string { return "goal refused by admission" }

// Files that are not goal documents are ignored rather than rejected, so a
// repository can hold a README beside its goals.
func TestSyncIgnoresNonGoalFiles(t *testing.T) {
	git, remote := upstream(t, map[string]string{
		"goals/web.json":    goalJSON("web", 1),
		"goals/notes.md":    "# notes",
		"goals/.gitkeep":    "",
		"goals/config.yaml": "unused: true",
	})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	result, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Goals) != 1 || len(result.Rejected) != 0 {
		t.Fatalf("non-goal files were not ignored cleanly: %+v", result)
	}
}

func TestSyncRequiresConfiguration(t *testing.T) {
	if _, err := (&Repository{}).Sync(context.Background()); err == nil {
		t.Fatal("a source with no git configuration synced")
	}
	source := gitcmd.NewSource(&gitcmd.Runner{}, "/tmp/x.git", "https://example.invalid/x", "main")
	if _, err := (&Repository{Source: source}).Sync(context.Background()); err == nil {
		t.Fatal("a source with no submitter synced")
	}
}

// Watch must survive a failing sync: an unreachable remote is a network problem,
// not a reason to stop tracking a repository.
func TestWatchReportsAndKeepsRunning(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)

	ctx, cancel := context.WithCancel(context.Background())
	reports := make(chan Result, 4)
	ended := make(chan struct{})
	// Its git may still be writing into the directory that the test removes.
	defer func() { cancel(); <-ended }()
	go func() {
		defer close(ended)
		_ = repository.Watch(ctx, 20*time.Millisecond, func(result Result, err error) {
			if err == nil {
				select {
				case reports <- result:
				default:
				}
			}
		})
	}()

	// The first report arrives immediately rather than after a full interval.
	select {
	case result := <-reports:
		if !result.Changed {
			t.Fatal("the first watch report showed no change")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch produced no report")
	}
}

// oneOwner gives each workload to one goal, the way the server does.
type oneOwner map[string]string

func (o oneOwner) Submit(goal control.Goal) error {
	for id, workload := range o {
		if id != goal.ID && workload == goal.Workload.Name {
			return errRefused{}
		}
	}
	o[goal.ID] = goal.Workload.Name
	return nil
}

func (oneOwner) Keep([]string) ([]string, error) { return nil, nil }

func (oneOwner) AddSecretFile([]byte) (string, error) { return "", errRefused{} }

// Handing a workload from one goal to another is one commit. The goal taking it
// over may well come first by name.
func TestSyncDoesNotDependOnFileOrder(t *testing.T) {
	running := func(id, workload string) string {
		return strings.Replace(goalJSON(id, 1), `"name": "`+id+`"`, `"name": "`+workload+`"`, 1)
	}
	git, remote := upstream(t, map[string]string{
		"goals/a.json": running("a", "web"), "goals/b.json": running("b", "api"),
	})
	owner := oneOwner{"b": "web"}
	result, err := newRepository(t, git, remote, owner).Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Goals) != 2 || len(result.Rejected) != 0 || owner["a"] != "web" || owner["b"] != "api" {
		t.Fatalf("accepted %v, rejected %v, owners %v", result.Goals, result.Rejected, owner)
	}
}

const encryptedFile = "web: ENC[AES256_GCM,data:eA==]\nsops:\n    mac: ENC[AES256_GCM,data:eA==]\n"

// needsFile refuses a goal whose secret file it does not have, like the server.
type needsFile struct{ *recordingSubmitter }

func (s needsFile) Submit(goal control.Goal) error {
	for _, version := range goal.SecretFiles() {
		if !slices.Contains(s.files, version) {
			return errRefused{}
		}
	}
	return s.recordingSubmitter.Submit(goal)
}

// A repository holds the encrypted files next to the goals that name them. The digest is
// the one that sha256sum prints, down to the newlines at the end.
func TestSyncBringsSecretFiles(t *testing.T) {
	for name, content := range map[string]string{
		"one newline": encryptedFile, "none": strings.TrimSpace(encryptedFile), "three": encryptedFile + "\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			goal := strings.Replace(goalJSON("web", 1), `"replicas"`,
				`"secrets": [{"name": "web", "version": "`+control.SecretFileVersion([]byte(content))+`", "env": ["A"]}], "replicas"`, 1)
			git, remote := upstream(t, map[string]string{
				// Read in this order, the goal comes before its file.
				"goals/a.json": goal, "goals/web.enc.yaml": content,
				"goals/also.enc.json": `{"a":"ENC[x]","sops":{"mac":"ENC[AES256_GCM,data:eA==]"}}`,
			})
			submitter := needsFile{&recordingSubmitter{}}
			result, err := newRepository(t, git, remote, submitter).Sync(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Goals) != 1 || len(result.Rejected) != 0 || len(submitter.files) != 2 {
				t.Fatalf("goals %v, rejected %v, %d files", result.Goals, result.Rejected, len(submitter.files))
			}
		})
	}
}

// Somebody commits a secret before encrypting it. It is reported, and goes no further.
func TestSyncReportsASecretInPlainText(t *testing.T) {
	git, remote := upstream(t, map[string]string{
		"goals/web.json": goalJSON("web", 1), "goals/web.enc.yaml": "password: hunter2\n",
	})
	submitter := &recordingSubmitter{}
	result, err := newRepository(t, git, remote, submitter).Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	reason := result.Rejected["goals/web.enc.yaml"]
	if len(submitter.files) != 0 || len(result.Goals) != 1 || !strings.Contains(reason, "not encrypted with sops") ||
		strings.Contains(reason, "hunter2") {
		t.Fatalf("goals %v, rejected %v, %d files", result.Goals, result.Rejected, len(submitter.files))
	}
}

// What the repository has is told with every new commit, whether it is accepted or not,
// and never while a file of it cannot be read: that one may be the goal that is missing.
func TestSyncTellsWhichGoalsThereAre(t *testing.T) {
	git, remote := upstream(t, map[string]string{
		"goals/api.json": goalJSON("api", 1), "goals/web.json": goalJSON("web", 1), "goals/README.md": "text",
	})
	submitter := &recordingSubmitter{}
	repository := newRepository(t, git, remote, submitter)
	sync := func(want ...string) (Result, error) {
		t.Helper()
		result, err := repository.Sync(context.Background())
		if !slices.Equal(submitter.kept, want) {
			t.Fatalf("told %q, want %q", submitter.kept, want)
		}
		submitter.kept = nil
		return result, err
	}
	sync("api web")
	sync()

	submitter.err = errRefused{}
	commitFiles(t, git, remote, map[string]string{"goals/api.json": goalJSON("api", 2)}, "refused")
	sync("api web")
	submitter.err = nil

	commitFiles(t, git, remote, map[string]string{"goals/web.json": "{"}, "a typo")
	if result, _ := sync(); len(result.Rejected) != 1 {
		t.Fatalf("got %+v", result)
	}
	if err := os.Remove(filepath.Join(remote, "goals/web.json")); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, git, remote, nil, "gone")
	submitter.leaving = []string{"web"}
	if result, _ := sync("api"); !slices.Equal(result.Leaving, submitter.leaving) {
		t.Fatalf("got %+v", result)
	}
	// Everything was accepted, so there is nothing to do again.
	sync()

	// It could not be written down. That is no commit that was applied.
	submitter.keepErr = errRefused{}
	commitFiles(t, git, remote, map[string]string{"goals/README.md": "other text"}, "readme")
	for range 2 {
		if result, err := sync("api"); err == nil || len(result.Goals) != 1 {
			t.Fatalf("got %+v and %v", result, err)
		}
	}

	// Nothing is left. The commit is read again until somebody has settled it.
	if err := os.Remove(filepath.Join(remote, "goals/api.json")); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, git, remote, nil, "all gone")
	for range 2 {
		if result, err := sync(""); err == nil || !result.Changed || result.Rejected["goals"] == "" {
			t.Fatalf("got %+v and %v", result, err)
		}
	}
}

// forgetful cannot write down a commit the first time.
type forgetful struct {
	busy
	saves int
	saved string
}

func (f *forgetful) AppliedCommit() string     { return f.saved }
func (f *forgetful) AcceptsCommit(string) bool { return false }
func (f *forgetful) RecordCommit(commit string) error {
	if f.saves++; f.saves == 1 {
		return errRefused{}
	}
	f.saved = commit
	return nil
}

func TestACommitThatWasNotWrittenDownIsReadAgain(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &forgetful{}
	repository := newRepository(t, git, remote, submitter)
	if _, err := repository.Sync(context.Background()); err == nil || repository.Applied() != "" {
		t.Fatalf("err %v, applied %q", err, repository.Applied())
	}
	result, err := repository.Sync(context.Background())
	if err != nil || submitter.saved != result.Commit || repository.Applied() != result.Commit {
		t.Fatalf("err %v, saved %q, applied %q", err, submitter.saved, repository.Applied())
	}
	if result, err = repository.Sync(context.Background()); err != nil || result.Changed || submitter.saves != 2 {
		t.Errorf("err %v, %+v, %d writes", err, result, submitter.saves)
	}
}

// A goal gets another id. The new one is refused for as long as the old one holds the
// workload, so the commit is read again until it is accepted.
func TestSyncWaitsForWhatIsLeaving(t *testing.T) {
	git, remote := upstream(t, map[string]string{"goals/a.json": goalJSON("a", 1), "goals/b.json": goalJSON("b", 1)})
	submitter := &busy{refused: "b"}
	submitter.leaving = []string{"old"}
	repository := newRepository(t, git, remote, submitter)
	for range 2 {
		if result, err := repository.Sync(context.Background()); err != nil || !result.Changed || len(result.Rejected) != 1 {
			t.Fatalf("got %+v and %v", result, err)
		}
	}
	submitter.refused, submitter.leaving = "", nil
	if result, err := repository.Sync(context.Background()); err != nil || !slices.Equal(result.Goals, []string{"a", "b"}) {
		t.Fatalf("got %+v and %v", result, err)
	}
	if result, _ := repository.Sync(context.Background()); result.Changed {
		t.Fatalf("read again: %+v", result)
	}
}

type busy struct {
	recordingSubmitter
	refused string
}

func (b *busy) Submit(goal control.Goal) error {
	if goal.ID == b.refused {
		return errRefused{}
	}
	return b.recordingSubmitter.Submit(goal)
}

// remembering is a submitter that keeps the commit, as the server does.
type remembering struct {
	recordingSubmitter
	commit, accepted string
}

func (r *remembering) AppliedCommit() string            { return r.commit }
func (r *remembering) AcceptsCommit(commit string) bool { return commit == r.accepted }
func (r *remembering) RecordCommit(commit string) error { r.commit = commit; return nil }

// holding is a submitter that holds a goal whose file is gone until it is told to let go.
type holding struct {
	remembering
	held []string
	kept int
}

func (h *holding) Held() []string { return h.held }
func (h *holding) Keep(present []string) ([]string, error) {
	h.kept++
	return nil, nil
}

// While a goal waits for somebody, the rest of the commit is not submitted over and over:
// that would take back whatever an operator changes in the meantime.
func TestHeldGoalDoesNotRepeatTheCommit(t *testing.T) {
	git, dir := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &holding{held: []string{"api"}}
	repository := newRepository(t, git, dir, submitter)
	for sync := range 3 {
		if _, err := repository.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(submitter.goals) != 1 || submitter.kept != sync+1 {
			t.Fatalf("after %d looks: %d goals submitted, asked %d times", sync+1, len(submitter.goals), submitter.kept)
		}
	}
	submitter.held = nil
	for range 3 {
		if _, err := repository.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if submitter.kept != 4 {
		t.Fatalf("a commit with nothing left to decide is looked at again: %d", submitter.kept)
	}
}

// A branch that was pushed over brings old goals back, and every one of them is valid.
func TestRepositoryOnlyMovesForward(t *testing.T) {
	git, dir := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	submitter := &remembering{}
	repository := newRepository(t, git, dir, submitter)
	if _, err := repository.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, git, dir, map[string]string{"goals/web.json": goalJSON("web", 2)}, "two")
	if _, err := repository.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Several commits at once go on from the last one as well.
	commitFiles(t, git, dir, map[string]string{"goals/web.json": goalJSON("web", 3)}, "three")
	commitFiles(t, git, dir, map[string]string{"goals/web.json": goalJSON("web", 2)}, "four")
	if _, err := repository.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	latest, submitted := submitter.commit, len(submitter.goals)
	if _, err := git.Run(context.Background(), dir, "reset", "--quiet", "--hard", "HEAD~1"); err != nil {
		t.Fatal(err)
	}
	// Another process, which has nothing but what was remembered.
	again := newRepository(t, git, dir, submitter)
	result, err := again.Sync(context.Background())
	if !errors.Is(err, ErrMovedBack) || submitter.commit != latest || len(submitter.goals) != submitted {
		t.Fatalf("the repository went back from %s: %v", latest, err)
	}
	submitter.accepted = result.Commit
	if _, err := again.Sync(context.Background()); err != nil || submitter.commit != result.Commit {
		t.Fatalf("an agreed commit is refused: %v", err)
	}
}

// Others read the mirror too. To judge a new commit its whole history is fetched, and the next poll, a
// minute later, cut it off again: they saw a repository with one commit.
func TestTheMirrorKeepsItsHistory(t *testing.T) {
	git, dir := upstream(t, map[string]string{"goals/web.json": goalJSON("web", 1)})
	// A plain path is fetched without a depth, unlike a real remote.
	repository := newRepository(t, git, "file://"+dir, &remembering{})
	for commits, want := range []string{"1", "2", "3"} {
		if commits > 0 {
			commitFiles(t, git, dir, map[string]string{"goals/web.json": goalJSON("web", commits+1)}, "next")
		}
		for range 2 { // with the new commit, and without one
			result, err := repository.Sync(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			count, err := git.Run(context.Background(), repository.Source.Dir, "rev-list", "--count", result.Commit)
			if err != nil || strings.TrimSpace(count.Stdout) != want {
				t.Errorf("after %d more commits the mirror has %s, want %s: %v", commits, strings.TrimSpace(count.Stdout), want, err)
			}
		}
	}
}

// A rule file is reviewed as a file. What changes in it changes the goal that names it,
// and nothing else.
func TestSyncTakesInFilesBesideAGoal(t *testing.T) {
	const sealed = "DB: ENC[AES256_GCM,data:x,iv:x,tag:x,type:str]\nsops:\n  mac: ENC[x]\n"
	named := strings.Replace(goalJSON("web", 1), `"port": 8080,`, `"port": 8080,
	    "files": [{"path": "/etc/rules.yaml", "from": "web/rules.yaml"}],
	    "secrets": [{"name": "web", "from": "web.enc.yaml", "key": "DB", "mount_path": "/run/secrets/db"}],`, 1)
	git, dir := upstream(t, map[string]string{
		"goals/a/web.json": named, "goals/a/web/rules.yaml": "groups: []\n\n", "goals/a/web.enc.yaml": sealed,
		"goals/a/api.json": goalJSON("api", 1), "goals/rules.yaml": "somebody else's",
	})
	submitter := &recordingSubmitter{}
	repository := NewRepository(git, gitcmd.NewSource(git, filepath.Join(t.TempDir(), "mirror"), dir, "main"), "goals", submitter)
	result, err := repository.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	web := submitter.goals[1]
	if web.ID != "web" || web.Workload.Files[0].Content != "groups: []\n\n" ||
		web.Workload.Secrets[0].Version != control.SecretFileVersion([]byte(sealed)) {
		t.Fatalf("submitted %+v, rejected %v", web.Workload, result.Rejected)
	}

	// The file goes away. The goal is refused, and it does not end for that.
	if err := os.Remove(filepath.Join(dir, "goals/a/web/rules.yaml")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "core.hooksPath=/dev/null", "commit", "--quiet", "-m", "gone"}} {
		if _, err := git.Run(context.Background(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	kept := len(submitter.kept)
	if result, err = repository.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Rejected["goals/a/web.json"], "rules.yaml") || len(submitter.kept) != kept {
		t.Fatalf("rejected %v, kept %v", result.Rejected, submitter.kept[kept:])
	}
}
