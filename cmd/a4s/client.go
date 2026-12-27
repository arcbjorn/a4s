package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/internal/operator"
	"github.com/arcbjorn/a4s/server"
	"github.com/arcbjorn/a4s/source"
)

// operatorClient signs and issues requests against a remote control plane.
type operatorClient struct{ *operator.Client }

func newOperatorClient(address, keyID, issuedBy string, key ed25519.PrivateKey) *operatorClient {
	return &operatorClient{operator.New(address, keyID, issuedBy, key)}
}

func (c *operatorClient) do(method, path string, body any) ([]byte, error) {
	return c.Do(method, path, body)
}

// clientFlags registers the connection flags shared by every remote command.
type clientFlags struct {
	address  *string
	keyID    *string
	issuedBy *string
	keyPath  *string
}

func registerClientFlags(flags *flag.FlagSet) clientFlags {
	return clientFlags{
		address:  flags.String("server", "", "operator API `address`, such as http://127.0.0.1:7480"),
		keyID:    flags.String("key-id", "", "`name` of the operator key on the server"),
		issuedBy: flags.String("operator", "", "operator `name` for the event log (default: the key name)"),
		keyPath:  flags.String("operator-key", "", "`file` with the private operator key"),
	}
}

// fill takes what no flag said from the settings.
func (f clientFlags) fill() error {
	known, err := loadSettings()
	if err != nil {
		return err
	}
	for flag, setting := range map[*string]string{
		f.address: known.Server, f.keyID: known.KeyID, f.issuedBy: known.Operator, f.keyPath: known.OperatorKey,
	} {
		if *flag == "" {
			*flag = setting
		}
	}
	return nil
}

func (f clientFlags) client() (*operatorClient, error) {
	if err := f.fill(); err != nil {
		return nil, err
	}
	if *f.address == "" || *f.keyID == "" || *f.keyPath == "" {
		return nil, fmt.Errorf("which server, and as whom? Give --server, --key-id and --operator-key, "+
			"or put server, key_id and operator_key into %s", strings.Join(settingsFiles(), " or "))
	}
	key, err := loadPrivateKey(*f.keyPath)
	if errors.Is(err, fs.ErrPermission) {
		return nil, fmt.Errorf("%w; the operator key of a host belongs to root, so try it with sudo", err)
	}
	if err != nil {
		return nil, err
	}
	issuedBy := *f.issuedBy
	if issuedBy == "" {
		// The key id is a reasonable default principal: it already names who is
		// acting, and requiring a second name for the common case is friction
		// without added accountability.
		issuedBy = *f.keyID
	}
	return newOperatorClient(*f.address, *f.keyID, issuedBy, key), nil
}

// submit sends a goal to a running control plane.
func (c *cli) submit(args []string) error {
	flags := c.flagSet("submit")
	connection := registerClientFlags(flags)
	file := flags.String("file", "", "goal or scenario to submit")
	wait := flags.Bool("wait", false, "wait until the goal is met")
	timeout := flags.Duration("timeout", 5*time.Minute, "maximum time to wait")
	if err := parse(flags, args, "file"); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("file is required")
	}
	client, err := connection.client()
	if err != nil {
		return err
	}

	written, err := readGoal(*file)
	if err != nil {
		return err
	}
	read := beside(*file)
	goal, err := written.Inlined(read)
	if err != nil {
		return err
	}
	// The encrypted files first: a goal whose secret is not there is not accepted.
	for _, name := range encryptedBeside(written) {
		content, err := read(name)
		if err != nil {
			return err
		}
		if _, err := uploadSecret(client, name, content); err != nil {
			return err
		}
	}
	if _, err := client.do(http.MethodPost, "/v1/goals", goal); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "submitted goal %s\n", goal.ID)
	if !*wait {
		return nil
	}
	ctx, stop := signalContext()
	defer stop()
	return c.awaitGoal(ctx, client, goal.ID, *timeout, 250*time.Millisecond)
}

// withdraw stops a running control plane from driving a goal.
func (c *cli) withdraw(args []string) error {
	goal, _, err := c.end("withdraw", args)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "goal %s is withdrawn; its workloads keep running\n", goal)
	return nil
}

// remove has a running control plane take away what a goal has running.
func (c *cli) remove(args []string) error {
	goal, answer, err := c.end("remove", args)
	if err != nil {
		return err
	}
	var removed server.RemovedGoal
	if err := json.Unmarshal(answer, &removed); err != nil {
		return fmt.Errorf("decode answer: %w", err)
	}
	fmt.Fprintf(c.stdout, "goal %s is being removed: its route, then its copies; its volumes stay\n", goal)
	if removed.InRepository {
		fmt.Fprintln(c.stdout, "its file is still in the repository and brings it back with the next commit; delete that too")
	}
	return nil
}

// end sends one of the two decisions that end a goal.
func (c *cli) end(how string, args []string) (string, []byte, error) {
	flags := c.flagSet(how)
	connection := registerClientFlags(flags)
	goal := flags.String("goal", "", "goal to "+how)
	reason := flags.String("reason", "", "reason, recorded in the event log")
	if err := parse(flags, args, "goal"); err != nil {
		return "", nil, err
	}
	if *goal == "" {
		return "", nil, fmt.Errorf("goal is required")
	}
	client, err := connection.client()
	if err != nil {
		return "", nil, err
	}
	var body any
	if *reason != "" {
		body = map[string]string{"reason": *reason}
	}
	answer, err := client.do(http.MethodPost, "/v1/goals/"+url.PathEscape(*goal)+"/"+how, body)
	return *goal, answer, err
}

