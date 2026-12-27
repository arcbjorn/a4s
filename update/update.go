package update

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/arcbjorn/a4s/internal/fsutil"
	"github.com/arcbjorn/a4s/release"
)

// Units are the services of a host that install-beside.sh sets up.
type Units struct{ Server, Node, Containerd, Gateway string }

// DefaultUnits are their names there.
var DefaultUnits = Units{Server: "a4s-server", Node: "a4s-node", Containerd: "a4s-containerd", Gateway: "a4s-caddy"}

// addOns are the services that run a program of an add-on, in the order they start in.
var addOns = []struct{ file, unit string }{
	{"bin/kine", "a4s-kine"}, {"bin/kube-apiserver", "a4s-kube-apiserver"},
	{"bin/kube-controller-manager", "a4s-kube-controller-manager"}, {"bin/a4s-kube", "a4s-kube"},
}

const (
	// settle is how long the new version runs before it is judged. Goals are still counted
	// as they were in the first moments.
	settle = 15 * time.Second
	// DefaultPatience is how long it has to get everything back to how it was.
	DefaultPatience = 90 * time.Second
	// keepBack is how many ways back stay on the disk.
	keepBack = 3
)

// Updater updates the host it runs on.
type Updater struct {
	// Root is the directory with bin and cni, and State what only this package writes.
	Root, State string
	Units       Units
	Source      Source
	System      System
	Patience    time.Duration
	Logger      *slog.Logger
}

// Change is one part that is replaced.
type Change struct {
	Part  string   `json:"part"`
	From  string   `json:"from,omitempty"`
	To    string   `json:"to"`
	Files []string `json:"files"`
}

// Plan says what an update would do, and Problem why it is not done.
type Plan struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Changes []Change `json:"changes"`
	// Restarts are the services that are started again, in this order.
	Restarts []string `json:"restarts"`
	// Unmet are the goals that are not met already. An update has to leave no other behind.
	Unmet   []string `json:"unmet,omitempty"`
	Problem string   `json:"problem,omitempty"`

	manifest release.Manifest
	staged   string
	setup    setup
	before   Baseline
	gateway  []byte
}

// setup is what the units of this host say about where things are.
type setup struct {
	binary, eventLog, anchor, controllerState, metrics, gatewayAdmin, user string
	// trial are the options that decide whether the server takes its history and goals.
	trial []string
	node  bool
	// active are the units that ran before, and have to run after.
	active []string
}

// installed remembers which part the files are from. It saves downloading what is there.
type installed struct {
	Version string                   `json:"version"`
	Parts   map[string]installedPart `json:"parts"`
}

type installedPart struct {
	Version string            `json:"version"`
	SHA256  string            `json:"sha256"`
	Files   map[string]string `json:"files"`
}

// Running asks the installed binary what it is.
func (u Updater) Running(ctx context.Context) (release.Version, error) {
	said, err := u.System.Run(ctx, "", filepath.Join(u.Root, "bin/a4s"), "version", "--short")
	if err != nil {
		return release.Version{}, err
	}
	return release.ParseVersion(said)
}

// lock keeps two updates of one host apart. The returned function gives it back.
func (u Updater) lock() (func(), error) {
	// Others may see how the last update went, and nothing else that is in here.
	if err := os.MkdirAll(u.State, 0o755); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(u.State, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, errors.New("another update of this host is running")
	}
	return func() { file.Close() }, nil
}

// Plan gets everything a release needs and compares it with what is there. It changes
// nothing on the host but its own directory.
func (u Updater) Plan(ctx context.Context, manifest release.Manifest) (Plan, error) {
	unlock, err := u.lock()
	if err != nil {
		return Plan{}, err
	}
	defer unlock()
	return u.plan(ctx, manifest)
}

