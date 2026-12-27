package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/release"
	"github.com/arcbjorn/a4s/source"
	"github.com/arcbjorn/a4s/update"
)

const updateUsage = `a4s update check                      what runs, what is wanted, and what is the newest release
  a4s update plan [VERSION]             what an update would do; it changes nothing
  a4s update apply [VERSION]            update this host, and go back if it does not come through
  a4s update rollback                   go back to the version before the last update
  a4s update fetch --into DIR [VERSION] get and check all parts of a release, for install.sh;
                                        with --add-on kube those for install-kube.sh
  a4s update run --wanted FILE          do what the file says, once; for a4s-update.service
  a4s update verify FILE [PROGRAM...]   check a release.dsse, and programs against it

Without a version it is the newest release. Plan, apply, rollback and run need root`

// update replaces the a4s of this host with a release.
func (c *cli) update(args []string) error {
	if args[0] == "verify" {
		return c.updateVerify(args[1:])
	}
	flags := c.flagSet("update " + args[0])
	root := flags.String("root", "/opt/a4s", "directory with bin and cni")
	state := flags.String("state", "/var/lib/a4s-update", "directory for what an update needs and saves")
	releases := flags.String("releases", update.DefaultReleases, "where releases are; what comes from there has to be signed")
	patience := flags.Duration("patience", update.DefaultPatience, "how long a new version has to get every goal met that was met before")
	units := update.DefaultUnits
	flags.StringVar(&units.Server, "server-unit", units.Server, "the service of the server")
	flags.StringVar(&units.Node, "node-unit", units.Node, "the service of the node")
	flags.StringVar(&units.Containerd, "containerd-unit", units.Containerd, "the service of containerd")
	flags.StringVar(&units.Gateway, "gateway-unit", units.Gateway, "the service of the gateway")
	wanted := flags.String("wanted", "", "file that says which release this host should run")
	into := flags.String("into", "", "new directory for the parts of a release")
	addOn := flags.String("add-on", "", "get the parts of an add-on: kube")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	place, err := update.NewSource(*releases)
	if err != nil {
		return err
	}
	updater := update.Updater{Root: *root, State: *state, Units: units, Source: place, System: update.Host{},
		Patience: *patience, Logger: slog.New(slog.NewTextHandler(c.stderr, nil))}
	ctx, stop := signalContext()
	defer stop()

	switch args[0] {
	case "check":
		return c.updateCheck(ctx, updater, *jsonOutput)
	case "fetch":
		return c.updateFetch(ctx, place, *into, *addOn, flags)
	}
	if !slices.Contains([]string{"plan", "apply", "rollback", "run"}, args[0]) {
		return fmt.Errorf("a4s update has no %q; a4s help update says what it has", args[0])
	}
	if os.Geteuid() != 0 {
		return fmt.Errorf("a4s update %s needs root", args[0])
	}
	switch args[0] {
	case "run":
		if *wanted == "" {
			return errors.New("wanted is required")
		}
		return updater.Run(ctx, *wanted)
	case "rollback":
		from, to, err := updater.Rollback(ctx)
		if err == nil {
			fmt.Fprintf(c.stdout, "%s runs again, with the history it had before %s\n", to, from)
		}
		return err
	}
	manifest, err := findRelease(ctx, place, flags)
	if err != nil {
		return err
	}
	if args[0] == "plan" {
		plan, err := updater.Plan(ctx, manifest)
		if err != nil {
			return err
		}
		if *jsonOutput {
			return json.NewEncoder(c.stdout).Encode(plan)
		}
		showPlan(c.stdout, plan)
		return nil
	}
	plan, err := updater.Apply(ctx, manifest)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s runs, and everything is as it was with %s\n", plan.To, plan.From)
	return nil
}

func (c *cli) updateFetch(ctx context.Context, place update.Source, into, addOn string, flags *flag.FlagSet) error {
	if into == "" {
		return errors.New("into is required")
	}
	manifest, err := findRelease(ctx, place, flags)
	if err != nil {
		return err
	}
	if err := os.Mkdir(into, 0o755); err != nil {
		return err
	}
	if err := place.FetchAll(ctx, manifest, addOn, into); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s is in %s, and everything in it is what was signed\n", manifest.Version, into)
	return nil
}

func findRelease(ctx context.Context, place update.Source, flags *flag.FlagSet) (release.Manifest, error) {
	switch flags.NArg() {
	case 0:
		return place.Newest(ctx)
	case 1:
		version, err := release.ParseVersion(flags.Arg(0))
		if err != nil {
			return release.Manifest{}, err
		}
		return place.Version(ctx, version.String())
	}
	return release.Manifest{}, errors.New("name one version, after the options")
}

