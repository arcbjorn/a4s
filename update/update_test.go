package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/release"
)

// host is a machine on which a program is a file with its version in it.
type host struct {
	t       *testing.T
	root    string
	log     string
	now     time.Time
	calls   []string
	running map[string]bool
	server  string // what the running server was started from
	gateway string
	unmet   map[string][]string // the goals that a version does not get met
	refuses string              // the version that does not read the history
	dies    int                 // the call at which the power goes, counted from one
	posted  []string
	// silent goals are not reported by a version, and a gateway that is deaf takes nothing.
	silent map[string][]string
	mute   string // the version whose server does not answer
	deaf   bool
	// other is what the metrics of the host say that goes first.
	other string
}

type powerCut struct{}

func (h *host) read(name string) string {
	h.t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(raw)
}

func (h *host) called(call string) {
	h.calls = append(h.calls, call)
	if h.dies > 0 && len(h.calls) == h.dies {
		panic(powerCut{})
	}
}

func (h *host) Systemctl(_ context.Context, verb string, units ...string) error {
	h.called(verb + " " + strings.Join(units, " "))
	for _, unit := range units {
		switch verb {
		case "stop":
			h.running[unit] = false
		case "start", "restart":
			h.running[unit] = true
			if unit == "a4s-server" {
				h.server = h.read(filepath.Join(h.root, "bin/a4s"))
				// A version writes its own form into the history.
				if err := os.WriteFile(h.log, []byte("history of "+h.server), 0o600); err != nil {
					h.t.Fatal(err)
				}
			}
			if unit == "a4s-caddy" {
				h.gateway = "null"
			}
		}
	}
	return nil
}

func (h *host) Active(_ context.Context, unit string) bool { return h.running[unit] }

func (h *host) Command(_ context.Context, unit string) ([]string, error) {
	switch unit {
	case "a4s-server":
		return []string{filepath.Join(h.root, "bin/a4s"), "server", "--event-log", h.log, "--metrics", "127.0.0.1:1",
			"--environment=test"}, nil
	case "a4s-node":
		return []string{filepath.Join(h.root, "bin/a4s"), "node", "--gateway-admin", "127.0.0.1:2",
			"--controller-state", h.log + ".controller"}, nil
	}
	return nil, errors.New("no such unit")
}

func (h *host) User(context.Context, string) (string, error) { return "", nil }

func (h *host) Run(_ context.Context, _, program string, args ...string) (string, error) {
	h.called(filepath.Base(program) + " " + args[0])
	switch args[0] {
	case "version":
		return h.read(program), nil
	case "backup":
		return "", os.WriteFile(args[4], []byte(h.read(h.log)), 0o600)
	case "server":
		if h.read(program) == h.refuses {
			return "", errors.New("the history is not for me")
		}
		if !slices.Contains(args, "--environment") {
			h.t.Error("the trial does not have the options of the unit")
		}
		return "", nil
	}
	return "", fmt.Errorf("unexpected %s %v", program, args)
}

func (h *host) Get(_ context.Context, address string) ([]byte, error) {
	switch address {
	case "http://127.0.0.1:1/metrics":
		if !h.running["a4s-server"] || h.server == h.mute {
			return nil, errors.New("refused")
		}
		var out strings.Builder
		fmt.Fprintf(&out, "a4s_build_info{version=\"%s+0123456789ab\"} 1\na4s_node_connected{node=\"one\"} 1\n", strings.TrimPrefix(h.server, "v"))
		for _, goal := range []string{"web", "db"} {
			if slices.Contains(h.silent[h.server], goal) {
				continue
			}
			met := 1
			if slices.Contains(h.unmet[h.server], goal) {
				met = 0
			}
			fmt.Fprintf(&out, "a4s_goal_met{goal=%q} %d\n", goal, met)
		}
		return []byte(out.String()), nil
	case "http://127.0.0.1:2/config/":
		return []byte(h.gateway), nil
	case "http://other/metrics":
		if h.other == "" {
			return nil, errors.New("refused")
		}
		return []byte(h.other), nil
	}
	return nil, errors.New("unexpected address " + address)
}

func (h *host) Post(_ context.Context, address string, body []byte) error {
	h.posted = append(h.posted, address)
	if h.deaf {
		return errors.New("not today")
	}
	h.gateway = string(body)
	return nil
}

func (h *host) Sleep(_ context.Context, d time.Duration) error {
	h.now = h.now.Add(d)
	return nil
}

func (h *host) Now() time.Time { return h.now }