func (u Updater) plan(ctx context.Context, manifest release.Manifest) (Plan, error) {
	running, err := u.Running(ctx)
	if err != nil {
		return Plan{}, fmt.Errorf("cannot tell which a4s is installed: %w", err)
	}
	plan := Plan{From: running.String(), To: manifest.Version, manifest: manifest}
	if err := manifest.CheckStep(running); err != nil {
		plan.Problem = err.Error()
		return plan, nil
	}
	parts := manifest.For(runtime.GOOS, runtime.GOARCH)
	if !slices.ContainsFunc(parts, func(part release.Part) bool { return part.Name == "a4s" }) {
		plan.Problem = fmt.Sprintf("%s has no a4s for %s/%s", manifest.Version, runtime.GOOS, runtime.GOARCH)
		return plan, nil
	}
	if plan.setup, err = u.readSetup(ctx); err != nil {
		return plan, err
	}

	cache := filepath.Join(u.State, "cache")
	plan.staged = filepath.Join(u.State, "staged")
	if err := errors.Join(os.MkdirAll(cache, 0o700), os.RemoveAll(plan.staged), os.Mkdir(plan.staged, 0o755)); err != nil {
		return plan, err
	}
	known := u.readInstalled()
	parts = slices.DeleteFunc(parts, func(part release.Part) bool {
		return !u.has(part) || u.unchanged(known.Parts[part.Name], part)
	})
	if err := u.roomFor(parts); err != nil {
		return plan, err
	}
	touched := make(map[string]bool)
	for _, part := range parts {
		if err := u.Source.Fetch(ctx, part, cache, plan.staged); err != nil {
			return plan, err
		}
		change := Change{Part: part.Name, From: known.Parts[part.Name].Version, To: part.Version}
		for _, target := range slices.Sorted(maps.Values(part.Files)) {
			fresh, err := fileSum(filepath.Join(plan.staged, target))
			if err != nil {
				return plan, err
			}
			if present, err := fileSum(filepath.Join(u.Root, target)); err != nil || present != fresh {
				change.Files = append(change.Files, target)
				touched[target] = true
			}
		}
		if len(change.Files) > 0 {
			plan.Changes = append(plan.Changes, change)
		}
	}
	// A new runc, shim or network plugin is used by the next container that starts, so
	// nothing has to be started again for it.
	runs := func(unit string) bool { return slices.Contains(plan.setup.active, unit) }
	if touched["bin/containerd"] && runs(u.Units.Containerd) {
		plan.Restarts = append(plan.Restarts, u.Units.Containerd)
	}
	if touched["bin/caddy"] && runs(u.Units.Gateway) {
		plan.Restarts = append(plan.Restarts, u.Units.Gateway)
	}
	plan.Restarts = append(plan.Restarts, u.Units.Server)
	if plan.setup.node {
		plan.Restarts = append(plan.Restarts, u.Units.Node)
	}
	for _, addOn := range addOns {
		if touched[addOn.file] && runs(addOn.unit) {
			plan.Restarts = append(plan.Restarts, addOn.unit)
		}
	}
	if now, err := u.health(ctx, plan.setup); err == nil {
		plan.Unmet = those(now.goals, false)
	}
	return plan, nil
}

// has says that a part belongs on this host. One that runs containerd from its
// distribution, or no sops, does not get another by an update.
func (u Updater) has(part release.Part) bool {
	for _, target := range part.Files {
		if _, err := os.Stat(filepath.Join(u.Root, target)); err == nil {
			return true
		}
	}
	return false
}

// unchanged says that a part is the one that was installed, and still as it was then.
func (u Updater) unchanged(known installedPart, part release.Part) bool {
	if known.SHA256 != part.SHA256 || len(known.Files) != len(part.Files) {
		return false
	}
	for _, target := range part.Files {
		if sum, err := fileSum(filepath.Join(u.Root, target)); err != nil || sum != known.Files[target] {
			return false
		}
	}
	return true
}

func (u Updater) readInstalled() installed {
	var known installed
	raw, err := os.ReadFile(filepath.Join(u.State, "installed.json"))
	if err == nil {
		err = json.Unmarshal(raw, &known)
	}
	if err != nil {
		// Not knowing costs a download and nothing else.
		return installed{}
	}
	return known
}