func showPlan(out io.Writer, plan update.Plan) {
	fmt.Fprintf(out, "%s to %s\n", plan.From, plan.To)
	if plan.Problem != "" {
		fmt.Fprintln(out, "cannot be done:", plan.Problem)
		return
	}
	for _, change := range plan.Changes {
		from := change.From
		if from == "" {
			from = "what is there"
		}
		fmt.Fprintf(out, "  %-11s %s to %s (%s)\n", change.Part, from, change.To, strings.Join(change.Files, ", "))
	}
	fmt.Fprintln(out, "restarts:", strings.Join(plan.Restarts, ", "))
	fmt.Fprintln(out, "containers go on running")
	if len(plan.Unmet) > 0 {
		fmt.Fprintln(out, "not met already:", strings.Join(plan.Unmet, ", "))
	}
}

func (c *cli) updateCheck(ctx context.Context, updater update.Updater, jsonOutput bool) error {
	status, err := update.ReadStatus(filepath.Join(updater.State, update.StatusFile))
	if err != nil {
		return err
	}
	if running, err := updater.Running(ctx); err == nil {
		status.Running = running.String()
	}
	newest, err := updater.Source.Newest(ctx)
	if err != nil {
		return err
	}
	status.Newest, status.Security, status.LookedAt = newest.Version, newest.Security, time.Now().UTC()
	if jsonOutput {
		return json.NewEncoder(c.stdout).Encode(status)
	}
	show := func(name, value string) {
		if value != "" {
			fmt.Fprintf(c.stdout, "%-8s %s\n", name, value)
		}
	}
	show("runs", status.Running)
	show("wanted", status.Wanted)
	show("waits", status.Pending)
	security := ""
	if newest.Security {
		security = ", which closes a security hole"
	}
	show("newest", newest.Version+" of "+newest.Date+security)
	show("notes", newest.Notes)
	return nil
}

// updateVerify is for whoever downloads a release by hand.
func (c *cli) updateVerify(args []string) error {
	flags := c.flagSet("update verify")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return errors.New("name the release.dsse to check")
	}
	raw, err := os.ReadFile(flags.Arg(0))
	if err != nil {
		return err
	}
	keys, err := release.BuiltInKeys()
	if err != nil {
		return err
	}
	manifest, err := release.Open(raw, keys)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "%s is signed. It is made from commit %s of %s\n", manifest.Version, manifest.Commit, manifest.Date)
	for _, name := range flags.Args()[1:] {
		content, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		at := slices.IndexFunc(manifest.Parts, func(part release.Part) bool { return part.SHA256 == hex.EncodeToString(sum[:]) })
		if at < 0 {
			return fmt.Errorf("%s is not part of %s", name, manifest.Version)
		}
		part := manifest.Parts[at]
		fmt.Fprintf(c.stdout, "%s is %s %s for %s/%s\n", name, part.Name, part.Version, part.OS, part.Arch)
	}
	return nil
}

// wantedRelease hands the release that the repository asks for on to a4s-update.service.
// The server cannot replace itself, and does not get the right to.
type wantedRelease struct {
	// path is where the wish is in the repository, and file where it goes.
	path, file string
	logger     *slog.Logger
}

// defaultWantedRelease is where the server leaves it, next to its history.
func defaultWantedRelease(eventLog string) string {
	return filepath.Join(filepath.Dir(eventLog), "wanted-release.json")
}

// take looks at what was read. A wish that is refused is told like a goal that is, and does
// not keep the goals from being applied: some of them may need the version, but not all.
func (w *wantedRelease) take(result *source.Result) {
	if w == nil || !result.Changed {
		return
	}
	if err := w.handOn(result); err != nil {
		if result.Rejected == nil {
			result.Rejected = map[string]string{}
		}
		result.Rejected[w.path] = err.Error()
	}
}

func (w *wantedRelease) handOn(result *source.Result) error {
	if result.Release == nil {
		if err := os.Remove(w.file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	wanted, err := update.ParseWanted(result.Release)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(wanted)
	if err != nil {
		return err
	}
	// The unit is started when the file is written, so it is only written with news in it.
	if present, err := os.ReadFile(w.file); err == nil && string(present) == string(raw) {
		return nil
	}
	if err := fsutil.WriteFileAtomic(w.file, raw, 0o600); err != nil {
		return err
	}
	w.logger.Info("the repository asks for a release of a4s", slog.String("release", string(raw)))
	return nil
}

// recordUpdate reports how this host stands with the release it should run.
func recordUpdate(metrics *obs.Metrics, status update.Status) {
	yes := func(is bool) int64 {
		if is {
			return 1
		}
		return 0
	}
	metrics.SetGauge("a4s_update_checked_timestamp_seconds", unixOrZero(status.CheckedAt))
	metrics.SetGauge("a4s_update_pending", yes(status.Pending != ""))
	// Whoever went back by hand knows it. It stays pending, which is told after some days.
	metrics.SetGauge("a4s_update_failed", yes(status.Failed != nil && !status.Failed.Chosen))
	running, errRunning := release.ParseVersion(status.Running)
	newest, errNewest := release.ParseVersion(status.Newest)
	available := errRunning == nil && errNewest == nil && newest.Compare(running) > 0
	metrics.SetGauge("a4s_update_available", yes(available))
	metrics.SetGauge("a4s_update_security", yes(available && status.Security))
}