// loadGoal reads a goal together with the files that it names.
func loadGoal(path string) (control.Goal, error) {
	goal, err := readGoal(path)
	if err != nil {
		return control.Goal{}, err
	}
	return goal.Inlined(beside(path))
}

// readGoal reads a goal as it is written, from either a full scenario document or a bare goal,
// so the same example files used for simulation can be submitted to a server.
func readGoal(path string) (control.Goal, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return control.Goal{}, fmt.Errorf("read goal: %w", err)
	}
	var scenario struct {
		Goal json.RawMessage `json:"goal"`
	}
	if err := json.Unmarshal(raw, &scenario); err == nil && len(scenario.Goal) > 0 {
		raw = scenario.Goal
	}
	// As strict as a goal from git: a field with a typing mistake would be left out silently.
	goal, err := source.DecodeGoal(raw)
	if err != nil {
		return control.Goal{}, fmt.Errorf("%s: %w", path, err)
	}
	return goal, nil
}

// beside reads the files that a goal document names, see control.Goal.Inlined.
func beside(document string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		return os.ReadFile(filepath.Join(filepath.Dir(document), filepath.FromSlash(name)))
	}
}

// status reports what a running control plane currently holds.
func (c *cli) status(args []string) error {
	flags := c.flagSet("status")
	connection := registerClientFlags(flags)
	goalID := flags.String("goal", "", "show only this goal")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if err := parse(flags, args, "goal"); err != nil {
		return err
	}
	client, err := connection.client()
	if err != nil {
		return err
	}
	if *goalID != "" {
		return c.goalStatus(client, *goalID, *jsonOutput)
	}
	answer, err := client.do(http.MethodGet, "/v1/status", nil)
	if err != nil {
		return err
	}
	if *jsonOutput {
		fmt.Fprint(c.stdout, string(answer))
		return nil
	}
	var reported server.Status
	if err := json.Unmarshal(answer, &reported); err != nil {
		return fmt.Errorf("decode status: %w", err)
	}
	if err := c.goalTable(client); err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "revision %d from %d events: %d goals, %d nodes, %d allocations, %d routes\n",
		reported.Revision, reported.Events, reported.Goals,
		reported.Nodes, reported.Allocations, reported.Routes)
	if missing := reported.Nodes - reported.Connected; missing > 0 {
		fmt.Fprintf(c.stdout, "not connected: %d of %d nodes; what runs there goes on, and nothing new is started\n", missing, reported.Nodes)
	}
	if reported.Suspended > 0 {
		fmt.Fprintf(c.stdout, "suspended: %d recorded goals are no longer valid; the server log names them\n",
			reported.Suspended)
	}
	// Printed only when a safeguard is actually holding something back. A line
	// of zeroes on every healthy cluster would train an operator to skip the
	// one line that explains a stalled one.
	if reported.Cordoned > 0 || reported.BackingOff > 0 || reported.Disruptions > 0 {
		fmt.Fprintf(c.stdout, "holding back: %d/%d nodes schedulable, %d targets in backoff, %d recent disruptions\n",
			reported.Schedulable, reported.Nodes, reported.BackingOff, reported.Disruptions)
	}
	if reported.Abandoned > 0 {
		fmt.Fprintf(c.stdout, "abandoned: %d replaced copies may still run on nodes that were lost; "+
			"they are removed when their node returns\n", reported.Abandoned)
	}
	return nil
}

// remoteEvents queries history from a running server.
func (c *cli) remoteEvents(args []string) error {
	flags := c.flagSet("events")
	connection := registerClientFlags(flags)
	goalID := flags.String("goal", "", "restrict to one goal")
	target := flags.String("target", "", "restrict to one allocation or route")
	kind := flags.String("kind", "", "restrict to one event type")
	since := flags.Duration("since", 0, "only events within this window")
	until := flags.Duration("until", 0, "only events older than this")
	limit := flags.Int("limit", 0, "return at most this many events")
	if err := flags.Parse(args); err != nil {
		return err
	}
	client, err := connection.client()
	if err != nil {
		return err
	}

	query := url.Values{}
	for name, value := range map[string]string{
		"goal": *goalID, "target": *target, "kind": *kind,
	} {
		if value != "" {
			query.Set(name, value)
		}
	}
	// The window is expressed as an age here and as a timestamp on the wire,
	// because an operator reaching for history thinks in "the last ten minutes"
	// rather than in RFC3339.
	now := time.Now().UTC()
	for name, age := range map[string]time.Duration{"since": *since, "until": *until} {
		if age > 0 {
			query.Set(name, now.Add(-age).Format(time.RFC3339Nano))
		}
	}
	if *limit > 0 {
		query.Set("limit", fmt.Sprint(*limit))
	}
	path := "/v1/events"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}

	answer, err := client.do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	var events []control.Event
	if err := json.Unmarshal(answer, &events); err != nil {
		return fmt.Errorf("decode events: %w", err)
	}
	if len(events) == 0 {
		fmt.Fprintln(c.stdout, "no matching events")
		return nil
	}
	for _, event := range events {
		fmt.Fprintf(c.stdout, "%02d  %-20s  %-16s  %s\n",
			event.Sequence, event.Type, event.Actor, event.Message)
	}
	return nil
}
