package update

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"os/user"
	"regexp"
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
	// Get asks an address of this host.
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

// local talks to this host only, so nobody's proxy is asked.
var local = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}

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

// health is what the server says about itself and everything it takes care of.
type health struct {
	version   string
	unmet     map[string]bool
	connected map[string]bool
}

var series = regexp.MustCompile(`^(a4s_goal_met|a4s_node_connected|a4s_build_info)\{[a-z]+="([^"]*)"\} ([01])$`)

func readHealth(metrics []byte) health {
	found := health{unmet: map[string]bool{}, connected: map[string]bool{}}
	lines := bufio.NewScanner(bytes.NewReader(metrics))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		match := series.FindStringSubmatch(lines.Text())
		if match == nil {
			continue
		}
		switch yes := match[3] == "1"; match[1] {
		case "a4s_goal_met":
			if !yes {
				found.unmet[match[2]] = true
			}
		case "a4s_node_connected":
			if yes {
				found.connected[match[2]] = true
			}
		case "a4s_build_info":
			found.version = match[2]
		}
	}
	return found
}

// worse says what was good before and is not now.
func (h health) worse(before health) []string {
	var lost []string
	for goal := range h.unmet {
		if !before.unmet[goal] {
			lost = append(lost, "goal "+goal+" is not met")
		}
	}
	for node := range before.connected {
		if !h.connected[node] {
			lost = append(lost, "node "+node+" is not connected")
		}
	}
	return lost
}
