package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/fsutil"
)

// imageRelease is the image one goal runs, as it was accepted last.
//
// A goal in git that follows a registry names the image it began with. Which one passed
// its trial since is in the event log, and this says it in a form that a person can read
// and that a rebuilt controller can be compared with.
type imageRelease struct {
	Goal     string `json:"goal"`
	Workload string `json:"workload"`
	Image    string `json:"image"`
	Version  string `json:"version,omitempty"`
	// Trial says that the image has not passed yet, and Undone that a newer one has
	// failed and this is the one that was gone back to.
	Trial  bool `json:"trial,omitempty"`
	Undone bool `json:"undone,omitempty"`
}

func releasesOf(goals []control.Goal) []imageRelease {
	releases := make([]imageRelease, 0, len(goals))
	for _, goal := range goals {
		goal = goal.Effective()
		each := imageRelease{Goal: goal.ID, Workload: goal.Workload.Name, Image: goal.Workload.Image, Trial: goal.OnTrial()}
		if goal.Updated != nil {
			each.Version, each.Undone = goal.Updated.Version, goal.Updated.Undone
		}
		releases = append(releases, each)
	}
	slices.SortFunc(releases, func(a, b imageRelease) int { return strings.Compare(a.Goal, b.Goal) })
	return releases
}

// releaseManifest keeps those in a file, which goes into the recovery archive.
type releaseManifest struct {
	path    string
	logger  *slog.Logger
	written string
}

// openReleaseManifest goes on with the file there is. It says what was accepted for a goal
// whose next image is on trial right now, which nothing else does.
func openReleaseManifest(path string, logger *slog.Logger) releaseManifest {
	manifest := releaseManifest{path: path, logger: logger}
	if path == "" {
		return manifest
	}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Warn("read the release manifest", slog.Any("error", err))
	}
	manifest.written = strings.TrimSpace(string(raw))
	return manifest
}

// keep writes the file if something in it changed. A trial is left out of it: until it is
// over, the image that counts is the one before.
func (m *releaseManifest) keep(goals []control.Goal) {
	if m.path == "" {
		return
	}
	settled := slices.DeleteFunc(releasesOf(goals), func(each imageRelease) bool { return each.Trial })
	trying := make(map[string]bool)
	for _, goal := range goals {
		trying[goal.ID] = goal.OnTrial()
	}
	var before []imageRelease
	if err := json.Unmarshal([]byte(m.written), &before); err == nil {
		for _, each := range before {
			if trying[each.Goal] {
				settled = append(settled, each)
			}
		}
	}
	slices.SortFunc(settled, func(a, b imageRelease) int { return strings.Compare(a.Goal, b.Goal) })
	raw, err := json.MarshalIndent(settled, "", "  ")
	if err != nil || string(raw) == m.written {
		return
	}
	if err := fsutil.WriteFileAtomic(m.path, append(raw, '\n'), 0o644); err != nil {
		m.logger.Warn("write the release manifest", slog.Any("error", err))
		return
	}
	m.written = string(raw)
}

// releases lists what a running control plane has accepted.
func (c *cli) releases(args []string) error {
	flags := c.flagSet("releases")
	connection := registerClientFlags(flags)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	client, err := connection.client()
	if err != nil {
		return err
	}
	answer, err := client.do(http.MethodGet, "/v1/goals", nil)
	if err != nil {
		return err
	}
	var goals []control.Goal
	if err := json.Unmarshal(answer, &goals); err != nil {
		return fmt.Errorf("decode goals: %w", err)
	}
	accepted := releasesOf(goals)
	if *jsonOutput {
		encoder := json.NewEncoder(c.stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(accepted)
	}
	for _, each := range accepted {
		note := ""
		switch {
		case each.Trial:
			note = " (on trial)"
		case each.Undone:
			note = " (a newer one failed)"
		}
		fmt.Fprintf(c.stdout, "%s: %s %s%s\n", each.Goal, each.Image, each.Version, note)
	}
	return nil
}

// acceptCommit agrees to a commit that does not follow the one whose goals run.
func (c *cli) acceptCommit(args []string) error {
	flags := c.flagSet("accept-commit")
	connection := registerClientFlags(flags)
	commit := flags.String("commit", "", "whole id of the commit")
	reason := flags.String("reason", "", "why, for the event log")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *commit == "" || *reason == "" {
		return fmt.Errorf("commit and reason are required")
	}
	client, err := connection.client()
	if err != nil {
		return err
	}
	if _, err := client.do(http.MethodPost, "/v1/commits/"+*commit+"/accept", map[string]string{"reason": *reason}); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "commit %s is applied with the next look at the repository\n", *commit)
	return nil
}