func (u Updater) readSetup(ctx context.Context) (setup, error) {
	command, err := u.System.Command(ctx, u.Units.Server)
	if err != nil {
		return setup{}, err
	}
	found := setup{binary: command[0], eventLog: option(command, "event-log"), anchor: option(command, "anchor"),
		metrics: option(command, "metrics"), controllerState: "/var/lib/a4s/controller.json"}
	if found.binary != filepath.Join(u.Root, "bin/a4s") {
		return setup{}, fmt.Errorf("%s starts %s, which is not below %s", u.Units.Server, found.binary, u.Root)
	}
	if found.eventLog == "" {
		return setup{}, fmt.Errorf("%s has no --event-log", u.Units.Server)
	}
	for _, name := range []string{"file", "environment", "workload-policy"} {
		if value := option(command, name); value != "" {
			found.trial = append(found.trial, "--"+name, value)
		}
	}
	if found.user, err = u.System.User(ctx, u.Units.Server); err != nil {
		return setup{}, err
	}
	if command, err := u.System.Command(ctx, u.Units.Node); err == nil {
		found.node = true
		found.gatewayAdmin = option(command, "gateway-admin")
		found.controllerState = cmp.Or(option(command, "controller-state"), found.controllerState)
	}
	units := []string{u.Units.Containerd, u.Units.Gateway, u.Units.Server, u.Units.Node}
	for _, addOn := range addOns {
		units = append(units, addOn.unit)
	}
	for _, unit := range units {
		if u.System.Active(ctx, unit) {
			found.active = append(found.active, unit)
		}
	}
	return found, nil
}

func option(command []string, name string) string {
	for i, word := range command {
		if value, found := strings.CutPrefix(word, "--"+name+"="); found {
			return value
		}
		if word == "--"+name && i+1 < len(command) {
			return command[i+1]
		}
	}
	return ""
}

func (u Updater) health(ctx context.Context, s setup) (health, error) {
	if s.metrics == "" {
		return health{}, fmt.Errorf("%s has no --metrics, so nobody can tell how it is", u.Units.Server)
	}
	raw, err := u.System.Get(ctx, "http://"+s.metrics+"/metrics")
	if err != nil {
		return health{}, err
	}
	return readHealth(raw)
}

// baseline looks at what is well before anything is touched, and at the configuration of the
// gateway, which holds none on a disk.
func (u Updater) baseline(ctx context.Context, s setup) (Baseline, []byte, error) {
	now, err := u.health(ctx, s)
	if err != nil {
		return Baseline{}, nil, err
	}
	before := Baseline{Goals: those(now.goals, true), Nodes: those(now.nodes, true), Routes: those(now.routes, true), Active: s.active}
	if s.gatewayAdmin == "" || !slices.Contains(s.active, u.Units.Gateway) {
		return before, nil, nil
	}
	// It holds what visitors have to log in with.
	if err := localAddress(s.gatewayAdmin); err != nil {
		return before, nil, err
	}
	config, err := u.System.Get(ctx, "http://"+s.gatewayAdmin+"/config/")
	if err != nil {
		return before, nil, fmt.Errorf("ask the gateway for its configuration: %w", err)
	}
	before.Hosts = hostsOf(config)
	return before, config, nil
}

var (
	// ErrWentBack says that the new version did not come through, and that the old one runs
	// again with everything that was well before.
	ErrWentBack = errors.New("went back to the version before")
	// ErrNotBack says that the old one is not as it was, either. That is for a person.
	ErrNotBack = errors.New("the version before is not back as it was")
)

// Apply installs a release. When it returns ErrWentBack, everything is as it was.
func (u Updater) Apply(ctx context.Context, manifest release.Manifest) (Plan, error) {
	unlock, err := u.lock()
	if err != nil {
		return Plan{}, err
	}
	defer unlock()
	if undone, err := u.finish(ctx); err != nil {
		return Plan{}, err
	} else if undone != nil {
		return Plan{}, fmt.Errorf("an update to %s was interrupted, and has been undone now; start it once more if it is still wanted", undone.To)
	}
	status, err := ReadStatus(filepath.Join(u.State, StatusFile))
	if err != nil {
		u.Logger.Warn("starting with a new status", "error", err)
	}
	plan, err := u.apply(ctx, manifest, status.Attempt)
	if err == nil {
		// Somebody decided this, so a version that was held back is not any more.
		err = u.remember(func(status *Status) { status.came(plan.To, u.System.Now()) })
	}
	return plan, err
}

