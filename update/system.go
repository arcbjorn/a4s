package update

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"os/user"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// System is what an update asks of the host. A test has another one.
type System interface {
	// Systemctl runs one verb on some units.
	Systemctl(ctx context.Context, verb string, units ...string) error
	Active(ctx context.Context, unit string) bool
	// Command is the command line in the unit as it is now, and User who runs it.
	Command(ctx context.Context, unit string) ([]string, error)
	User(ctx context.Context, unit string) (string, error)
	// Run runs a program as a user, or as this one if there is none, and returns what it says.
	Run(ctx context.Context, as string, program string, args ...string) (string, error)
	// Get asks an address of this host, or the metrics of another one.
	Get(ctx context.Context, address string) ([]byte, error)
	Post(ctx context.Context, address string, body []byte) error
	// Sleep waits, unless the context ends before.
	Sleep(ctx context.Context, d time.Duration) error
	Now() time.Time
}

// Host is the real one, with systemd.
type Host struct{}

func (Host) Now() time.Time { return time.Now() }

func (Host) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (h Host) Systemctl(ctx context.Context, verb string, units ...string) error {
	_, err := h.Run(ctx, "", "systemctl", append([]string{verb}, units...)...)
	return err
}

func (h Host) Active(ctx context.Context, unit string) bool {
	return h.Systemctl(ctx, "is-active", unit) == nil
}

func (h Host) User(ctx context.Context, unit string) (string, error) {
	return h.Run(ctx, "", "systemctl", "show", unit, "-p", "User", "--value")
}

var argv = regexp.MustCompile(`argv\[\]=(.*?) ; `)

func (h Host) Command(ctx context.Context, unit string) ([]string, error) {
	shown, err := h.Run(ctx, "", "systemctl", "show", unit, "-p", "ExecStart", "--value")
	if err != nil {
		return nil, err
	}
	match := argv.FindStringSubmatch(shown)
	if match == nil {
		return nil, fmt.Errorf("cannot tell what %s starts", unit)
	}
	return strings.Fields(match[1]), nil
}

func (Host) Run(ctx context.Context, as, program string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, program, args...)
	command.Dir = "/"
	if as != "" && as != "root" {
		credential, err := credentialOf(as)
		if err != nil {
			return "", err
		}
		command.SysProcAttr = &syscall.SysProcAttr{Credential: credential}
	}
	var out, problems bytes.Buffer
	command.Stdout, command.Stderr = &out, &problems
	if err := command.Run(); err != nil {
		said := strings.TrimSpace(problems.String())
		if said == "" {
			said = strings.TrimSpace(out.String())
		}
		if len(said) > 2000 {
			said = said[len(said)-2000:]
		}
		return "", fmt.Errorf("%s %s: %w: %s", program, strings.Join(args[:min(1, len(args))], " "), err, said)
	}
	return strings.TrimSpace(out.String()), nil
}