// world is a host, a place with releases, and a wish.
type world struct {
	*host
	updater Updater
	wanted  string
	// files are what the place with the releases answers.
	files map[string][]byte
	key   ed25519.PrivateKey
	url   string
	asked []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	directory := t.TempDir()
	w := &world{
		host: &host{t: t, root: filepath.Join(directory, "root"), log: filepath.Join(directory, "events.log"),
			now:     time.Date(2026, 1, 7, 3, 0, 0, 0, time.UTC),
			running: map[string]bool{"a4s-server": true, "a4s-node": true, "a4s-containerd": true, "a4s-caddy": true},
			unmet:   map[string][]string{}, silent: map[string][]string{}, server: "v0.2.0", gateway: sites},
		wanted: filepath.Join(directory, "wanted.json"), files: map[string][]byte{},
		key: ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize)),
	}
	place := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
		w.asked = append(w.asked, request.URL.Path)
		content, found := w.files[request.URL.Path]
		if !found {
			http.NotFound(out, request)
			return
		}
		_, _ = out.Write(content)
	}))
	t.Cleanup(place.Close)
	w.url = place.URL
	w.updater = Updater{Root: w.root, State: filepath.Join(directory, "state"), Units: DefaultUnits, System: w.host,
		Source: Source{Base: place.URL, Client: place.Client(), Keys: release.Keys{"test": w.key.Public().(ed25519.PublicKey)}},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w.put("bin/a4s", "v0.2.0")
	w.put("bin/caddy", "caddy 1")
	w.put("bin/runc", "runc 1")
	w.put("bin/containerd", "containerd 1")
	if err := os.WriteFile(w.log, []byte("history of v0.2.0"), 0o600); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) put(target, content string) {
	w.t.Helper()
	name := filepath.Join(w.root, target)
	if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o755), os.WriteFile(name, []byte(content), 0o755)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) installed() string {
	w.t.Helper()
	var files []string
	err := filepath.WalkDir(w.root, func(name string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, filepath.Base(name)+"="+w.read(name))
		}
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return strings.Join(files, " ")
}

// publish makes a release with these programs. Those of containerd are in an archive.
func (w *world) publish(version string, newest bool, programs map[string]string) release.Manifest {
	w.t.Helper()
	manifest := release.Manifest{APIVersion: release.APIVersion, Version: version, Commit: strings.Repeat("ab", 20), Date: "2026-01-02T03:04:05Z"}
	programs["a4s"] = version
	for name, content := range programs {
		part := release.Part{Name: name, Version: "v1.0.0", OS: runtime.GOOS, Arch: runtime.GOARCH, Files: map[string]string{".": "bin/" + name}}
		body := []byte(content)
		if name == "containerd" {
			part.Files = map[string]string{"bin/containerd": "bin/containerd", "bin/shim": "bin/shim"}
			body = archive(w.t, map[string]string{"bin/other": "no", "bin/containerd": content, "bin/shim": "shim"})
		}
		sum := sha256.Sum256(body)
		part.SHA256, part.Size = hex.EncodeToString(sum[:]), int64(len(body))
		part.URL = w.url + "/files/" + version + "/" + name
		w.files["/files/"+version+"/"+name] = body
		manifest.Parts = append(manifest.Parts, part)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		w.t.Fatal(err)
	}
	signature, err := release.Sign(raw, "test", w.key)
	if err != nil {
		w.t.Fatal(err)
	}
	sealed, err := release.Seal(raw, []release.Signature{signature}, w.updater.Source.Keys)
	if err != nil {
		w.t.Fatal(err)
	}
	w.files["/download/"+version+"/release.dsse"] = sealed
	if newest {
		w.files["/latest/download/release.dsse"] = sealed
	}
	return manifest
}