func (u Updater) apply(ctx context.Context, manifest release.Manifest, attempt int) (Plan, error) {
	// Options that somebody changed in the units count from now on.
	if err := u.System.Systemctl(ctx, "daemon-reload"); err != nil {
		return Plan{}, err
	}
	plan, err := u.plan(ctx, manifest)
	if err != nil {
		return plan, err
	}
	if plan.Problem != "" {
		return plan, errors.New(plan.Problem)
	}
	if plan.before, plan.gateway, err = u.baseline(ctx, plan.setup); err != nil {
		return plan, fmt.Errorf("the server that runs cannot be asked, so there would be nothing to compare with: %w", err)
	}
	if err := u.try(ctx, plan); err != nil {
		return plan, fmt.Errorf("%s does not take the history or the options of this host; nothing was changed: %w", plan.To, err)
	}
	u.Logger.Info("update begins", "from", plan.From, "to", plan.To, "restarts", plan.Restarts)

	// From here on an interruption must not leave half of it: whoever asked may be gone, and
	// a host that shuts down finds the record when it is back.
	ctx = context.WithoutCancel(ctx)
	back, err := u.prepareBack(plan, attempt)
	if err != nil {
		return plan, err
	}
	err = u.replace(ctx, plan, back)
	if err == nil {
		err = u.comeThrough(ctx, plan.setup, plan.To, plan.before)
	}
	if err != nil {
		u.Logger.Error("update did not come through", "to", plan.To, "error", err)
		return plan, u.goBack(ctx, back, err)
	}
	return plan, u.settled(plan)
}

