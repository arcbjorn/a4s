// Package source submits goals from a versioned repository.
//
// It is deliberately thin. A goal that arrives from git is admitted through the
// same validation as one submitted over the operator API: the repository is a
// transport for goal documents, not a privileged path into the control plane.
// Nothing here can authorize anything, and a repository cannot carry an approval
// — those are separately signed operator decisions, so a goal file naming one
// would be rejected by the kernel rather than honoured.
package source

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/arcbjorn/agentic-git/pkg/gitcmd"

	"github.com/arcbjorn/a4s/control"
)

// DefaultPollInterval is how often the adapter checks the tracked ref.
//
// Goals describe desired state, so a delay costs convergence latency rather than
// correctness. This is slow enough not to hammer a remote and fast enough that a
// deploy feels like a deploy.
const DefaultPollInterval = 30 * time.Second

// Submitter accepts goals. The server implements it; a test can substitute its
// own without a repository.
type Submitter interface {
	Submit(control.Goal) error
	// Keep is told which goals the repository has, and ends those that came from it and
	// are gone. It returns the ones that are still being taken away.
	Keep(present []string) (leaving []string, err error)
	// AddSecretFile takes a file that sops encrypted and that goals can name.
	AddSecretFile([]byte) (string, error)
}

// Historian is a submitter that remembers which commit it was given goals from, across
// restarts. With one, the repository may only move forward.
//
// A branch that is pushed over, or a mirror that is pointed at an older copy, would bring
// back goals that were changed since, with images that were given up for a reason. Every
// file in it is a valid goal, so nothing else would notice.
type Historian interface {
	AppliedCommit() string
	// AcceptsCommit reports whether an operator agreed to a commit that does not follow.
	AcceptsCommit(commit string) bool
	RecordCommit(commit string) error
}

// Holder is a submitter that does not end every goal whose file is gone. Held returns
// those that wait for somebody to say so.
type Holder interface{ Held() []string }

// ErrMovedBack says that the repository does not go on from where it was.
var ErrMovedBack = errors.New("the repository does not go on from the commit that was applied last")

// Repository is a git-backed source of goal documents.
type Repository struct {
	// Source is the underlying mirror and blob reader.
	Source *gitcmd.Source
	// Git runs git with the identity that the remote knows.
	Git *gitcmd.Runner
	// Path is the directory inside the repository holding goal documents. Empty
	// means the repository root.
	Path string
	// Release is a file that says which release of a4s the host should run. It is only read
	// and handed on, so it lies outside of Path, where every document is a goal.
	Release string
	// Submitter receives every goal read from a new commit.
	Submitter Submitter
	// Now is injectable so tests do not depend on the wall clock.
	Now func() time.Time

	// applied is the last commit whose goals were submitted successfully.
	applied string
	// waiting are the goals that were held then, and present every goal that it had.
	waiting, present []string
}

// Result reports what one sync did.
type Result struct {
	// Commit is the revision that was read.
	Commit string
	// Message is that commit's subject, so history can attribute a change.
	Message string
	// Goals names the goals submitted, in a stable order.
	Goals []string
	// Leaving names the goals whose file is gone and that are being taken away.
	Leaving []string
	// Held names the goals whose file is gone and that go on until that is approved.
	Held []string
	// Release is what the file with the wanted release says, or nil without one.
	Release []byte
	// Changed is false when the ref had not moved since the last sync.
	Changed bool
	// Commits are the newest ones that changed a goal, newest first. They are there when
	// Changed is true.
	Commits []Commit
	// Rejected maps a file path to why its goal was refused. A bad file does not
	// stop the good ones: a repository with one broken goal should still converge
	// the rest, and the operator needs to know which one broke.
	Rejected map[string]string
}

// NewRepository builds an adapter over a prepared git source. The runner is the one that
// the source was made with.
func NewRepository(git *gitcmd.Runner, source *gitcmd.Source, dir string, submitter Submitter) *Repository {
	return &Repository{Git: git, Source: source, Path: dir, Submitter: submitter, Now: time.Now}
}