func credentialOf(name string) (*syscall.Credential, error) {
	account, err := user.Lookup(name)
	if err != nil {
		return nil, err
	}
	uid, errUID := strconv.ParseUint(account.Uid, 10, 32)
	gid, errGID := strconv.ParseUint(account.Gid, 10, 32)
	if err := errors.Join(errUID, errGID); err != nil {
		return nil, err
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

// local talks to this host and its neighbours, so nobody's proxy is asked, and nobody sends
// it anywhere else.
var local = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (Host) Get(ctx context.Context, address string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	return ask(request)
}

func (Host) Post(ctx context.Context, address string, body []byte) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	_, err = ask(request)
	return err
}

func ask(request *http.Request) ([]byte, error) {
	response, err := local.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err == nil && response.StatusCode != http.StatusOK {
		err = fmt.Errorf("%s answers %s", request.URL, response.Status)
	}
	return raw, err
}

// Baseline is what was good at some moment, and has to be good again after an update or a way
// back. It names what it has seen: something that is not reported any more is not well.
type Baseline struct {
	// Goals were met, Nodes connected, and Routes answered.
	Goals  []string `json:"goals,omitempty"`
	Nodes  []string `json:"nodes,omitempty"`
	Routes []string `json:"routes,omitempty"`
	// Hosts are the names that the gateway had a configuration for.
	Hosts []string `json:"hosts,omitempty"`
	// Active are the services that ran.
	Active []string `json:"active,omitempty"`
}

// health is what the server says about itself and everything it takes care of.
type health struct {
	version string
	// goals, nodes and routes are all that are reported, and whether each is well.
	goals, nodes, routes map[string]bool
	plain                map[string]float64
}

var (
	series = regexp.MustCompile(`^(a4s_goal_met|a4s_node_connected|a4s_route_verified|a4s_build_info)\{[a-z]+="([^"]*)"\} ([01])$`)
	gauge  = regexp.MustCompile(`^(a4s_update_[a-z_]+) (\S+)$`)
)

func readHealth(metrics []byte) (health, error) {
	found := health{goals: map[string]bool{}, nodes: map[string]bool{}, routes: map[string]bool{}, plain: map[string]float64{}}
	if len(metrics) == 0 || metrics[len(metrics)-1] != '\n' {
		return found, errors.New("the metrics of the server are cut off")
	}
	lines := bufio.NewScanner(bytes.NewReader(metrics))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		if match := gauge.FindStringSubmatch(lines.Text()); match != nil {
			if value, err := strconv.ParseFloat(match[2], 64); err == nil {
				found.plain[match[1]] = value
			}
			continue
		}
		match := series.FindStringSubmatch(lines.Text())
		if match == nil {
			continue
		}
		switch yes := match[3] == "1"; match[1] {
		case "a4s_goal_met":
			found.goals[match[2]] = yes
		case "a4s_node_connected":
			found.nodes[match[2]] = yes
		case "a4s_route_verified":
			found.routes[match[2]] = yes
		case "a4s_build_info":
			found.version = match[2]
		}
	}
	if err := lines.Err(); err != nil {
		return found, fmt.Errorf("read the metrics of the server: %w", err)
	}
	if found.version == "" {
		return found, errors.New("the server does not say which version it is")
	}
	return found, nil
}

func those(reported map[string]bool, well bool) []string {
	var names []string
	for name, is := range reported {
		if is == well {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// lost says what was well before and is not now.
func (b Baseline) lost(now health, hosts []string) []string {
	var lost []string
	check := func(names []string, reported map[string]bool, what, wrong string) {
		for _, name := range names {
			switch well, known := reported[name]; {
			case !known:
				lost = append(lost, what+" "+name+" is not reported")
			case !well:
				lost = append(lost, what+" "+name+" "+wrong)
			}
		}
	}
	check(b.Goals, now.goals, "goal", "is not met")
	check(b.Nodes, now.nodes, "node", "is not connected")
	check(b.Routes, now.routes, "route", "does not answer")
	for _, host := range b.Hosts {
		if !slices.Contains(hosts, host) {
			lost = append(lost, "the gateway does not know "+host)
		}
	}
	return lost
}

// without leaves out what is not reported any more: it was taken away on purpose.
func (b Baseline) without(now health, hosts []string) Baseline {
	still := func(names []string, reported map[string]bool) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool { _, known := reported[name]; return !known })
	}
	b.Goals, b.Nodes, b.Routes = still(b.Goals, now.goals), still(b.Nodes, now.nodes), still(b.Routes, now.routes)
	if len(hosts) > 0 {
		b.Hosts = slices.DeleteFunc(slices.Clone(b.Hosts), func(name string) bool { return !slices.Contains(hosts, name) })
	}
	return b
}

// hostsOf collects the names that a configuration of the gateway has routes for.
func hostsOf(config []byte) []string {
	var document any
	if json.Unmarshal(config, &document) != nil {
		return nil
	}
	found := make(map[string]bool)
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for name, inner := range typed {
				if names, is := inner.([]any); is && name == "host" {
					for _, each := range names {
						if text, is := each.(string); is {
							found[text] = true
						}
					}
				}
				walk(inner)
			}
		case []any:
			for _, inner := range typed {
				walk(inner)
			}
		}
	}
	walk(document)
	return slices.Sorted(maps.Keys(found))
}