func archive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	zipped := gzip.NewWriter(&out)
	packed := tar.NewWriter(zipped)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		content := files[name]
		if err := packed.WriteHeader(&tar.Header{Name: "./" + name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(packed, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(packed.Close(), zipped.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func (w *world) want(text string) {
	w.t.Helper()
	if err := os.WriteFile(w.wanted, []byte(text), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) run() (Status, error) {
	w.t.Helper()
	w.calls = nil
	err := w.updater.Run(context.Background(), w.wanted)
	status, readErr := ReadStatus(filepath.Join(w.updater.State, StatusFile))
	if readErr != nil {
		w.t.Fatal(readErr)
	}
	return status, err
}

// sites is what the gateway has. It holds none of that on a disk.
const sites = `{"apps":{"http":{"servers":{"one":{"routes":[{"match":[{"host":["web.example"]}]}]}}}}}`

const asBefore = "a4s=v0.2.0 caddy=caddy 1 containerd=containerd 1 runc=runc 1"

func (w *world) isAsBefore() {
	w.t.Helper()
	if got := w.installed(); got != asBefore {
		w.t.Errorf("installed is %q", got)
	}
	if got := w.read(w.log); got != "history of v0.2.0" {
		w.t.Errorf("the log is %q", got)
	}
	for unit, runs := range w.running {
		if !runs {
			w.t.Errorf("%s does not run", unit)
		}
	}
	if w.server != "v0.2.0" {
		w.t.Errorf("the server is %s", w.server)
	}
	if w.gateway != sites {
		w.t.Errorf("the gateway has %s", w.gateway)
	}
	if _, err := os.Stat(w.updater.recordFile()); !errors.Is(err, os.ErrNotExist) {
		w.t.Errorf("there is still a record of an update: %v", err)
	}
}

func TestAnUpdateThatComesThrough(t *testing.T) {
	w := newWorld(t)
	w.publish("v0.2.1", true, map[string]string{"caddy": "caddy 2", "runc": "runc 1", "containerd": "containerd 2", "sops": "not here"})
	w.want(`{"version":"v0.2.1"}`)
	w.unmet["v0.2.0"] = []string{"db"} // it was not met before, so it need not be after
	w.unmet["v0.2.1"] = []string{"db"}

	status, err := w.run()
	if err != nil {
		t.Fatal(err)
	}
	if status.Running != "v0.2.1" || status.Pending != "" || status.UpdatedAt.IsZero() {
		t.Errorf("status %+v", status)
	}
	if got := w.installed(); got != "a4s=v0.2.1 caddy=caddy 2 containerd=containerd 2 runc=runc 1 shim=shim" {
		t.Errorf("installed is %q", got)
	}
	want := []string{"stop a4s-server", "restart a4s-containerd", "restart a4s-caddy", "start a4s-server", "restart a4s-node"}
	var got []string
	for _, call := range w.calls {
		if strings.Contains(call, "a4s-") {
			got = append(got, call)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("the services: %v", got)
	}
	if w.gateway != sites {
		t.Errorf("the gateway has %s", w.gateway)
	}

	// Nothing is left to do, and nobody is asked for it.
	w.asked = nil
	status, err = w.run()
	if err != nil || status.Pending != "" || len(w.asked) > 0 || slices.Contains(w.calls, "stop a4s-server") {
		t.Errorf("again: %v, %+v, asked %v, called %v", err, status, w.asked, w.calls)
	}

	// The next one gets only what is new.
	w.publish("v0.2.2", true, map[string]string{"caddy": "caddy 2", "runc": "runc 1", "containerd": "containerd 2"})
	w.want(`{"version":"v0.2.2"}`)
	if _, err = w.run(); err != nil {
		t.Fatal(err)
	}
	for _, path := range w.asked {
		if strings.HasPrefix(path, "/files/") && !strings.HasSuffix(path, "/a4s") {
			t.Errorf("it downloaded %s once more", path)
		}
	}
	if slices.Contains(w.calls, "restart a4s-caddy") {
		t.Error("it restarted a gateway that stays the same")
	}

	from, to, err := w.updater.Rollback(context.Background())
	if err != nil || from != "v0.2.2" || to != "v0.2.1" {
		t.Fatalf("back from %s to %s: %v", from, to, err)
	}
	if got := w.read(w.log); got != "history of v0.2.1" {
		t.Errorf("the log is %q", got)
	}
	if _, to, err = w.updater.Rollback(context.Background()); err != nil || to != "v0.2.0" {
		t.Fatalf("back to %s: %v", to, err)
	}
	if got := w.installed(); got != asBefore {
		t.Errorf("installed is %q", got)
	}
	if _, _, err = w.updater.Rollback(context.Background()); err == nil {
		t.Error("it went back further than it came")
	}
}

func TestAnUpdateThatDoesNotComeThroughGoesBack(t *testing.T) {
	w := newWorld(t)
	w.publish("v0.2.1", true, map[string]string{"caddy": "caddy 2", "containerd": "containerd 2"})
	w.want(`{"version":"v0.2.1"}`)
	w.unmet["v0.2.1"] = []string{"web"}

	status, err := w.run()
	if !errors.Is(err, ErrWentBack) || !strings.Contains(err.Error(), "goal web is not met") {
		t.Fatalf("err %v", err)
	}
	w.isAsBefore()
	if status.Failed == nil || status.Failed.Version != "v0.2.1" || status.Running != "v0.2.0" {
		t.Errorf("status %+v", status)
	}

	// It is left alone until somebody raises the attempt.
	status, err = w.run()
	if err != nil || status.Pending == "" || slices.Contains(w.calls, "stop a4s-server") {
		t.Errorf("again: %v, %+v, %v", err, status, w.calls)
	}
	delete(w.unmet, "v0.2.1")
	w.want(`{"version":"v0.2.1","attempt":1}`)
	if status, err = w.run(); err != nil || status.Running != "v0.2.1" || status.Failed != nil {
		t.Errorf("with another attempt: %v, %+v", err, status)
	}
}

func TestNothingIsTouchedWhenTheTrialFails(t *testing.T) {
	w := newWorld(t)
	w.publish("v0.2.1", true, map[string]string{})
	w.want(`{"version":"v0.2.1"}`)
	w.refuses = "v0.2.1"
	if _, err := w.run(); err == nil || errors.Is(err, ErrWentBack) {
		t.Fatalf("err %v", err)
	}
	w.isAsBefore()
	if slices.Contains(w.calls, "stop a4s-server") {
		t.Error("the server was stopped")
	}
}

// The power goes at every single call to the host, and the next run puts it right.
func TestAnInterruptedUpdateIsUndone(t *testing.T) {
	t.Run("forward", func(t *testing.T) { interruptEverywhere(t, nil) })
	t.Run("on the way back", func(t *testing.T) { interruptEverywhere(t, []string{"web"}) })
}

func interruptEverywhere(t *testing.T, unmet []string) {
	for at := 1; ; at++ {
		w := newWorld(t)
		w.unmet["v0.2.1"] = unmet
		w.publish("v0.2.1", true, map[string]string{"caddy": "caddy 2", "containerd": "containerd 2"})
		w.want(`{"version":"v0.2.1"}`)
		w.dies = at
		if !dies(t, func() { _, _ = w.run() }) {
			if at < 10 {
				t.Fatalf("only %d calls", at)
			}
			return
		}
		w.dies = 0
		// The host comes up with whatever is there.
		for unit := range w.running {
			_ = w.Systemctl(context.Background(), "start", unit)
		}
		w.gateway = sites
		interrupted := false
		if _, err := os.Stat(w.updater.recordFile()); err == nil {
			interrupted = true
		}
		if err := os.Remove(w.wanted); err != nil {
			t.Fatal(err)
		}
		if _, err := w.run(); err != nil {
			t.Fatalf("after call %d: %v", at, err)
		}
		if interrupted || w.installed() == asBefore {
			w.isAsBefore()
		}
		if t.Failed() {
			t.Fatalf("the power went at call %d", at)
		}
	}
}

func dies(t *testing.T, f func()) (died bool) {
	t.Helper()
	defer func() {
		if cause := recover(); cause != nil {
			if _, ok := cause.(powerCut); !ok {
				panic(cause)
			}
			died = true
		}
	}()
	f()
	return false
}

func TestWhatIsNotTheReleaseIsRefused(t *testing.T) {
	for name, change := range map[string]func(*world){
		"another program":     func(w *world) { w.files["/files/v0.2.1/a4s"] = []byte("v0.2.6") },
		"a longer program":    func(w *world) { w.files["/files/v0.2.1/a4s"] = []byte("v0.2.1 and more") },
		"no program":          func(w *world) { delete(w.files, "/files/v0.2.1/a4s") },
		"no release":          func(w *world) { delete(w.files, "/download/v0.2.1/release.dsse") },
		"a page":              func(w *world) { w.files["/download/v0.2.1/release.dsse"] = []byte("<html>") },
		"another release":     func(w *world) { w.files["/download/v0.2.1/release.dsse"] = w.files["/download/v0.2.2/release.dsse"] },
		"a key nobody knows":  func(w *world) { w.updater.Source.Keys = release.Keys{} },
		"a missing component": func(w *world) { w.files["/files/v0.2.1/containerd"] = archive(w.t, map[string]string{"x": "y"}) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.publish("v0.2.2", false, map[string]string{})
			w.publish("v0.2.1", true, map[string]string{"containerd": "containerd 2"})
			w.want(`{"version":"v0.2.1"}`)
			change(w)
			if status, err := w.run(); err == nil || status.Pending == "" {
				t.Errorf("err %v, status %+v", err, status)
			}
			w.isAsBefore()
		})
	}
}

func TestWishesThatWait(t *testing.T) {
	for name, test := range map[string]struct {
		wish, pending string
		fails         bool
	}{
		"older":             {wish: `{"version":"v0.1.0"}`, pending: "is older than v0.2.0"},
		"the same":          {wish: `{"version":"v0.2.0"}`},
		"outside of window": {wish: `{"version":"v0.2.1","window":{"start":"04:00","end":"05:00"}}`, pending: "waits for the window"},
		"another day":       {wish: `{"version":"v0.2.1","window":{"days":["thu"],"start":"02:00","end":"05:00"}}`, pending: "waits for the window"},
		"too far":           {wish: `{"version":"v0.4.0"}`, pending: "one minor version at a time", fails: true},
		"not a wish":        {wish: `{"version":"../../x"}`, pending: "is not a version", fails: true},
		"something else":    {wish: `{"version":"v0.2.1","url":"https://example.com"}`, pending: "unknown field", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.publish("v0.4.0", false, map[string]string{})
			w.publish("v0.2.1", true, map[string]string{})
			w.want(test.wish)
			status, err := w.run()
			if (err != nil) != test.fails {
				t.Errorf("err %v", err)
			}
			if test.pending == "" && status.Pending != "" || !strings.Contains(status.Pending, test.pending) {
				t.Errorf("pending is %q", status.Pending)
			}
			w.isAsBefore()
		})
	}
}

func TestAChannelFollowsTheNewestRelease(t *testing.T) {
	w := newWorld(t)
	w.publish("v0.3.0", true, map[string]string{})
	w.want(`{"channel":"stable","window":{"days":["wed"],"start":"02:00","end":"04:00"}}`)
	status, err := w.run()
	if err != nil || status.Running != "v0.3.0" || status.Wanted != "v0.3.0" {
		t.Fatalf("%v, %+v", err, status)
	}
	// An older release is held up as the newest one.
	w.publish("v0.2.9", true, map[string]string{})
	if status, err = w.run(); err == nil || status.Newest != "v0.3.0" {
		t.Errorf("%v, %+v", err, status)
	}
}

func TestAHostWithoutAWishOnlyLooks(t *testing.T) {
	w := newWorld(t)
	w.publish("v0.3.0", true, map[string]string{})
	status, err := w.run()
	if err != nil || status.Newest != "v0.3.0" || status.Wanted != "" {
		t.Fatalf("%v, %+v", err, status)
	}
	w.isAsBefore()
	w.asked = nil
	if _, err = w.run(); err != nil || len(w.asked) > 0 {
		t.Errorf("%v, asked %v", err, w.asked)
	}
	w.now = w.now.Add(25 * time.Hour)
	if _, err = w.run(); err != nil || len(w.asked) != 1 {
		t.Errorf("a day later: %v, asked %v", err, w.asked)
	}
}

func TestAWishIsReadWithoutTrust(t *testing.T) {
	directory := t.TempDir()
	secret, link, pipe := filepath.Join(directory, "secret"), filepath.Join(directory, "link"), filepath.Join(directory, "pipe")
	if err := errors.Join(os.WriteFile(secret, []byte("x"), 0o600), os.Symlink(secret, link), syscall.Mkfifo(pipe, 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{link, pipe, directory} {
		if _, err := readUntrusted(name); err == nil {
			t.Errorf("%s was read", filepath.Base(name))
		}
	}
}

func TestTwoUpdatesDoNotRunAtOnce(t *testing.T) {
	w := newWorld(t)
	unlock, err := w.updater.lock()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.updater.Run(context.Background(), w.wanted); err == nil {
		t.Error("a second one ran")
	}
	unlock()
	w.publish("v0.2.1", true, map[string]string{})
	if err := w.updater.Run(context.Background(), w.wanted); err != nil {
		t.Error(err)
	}
}

func TestFetchingForANewHost(t *testing.T) {
	w := newWorld(t)
	manifest := w.publish("v0.2.1", true, map[string]string{"containerd": "containerd 2", "sops": "sops 1"})
	into := t.TempDir()
	if err := w.updater.Source.FetchAll(context.Background(), manifest, "", into); err != nil {
		t.Fatal(err)
	}
	w.root = into
	if got := w.installed(); got != "a4s=v0.2.1 containerd=containerd 2 shim=shim sops=sops 1" {
		t.Errorf("got %q", got)
	}
}

func TestWindowsOverMidnight(t *testing.T) {
	window := &Window{Days: []string{"fri"}, Start: "23:00", End: "02:00"}
	for at, open := range map[string]bool{
		"2026-01-09T22:59:00Z": false, "2026-01-09T23:00:00Z": true, "2026-01-10T01:59:00Z": true,
		"2026-01-10T02:00:00Z": false, "2026-01-10T23:30:00Z": false, "2026-01-09T01:00:00Z": false,
	} {
		when, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		if window.Open(when) != open {
			t.Errorf("%s: open is %v", at, !open)
		}
	}
	if !(*Window)(nil).Open(time.Now()) {
		t.Error("no window is closed")
	}
}