// Sync fetches the tracked ref and submits every goal it finds.
//
// A commit that was already applied is skipped, so polling is cheap and a goal
// is not resubmitted on every tick. The commit is recorded as applied only when
// at least one goal was read, which means a transient failure is retried on the
// next sync rather than silently swallowed.
func (r *Repository) Sync(ctx context.Context) (Result, error) {
	if r.Source == nil {
		return Result{}, fmt.Errorf("git source is not configured")
	}
	if r.Submitter == nil {
		return Result{}, fmt.Errorf("git source has no submitter")
	}
	commit, err := r.Source.Sync(ctx)
	if err != nil {
		return Result{}, err
	}
	if commit == r.applied {
		return r.askHeld(commit)
	}

	if err := r.checkForward(ctx, commit); err != nil {
		return Result{Commit: commit}, err
	}

	files, err := r.Source.ListFiles(ctx, commit, r.Path)
	if err != nil {
		return Result{}, err
	}
	message, err := r.Source.CommitMessage(ctx, commit)
	if err != nil {
		// A missing subject is not worth failing a deploy over.
		message = ""
	}

	result := Result{Commit: commit, Message: message, Changed: true}
	if r.Release != "" {
		if there, err := r.Source.ListFiles(ctx, commit, r.Release); err != nil {
			return Result{}, err
		} else if slices.Contains(there, r.Release) {
			if result.Release, err = r.readExactly(ctx, commit, r.Release); err != nil {
				return Result{}, err
			}
		}
	}
	goals := make(map[string]control.Goal)
	var pending, present []string
	uses := make(map[string][]string)
	unreadable := false
	sort.Strings(files)
	// The secret files go first: a goal is refused for one that the server lacks.
	for _, file := range files {
		if !isSecretFile(file) {
			continue
		}
		raw, err := r.readExactly(ctx, commit, file)
		if err == nil {
			_, err = r.Submitter.AddSecretFile(raw)
		}
		if err != nil {
			result.reject(file, err.Error())
		}
	}
	for _, file := range files {
		if !IsGoalDocument(file) {
			continue
		}
		raw, err := r.Source.ReadFile(ctx, commit, file)
		var goal control.Goal
		if err == nil {
			goal, err = DecodeGoal(raw)
		}
		if err == nil {
			uses[file] = append(uses[file], goal.ID)
			goal, err = goal.Inlined(func(name string) ([]byte, error) {
				from := path.Join(path.Dir(file), name)
				if !slices.Contains(uses[from], goal.ID) {
					uses[from] = append(uses[from], goal.ID)
				}
				return r.readExactly(ctx, commit, from)
			})
		}
		if err != nil {
			result.reject(file, err.Error())
			unreadable = true
			continue
		}
		goals[file] = goal
		pending = append(pending, file)
		present = append(present, goal.ID)
	}
	// Nobody waits for it, and nothing depends on it: without one, there is no list to show.
	result.Commits, _ = r.commits(ctx, commit, uses)
	// Whether a goal is accepted can depend on another one in the same commit:
	// one gives a workload up and the other takes it over. File order must not
	// decide that, so what was refused is tried again for as long as something
	// else is still being accepted.
	for len(pending) > 0 {
		refused := make(map[string]error)
		for _, file := range pending {
			if err := r.Submitter.Submit(goals[file]); err != nil {
				refused[file] = err
				continue
			}
			result.Goals = append(result.Goals, goals[file].ID)
		}
		if len(refused) == len(pending) {
			for file, err := range refused {
				result.reject(file, err.Error())
			}
			break
		}
		pending = slices.DeleteFunc(pending, func(file string) bool { return refused[file] == nil })
	}

	// Nothing ends while a file cannot be read, because it may be the one of a goal that
	// seems to be gone. A goal that can be read and is refused is still asked for.
	if !unreadable {
		if result.Leaving, err = r.Submitter.Keep(present); err != nil {
			result.reject(cmp.Or(r.Path, "."), err.Error())
			return result, err
		}
		if holder, ok := r.Submitter.(Holder); ok {
			result.Held = holder.Held()
		}
	}

	if len(result.Goals) == 0 && len(result.Rejected) > 0 {
		// Every goal in this revision failed. Not recording it as applied means the
		// next sync tries again, which is what an operator fixing a typo expects.
		return result, fmt.Errorf("no goal in %s could be applied", shortCommit(commit))
	}
	// A goal may have been refused for what one that is going still holds: a workload whose
	// goal got another id. It is submitted again until that is over.
	settled := len(result.Leaving) == 0 || len(result.Rejected) == 0
	// First on the disk and then here: a commit that could not be written down is read again.
	if historian, ok := r.Submitter.(Historian); ok {
		if err := historian.RecordCommit(commit); err != nil {
			return result, fmt.Errorf("remember commit %s: %w", shortCommit(commit), err)
		}
	}
	if settled {
		r.applied = commit
	}
	r.waiting, r.present = result.Held, present
	return result, nil
}

// askHeld looks again at the goals that are held for an approval, after a commit that was
// applied before. Nothing else of that commit is submitted again: what an operator has
// changed or withdrawn since then stays so until the next one.
func (r *Repository) askHeld(commit string) (Result, error) {
	result := Result{Commit: commit}
	holder, ok := r.Submitter.(Holder)
	if !ok || len(r.waiting) == 0 {
		return result, nil
	}
	var err error
	if result.Leaving, err = r.Submitter.Keep(r.present); err != nil {
		return result, err
	}
	result.Held = holder.Held()
	r.waiting = result.Held
	return result, nil
}

