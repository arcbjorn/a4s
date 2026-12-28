package source

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxCommits is how many commits a sync reports.
const maxCommits = 50

// Commit is one change of the repository that touched a goal.
type Commit struct {
	ID, Subject, Author string
	At                  time.Time
	// Goals are the ones whose document or files it changed, as the goals are now.
	Goals []string
}

// What git puts between the parts of its answer. Nobody types either one. In a subject it would
// spoil the entry of that commit, and nothing else.
const (
	recordMark = "\x1e"
	fieldMark  = "\x1f"
)

// commits lists the newest commits up to one that changed something in the directory of the
// goals. uses says which goals a file is part of now.
func (r *Repository) commits(ctx context.Context, commit string, uses map[string][]string) ([]Commit, error) {
	args := []string{
		"log", "-z", "--max-count=" + strconv.Itoa(4*maxCommits), "--name-only", "--no-renames", "--diff-merges=first-parent",
		"--format=" + recordMark + strings.Join([]string{"%H", "%P", "%an", "%cI", "%s"}, fieldMark), commit, "--",
	}
	answer, err := r.Git.Run(ctx, r.Source.Dir, append(args, cmp.Or(r.Path, "."))...)
	if err != nil {
		return nil, err
	}
	// A new mirror has one commit without the one before it, and git takes all of its files
	// for new. Nobody knows what that commit changed.
	shallow, err := r.Git.Run(ctx, r.Source.Dir, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return nil, err
	}
	return parseCommits(answer.Stdout, uses, strings.TrimSpace(shallow.Stdout) == "true"), nil
}

func parseCommits(text string, uses map[string][]string, cutOff bool) []Commit {
	var commits []Commit
	for _, record := range strings.Split(text, recordMark) {
		// With -z a zero byte ends the head and each name, so that no name has to be quoted.
		head, files, _ := strings.Cut(record, "\x00")
		fields := strings.Split(head, fieldMark)
		if len(fields) != 5 {
			continue
		}
		if fields[1] == "" && cutOff {
			files = ""
		}
		at, err := time.Parse(time.RFC3339, fields[3])
		if err != nil {
			continue
		}
		found := Commit{ID: fields[0], Author: fields[2], At: at.UTC(), Subject: fields[4]}
		for _, file := range strings.Split(strings.TrimLeft(files, "\n"), "\x00") {
			if file == "" {
				continue
			}
			goals, known := uses[file]
			if !known && IsGoalDocument(file) {
				// Its document is gone or was refused. It has the name of the goal, by custom.
				goals = []string{strings.TrimSuffix(path.Base(file), path.Ext(file))}
			}
			for _, goal := range goals {
				if !slices.Contains(found.Goals, goal) {
					found.Goals = append(found.Goals, goal)
				}
			}
		}
		// One that changed only what is beside the goals is no change of a server.
		if len(found.Goals) == 0 {
			continue
		}
		slices.Sort(found.Goals)
		if commits = append(commits, found); len(commits) == maxCommits {
			break
		}
	}
	return commits
}

// Address is where a remote is, without a user, a password or how it is reached:
// git@example.com:team/servers.git is example.com/team/servers.
func Address(remote string) string {
	// Behind these an address can have a token.
	if end := strings.IndexAny(remote, "?#"); end >= 0 {
		remote = remote[:end]
	}
	scheme, rest, found := strings.Cut(remote, "://")
	if !found {
		// The short form of ssh, user@host:path. Without a colon it is a directory.
		host, dir, isHost := strings.Cut(remote, ":")
		if !isHost || strings.Contains(host, "/") {
			return strings.TrimSuffix(remote, ".git")
		}
		rest = host + "/" + strings.TrimPrefix(dir, "/")
	} else if scheme == "file" {
		return strings.TrimSuffix(rest, ".git")
	}
	host, dir, _ := strings.Cut(rest, "/")
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	return strings.TrimSuffix(host+"/"+strings.TrimSuffix(dir, "/"), ".git")
}