// try starts the new version on a copy of the history, as the user that will run it.
func (u Updater) try(ctx context.Context, plan Plan) error {
	directory, err := os.MkdirTemp(u.State, "try-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	history := filepath.Join(directory, "events.log")
	if _, err := u.System.Run(ctx, "", plan.setup.binary, "backup", "--event-log", plan.setup.eventLog, "--out", history); err != nil {
		return fmt.Errorf("copy the event log: %w", err)
	}
	if err := chownAll(directory, plan.setup.user); err != nil {
		return err
	}
	arguments := append([]string{"server", "--event-log", history, "--status"}, plan.setup.trial...)
	_, err = u.System.Run(ctx, plan.setup.user, filepath.Join(plan.staged, "bin/a4s"), arguments...)
	return err
}

// roomFor refuses to begin what the disk has no room for: the parts as they come and
// unpacked, and what is saved for the way back.
func (u Updater) roomFor(parts []release.Part) error {
	var need int64 = 200 << 20
	for _, part := range parts {
		need += 4 * part.Size
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(u.State, &disk); err != nil {
		return err
	}
	if free := int64(disk.Bavail) * int64(disk.Bsize); free < need {
		return fmt.Errorf("an update may need %d MB in %s, and %d MB are free", need>>20, u.State, free>>20)
	}
	return nil
}

// replace puts the new files in place and starts what uses them. The history is copied
// while nobody writes it, right before a version starts that may change its form.
func (u Updater) replace(ctx context.Context, plan Plan, back *wayBack) error {
	if err := u.System.Systemctl(ctx, "stop", u.Units.Server); err != nil {
		return err
	}
	if err := back.saveHistory(plan.setup); err != nil {
		return err
	}
	for _, change := range plan.Changes {
		for _, target := range change.Files {
			if err := install(filepath.Join(plan.staged, target), filepath.Join(u.Root, target)); err != nil {
				return err
			}
		}
	}
	if slices.Contains(plan.Restarts, u.Units.Containerd) {
		if err := u.System.Systemctl(ctx, "restart", u.Units.Containerd); err != nil {
			return err
		}
	}
	if slices.Contains(plan.Restarts, u.Units.Gateway) {
		if err := u.restartGateway(ctx, plan.setup.gatewayAdmin, plan.gateway); err != nil {
			return err
		}
	}
	if err := u.start(ctx, plan.setup.node); err != nil {
		return err
	}
	for _, addOn := range addOns {
		if slices.Contains(plan.Restarts, addOn.unit) {
			if err := u.System.Systemctl(ctx, "restart", addOn.unit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (u Updater) start(ctx context.Context, node bool) error {
	if err := u.System.Systemctl(ctx, "start", u.Units.Server); err != nil {
		return err
	}
	if !node {
		return nil
	}
	return u.System.Systemctl(ctx, "restart", u.Units.Node)
}

// restartGateway gives the gateway its configuration right back. It starts with none, and
// the node would hand it out again only when it is there itself: sites would be away for
// as long as that takes. One that does not take it is no gateway for this host.
func (u Updater) restartGateway(ctx context.Context, admin string, config []byte) error {
	if err := u.System.Systemctl(ctx, "restart", u.Units.Gateway); err != nil {
		return err
	}
	if admin == "" || !json.Valid(config) || string(bytes.TrimSpace(config)) == "null" {
		return nil // it had none
	}
	if err := localAddress(admin); err != nil {
		return err
	}
	var last error
	for range 100 {
		if last = u.System.Post(ctx, "http://"+admin+"/load", config); last == nil {
			return nil
		}
		if err := u.System.Sleep(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("the gateway does not take its configuration back: %w", last)
}

// comeThrough waits until everything that was good before is good again, with this version.
func (u Updater) comeThrough(ctx context.Context, s setup, version string, before Baseline) error {
	begin := u.System.Now()
	deadline := begin.Add(cmp.Or(u.Patience, DefaultPatience))
	for {
		last := u.good(ctx, s, version, before)
		if last == nil && u.System.Now().Sub(begin) >= settle {
			return nil
		}
		if u.System.Now().After(deadline) {
			return cmp.Or(last, errors.New("it took too long"))
		}
		if err := u.System.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

func (u Updater) good(ctx context.Context, s setup, version string, before Baseline) error {
	for _, unit := range before.Active {
		if !u.System.Active(ctx, unit) {
			return fmt.Errorf("%s does not run", unit)
		}
	}
	now, err := u.health(ctx, s)
	if err != nil {
		return err
	}
	if got, err := release.ParseVersion(now.version); err != nil || got.String() != version {
		return fmt.Errorf("the server says it is %q", now.version)
	}
	var hosts []string
	if len(before.Hosts) > 0 {
		config, err := u.System.Get(ctx, "http://"+s.gatewayAdmin+"/config/")
		if err != nil {
			return fmt.Errorf("ask the gateway for its configuration: %w", err)
		}
		hosts = hostsOf(config)
	}
	if lost := before.lost(now, hosts); len(lost) > 0 {
		if len(lost) > 8 {
			lost = append(lost[:8], fmt.Sprintf("and %d more", len(lost)-8))
		}
		return errors.New(strings.Join(lost, ", "))
	}
	return nil
}

// settled remembers what is installed now and lets go of what was only needed for it.
func (u Updater) settled(plan Plan) error {
	known := installed{Version: plan.To, Parts: map[string]installedPart{}}
	for _, part := range plan.manifest.For(runtime.GOOS, runtime.GOARCH) {
		if !u.has(part) {
			continue
		}
		files := make(map[string]string, len(part.Files))
		for _, target := range part.Files {
			sum, err := fileSum(filepath.Join(u.Root, target))
			if err != nil {
				return err
			}
			files[target] = sum
		}
		known.Parts[part.Name] = installedPart{Version: part.Version, SHA256: part.SHA256, Files: files}
	}
	raw, err := json.MarshalIndent(known, "", "  ")
	if err != nil {
		return err
	}
	u.Logger.Info("update done", "from", plan.From, "to", plan.To)
	return errors.Join(
		fsutil.WriteFileAtomic(filepath.Join(u.State, "installed.json"), append(raw, '\n'), 0o600),
		os.Remove(u.recordFile()),
		os.RemoveAll(plan.staged),
		os.RemoveAll(filepath.Join(u.State, "cache")),
		u.pruneBack(),
	)
}

// localAddress refuses to send a configuration anywhere but to this host.
func localAddress(address string) error {
	parsed, err := url.Parse("http://" + address)
	if err != nil {
		return err
	}
	if host := parsed.Hostname(); host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return fmt.Errorf("%s is not this host", address)
	}
	return nil
}