// checkForward refuses a commit that does not have the one before it among its ancestors.
func (r *Repository) checkForward(ctx context.Context, commit string) error {
	historian, ok := r.Submitter.(Historian)
	if !ok {
		return nil
	}
	last := historian.AppliedCommit()
	if last == "" || last == commit || historian.AcceptsCommit(commit) {
		return nil
	}
	// The mirror is fetched without history, so what a commit goes on from is not there.
	// All of it is fetched before a new commit is judged, and only then: asking whether
	// there is one stays as cheap as it was.
	shallow, err := r.Git.Run(ctx, r.Source.Dir, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return fmt.Errorf("look at the history of the repository: %w", err)
	}
	if strings.TrimSpace(shallow.Stdout) == "true" {
		if _, err := r.Git.Run(ctx, r.Source.Dir, "fetch", "--quiet", "--no-tags", "--unshallow", r.Source.Remote, commit); err != nil {
			return fmt.Errorf("fetch the history of the repository: %w", err)
		}
	}
	// It fails as well where the last commit is not there any more, which is what a
	// rewritten history looks like in a new mirror.
	if _, err := r.Git.Run(ctx, r.Source.Dir, "merge-base", "--is-ancestor", last, commit); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s does not follow %s; nothing of it is applied until an operator agrees with a4s accept-commit --commit %s",
			ErrMovedBack, shortCommit(commit), shortCommit(last), commit)
	}
	return nil
}

// Applied reports the last commit whose goals were submitted.
func (r *Repository) Applied() string { return r.applied }

// Watch polls until the context is cancelled, reporting each sync.
//
// Errors are reported rather than returned, because a source loop must survive
// an unreachable remote: a network blip should not stop a control plane from
// tracking its repository once the network returns.
func (r *Repository) Watch(ctx context.Context, interval time.Duration,
	report func(Result, error)) error {

	if interval <= 0 {
		interval = DefaultPollInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// Sync once immediately so startup does not wait a full interval.
	if report != nil {
		report(r.Sync(ctx))
	} else {
		_, _ = r.Sync(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if report != nil {
				report(r.Sync(ctx))
			} else {
				_, _ = r.Sync(ctx)
			}
		}
	}
}

func (result *Result) reject(file, reason string) {
	if result.Rejected == nil {
		result.Rejected = map[string]string{}
	}
	result.Rejected[file] = reason
}

// IsGoalDocument reports whether a path looks like a goal file. Anything else in
// the directory — a README, a CI config — is ignored rather than rejected, so a
// repository can hold more than goals.
func IsGoalDocument(file string) bool {
	return strings.EqualFold(path.Ext(file), ".json") && !isSecretFile(file)
}

// isSecretFile reports whether a path looks like a file that sops encrypted, which are
// named like web.enc.yaml by custom. One that is not encrypted after all is rejected.
func isSecretFile(file string) bool {
	return strings.Contains(path.Base(file), ".enc.")
}

// readExactly returns a file with every byte it has. ReadFile leaves out the newlines at
// its end, and then the digest is another one.
func (r *Repository) readExactly(ctx context.Context, commit, file string) ([]byte, error) {
	var content bytes.Buffer
	err := new(gitcmd.Runner).RunPipe(ctx, gitcmd.Pipe{
		Dir: r.Source.Dir, Args: []string{"cat-file", "blob", commit + ":" + file}, Stdout: &content,
	})
	return content.Bytes(), err
}

// DecodeGoal strictly decodes one goal document.
//
// Unknown fields are refused: a goal written against a newer schema may mean
// something this build would silently ignore, and silently ignoring part of a
// deployment request is worse than refusing it.
func DecodeGoal(raw []byte) (control.Goal, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	var document struct {
		// Schema is for the editor of whoever writes the goal, and says nothing here.
		Schema string `json:"$schema"`
		control.Goal
	}
	if err := decoder.Decode(&document); err != nil {
		return control.Goal{}, fmt.Errorf("decode goal: %w", err)
	}
	goal := document.Goal
	if decoder.More() {
		return control.Goal{}, fmt.Errorf("goal document has trailing content")
	}
	if goal.ID == "" {
		return control.Goal{}, fmt.Errorf("goal document has no id")
	}
	return goal, nil
}

func shortCommit(commit string) string {
	if len(commit) > 8 {
		return commit[:8]
	}
	return commit
}
