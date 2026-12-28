package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/obs"
	"github.com/arcbjorn/a4s/operatorapi"
)

// viewRig is a control plane with an operator, a reader, and both of its handlers.
type viewRig struct {
	server           *Server
	api              *API
	operator, reader ed25519.PrivateKey
}

func newViewRig(t *testing.T) viewRig {
	t.Helper()
	server, _, operator := operatorServer(t)
	public, reader, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return viewRig{server: server, operator: operator, reader: reader, api: NewAPI(server, APIConfig{
		Metrics: obs.NewMetrics(), Readers: map[string]ed25519.PublicKey{"screen": public},
		Version: "v1.2.3", Environment: control.Production,
		Source: func() *operatorapi.Source { return &operatorapi.Source{Repository: "example.com/team/servers"} },
	})}
}

// ask sends one signed request to a handler, as the client of the package does.
func ask(t *testing.T, handler http.Handler, keyID string, key ed25519.PrivateKey, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	bare, _, _ := strings.Cut(path, "?")
	now := time.Now().UTC()
	signed, err := operatorapi.SignRequest(operatorapi.RequestEnvelope{
		Nonce: rand.Text(), Method: method, Path: bare, IssuedBy: "somebody", IssuedAt: now, ExpiresAt: now.Add(time.Minute),
	}, keyID, key)
	if err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, path, nil)
	request.Header.Set(operatorapi.SignatureHeader, string(header))
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// patterns finds every endpoint in the source, so that a new one is tested without anybody
// thinking of it.
func patterns(t *testing.T) []string {
	t.Helper()
	found := regexp.MustCompile(`mux\.HandleFunc\("(GET|POST|PUT|DELETE|PATCH) (/[^"]*)"`).FindAllStringSubmatch(apiSource(t), -1)
	var all []string
	for _, match := range found {
		all = append(all, match[1]+" "+regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(match[2], "site"))
	}
	if len(all) < 25 {
		t.Fatalf("found only %d endpoints", len(all))
	}
	return all
}

func TestAReaderSeesTheViewAndNothingElse(t *testing.T) {
	rig := newViewRig(t)
	if err := rig.server.Submit(testGoal()); err != nil {
		t.Fatal(err)
	}
	id := testGoal().ID
	allowed := []string{"GET /v1/view", "GET /v1/view/" + id}
	for _, endpoint := range append(patterns(t), allowed[1]) {
		method, path, _ := strings.Cut(endpoint, " ")
		if path == "/v1/health" || path == "/metrics" || path == "/v1/view/site" {
			continue
		}
		want := http.StatusUnauthorized
		if slices.Contains(allowed, endpoint) {
			want = http.StatusOK
		}
		if got := ask(t, rig.api.Handler(), "screen", rig.reader, method, path); got.Code != want {
			t.Errorf("a reader gets %d for %s, not %d: %s", got.Code, endpoint, want, got.Body)
		}
	}
}

func TestAnOperatorSeesTheView(t *testing.T) {
	rig := newViewRig(t)
	for name, handler := range map[string]http.Handler{"operator API": rig.api.Handler(), "metrics": rig.api.MetricsHandler()} {
		if got := ask(t, handler, "operator-arc", rig.operator, http.MethodGet, "/v1/view"); got.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, got.Code, got.Body)
		}
	}
}

func TestTheMetricsAddressDecidesNothing(t *testing.T) {
	rig := newViewRig(t)
	for _, endpoint := range patterns(t) {
		method, path, _ := strings.Cut(endpoint, " ")
		if path == "/metrics" || strings.HasPrefix(path, "/v1/view") {
			continue
		}
		if got := ask(t, rig.api.MetricsHandler(), "operator-arc", rig.operator, method, path); got.Code != http.StatusNotFound {
			t.Errorf("%s is on the address of the metrics: %d", endpoint, got.Code)
		}
	}
	// Without a signature there are the metrics, and the view is refused.
	for path, want := range map[string]int{"/metrics": http.StatusOK, "/v1/view": http.StatusUnauthorized, "/v1/view/site": http.StatusUnauthorized} {
		recorder := httptest.NewRecorder()
		rig.api.MetricsHandler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Errorf("%s without a signature: %d, not %d", path, recorder.Code, want)
		}
	}
	// Nobody asked for the view where there is no reader.
	bare := NewAPI(rig.server, APIConfig{Metrics: obs.NewMetrics()})
	if got := ask(t, bare.MetricsHandler(), "operator-arc", rig.operator, http.MethodGet, "/v1/view"); got.Code != http.StatusNotFound {
		t.Errorf("the view is there without a reader: %d", got.Code)
	}
}

func TestAReaderCannotStandInForAnOperator(t *testing.T) {
	rig := newViewRig(t)
	// The same name for both: the operator's key counts, whatever a reader brings.
	public := rig.reader.Public().(ed25519.PublicKey)
	api := NewAPI(rig.server, APIConfig{Readers: map[string]ed25519.PublicKey{"operator-arc": public}})
	if got := ask(t, api.Handler(), "operator-arc", rig.reader, http.MethodGet, "/v1/view"); got.Code != http.StatusUnauthorized {
		t.Errorf("a reader with the name of an operator got %d", got.Code)
	}
	if got := ask(t, api.Handler(), "operator-arc", rig.operator, http.MethodGet, "/v1/view"); got.Code != http.StatusOK {
		t.Errorf("the operator got %d", got.Code)
	}
}

func TestTheViewIsNotReplayed(t *testing.T) {
	rig := newViewRig(t)
	now := time.Now().UTC()
	signed, err := operatorapi.SignRequest(operatorapi.RequestEnvelope{
		Nonce: "once", Method: http.MethodGet, Path: "/v1/view", IssuedBy: "screen", IssuedAt: now, ExpiresAt: now.Add(time.Minute),
	}, "screen", rig.reader)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{http.StatusOK, http.StatusUnauthorized} {
		if got := issue(t, rig.api, signed, http.MethodGet, "/v1/view", nil); got.Code != want {
			t.Errorf("request %d: %d, not %d", i+1, got.Code, want)
		}
	}
}

// secretive is a goal with something in every place that a view must not show.
func secretive() control.Goal {
	goal := testGoal()
	goal.Workload = control.WorkloadSpec{
		Name: goal.Workload.Name, Replicas: 1,
		Configs: []control.Config{{Name: "settings", Content: "HIDDEN-config"}},
		Secrets: []control.SecretRef{{Name: "hidden-secret", Version: "v1"}},
		Volumes: []control.VolumeRef{{Name: "site-data"}},
		Containers: []control.WorkloadContainer{{
			Name: "web", Image: testGoal().Workload.Image,
			Command: []string{"HIDDEN-command"}, Args: []string{"HIDDEN-args"},
			Env:      []control.ContainerEnv{{Name: "HIDDEN_NAME", Value: "HIDDEN-value"}},
			Requests: control.Resources{CPUMillis: 100, MemoryMB: 64}, Limits: control.Resources{CPUMillis: 200, MemoryMB: 128},
		}},
	}
	return goal
}

func TestTheViewHoldsNoSettings(t *testing.T) {
	state := GoalState{Goal: secretive(), Generation: 2, Wanted: 1, Serving: 1}
	view := viewGoal(state, control.World{}, nil, time.Now(), newRedactor())
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "hidden") {
		t.Errorf("the view shows what it should not: %s", raw)
	}
	for _, want := range []string{`"site-data"`, `"cpu_millis":200`, `"memory_mb":128`, `"name":"web"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the view lacks %s: %s", want, raw)
		}
	}
}

func TestTheHistoryOfAGoalHoldsNoSettings(t *testing.T) {
	rig := newViewRig(t)
	goal := testGoal()
	goal.Workload.Env = []control.EnvVar{{Name: "GREETING", Value: "HIDDEN-value"}}
	if err := rig.server.Submit(goal); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(rig.server.Events()); !strings.Contains(string(raw), "HIDDEN") {
		t.Fatal("the event log does not hold the document, so this test says nothing")
	}
	got := ask(t, rig.api.Handler(), "screen", rig.reader, http.MethodGet, "/v1/view/"+goal.ID)
	if got.Code != http.StatusOK || strings.Contains(got.Body.String(), "HIDDEN") || strings.Contains(got.Body.String(), "GREETING") {
		t.Errorf("%d %s", got.Code, got.Body)
	}
	var detail operatorapi.Detail
	if err := json.Unmarshal(got.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Events) == 0 || detail.Goal.State != operatorapi.StateNew {
		t.Errorf("%+v", detail)
	}
}

func TestTheOverviewThroughTheClient(t *testing.T) {
	rig := newViewRig(t)
	goal := testGoal()
	if err := rig.server.Submit(goal); err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(rig.api.MetricsHandler())
	defer web.Close()
	client := &operatorapi.Client{Address: web.URL + "/", KeyID: "screen", Key: rig.reader}
	overview, err := client.Overview(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if overview.Version != "v1.2.3" || overview.Environment != "production" || overview.Source == nil ||
		overview.Source.Repository != "example.com/team/servers" || len(overview.Nodes) == 0 || overview.At.IsZero() {
		t.Errorf("%+v", overview)
	}
	if len(overview.Goals) != 1 || overview.Goals[0].ID != goal.ID || overview.Goals[0].Wanted != goal.Workload.Replicas {
		t.Errorf("%+v", overview.Goals)
	}
	if _, err := client.Goal(t.Context(), goal.ID); err != nil {
		t.Error(err)
	}
	var refused *operatorapi.StatusError
	if _, err := client.Goal(t.Context(), "a/b c?d"); !asStatus(err, &refused) || refused.Code != http.StatusNotFound {
		t.Errorf("a goal that is not there: %v", err)
	}
	client.KeyID = "stranger"
	if _, err := client.Overview(t.Context()); !asStatus(err, &refused) || refused.Code != http.StatusUnauthorized {
		t.Errorf("an unknown key: %v", err)
	}
}

func TestTheViewOfAJob(t *testing.T) {
	now := time.Date(2026, 5, 4, 10, 0, 0, 0, time.UTC)
	goal := testGoal()
	goal.Route = nil
	goal.Workload.Schedule = &control.Schedule{Cron: "30 3 * * *", Protects: []string{"database"}}
	run := &control.JobRun{StartedAt: now.Add(-6 * time.Hour), Completed: now.Add(-30 * time.Hour), Problem: "exit 1", Failed: 3}
	run.Completions, run.Retries, run.Deadline = 1, 2, control.Duration(time.Hour)
	view := viewGoal(GoalState{Goal: goal, Job: run}, control.World{}, []string{goal.ID}, now, newRedactor())
	if view.Job == nil || view.Job.Running || !strings.Contains(view.Job.Problem, "exit 1") || view.Job.Cron != "30 3 * * *" ||
		!view.Job.Next.Equal(time.Date(2026, 5, 5, 3, 30, 0, 0, time.UTC)) || !view.Job.Succeeded.Equal(run.Completed) ||
		!slices.Equal(view.Job.Protects, []string{"database"}) || !view.Held {
		t.Errorf("%+v %+v", view, view.Job)
	}
	goal.Workload.Schedule = &control.Schedule{After: "dump"}
	if view = viewGoal(GoalState{Goal: goal}, control.World{}, nil, now, newRedactor()); view.Job.After != "dump" || view.Job.Cron != "" || !view.Job.Next.IsZero() || view.Held {
		t.Errorf("%+v", view.Job)
	}
}

func asStatus(err error, into **operatorapi.StatusError) bool { return errors.As(err, into) }

func apiSource(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("api.go")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// failing is what runs and nodes say when they fail, with the settings of secretive in it.
const failing = `create task: exec: "HIDDEN-command": stat HIDDEN-command: no such file; args HIDDEN-args --token=HIDDEN-token; ` +
	`env HIDDEN_NAME=HIDDEN-value; secret "hidden-secret" of site; GET http://x:pass@10.0.0.1:8080/ready?key=HIDDEN-query: refused`

func TestMessagesDoNotQuoteSettings(t *testing.T) {
	goal := secretive()
	goal.Workload.Containers[0].Args = []string{"HIDDEN-args --token=HIDDEN-token"}
	history := newViewHistory()
	history.take([]control.Event{
		{Sequence: 1, GoalID: goal.ID, Type: control.EventGoalSubmitted, Goal: &goal},
		{Sequence: 2, GoalID: goal.ID, Type: control.EventGoalBlocked, Message: failing},
	})
	events, secret := history.of(goal.ID)
	if len(events) != 2 || events[0].Goal != nil {
		t.Fatalf("%+v", events)
	}
	status := &control.GoalStatus{Conditions: map[string]control.Condition{
		control.ConditionBlocked: {Status: true, Reason: "NotMet", Message: failing}, control.Conditions[0]: {Message: failing},
	}}
	run := &control.JobRun{Problem: failing, Failed: 9}
	run.Completions = 1
	goal.Workload.Schedule = &control.Schedule{Cron: "0 0 * * *"}
	raw, err := json.Marshal(viewGoal(GoalState{Goal: goal, Status: status, Job: run}, control.World{}, nil, time.Now(), secret))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"goal": string(raw), "event": secret.text(events[1].Message)} {
		if strings.Contains(strings.ToLower(text), "hidden") || strings.Contains(text, "pass@") {
			t.Errorf("%s: %s", name, text)
		}
		// What helps is still there.
		for _, want := range []string{"create task", "no such file", "of site", "10.0.0.1:8080/ready", "refused"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q: %s", name, want, text)
			}
		}
	}
	// A setting that was changed since can be in an older message.
	goal.Workload.Containers[0].Env[0].Value = "HIDDEN-newer"
	history.take([]control.Event{{Sequence: 3, GoalID: goal.ID, Type: control.EventGoalSubmitted, Goal: &goal}})
	if _, secret = history.of(goal.ID); strings.Contains(secret.text("HIDDEN-value HIDDEN-newer"), "HIDDEN") {
		t.Error(secret.text("HIDDEN-value HIDDEN-newer"))
	}
}

func TestOrdinaryWordsStay(t *testing.T) {
	goal := secretive()
	goal.Workload.Containers[0].Env = []control.ContainerEnv{{Name: "NAME", Value: goal.ID}, {Name: "PORT", Value: "8080"}, {Name: "DEBUG", Value: "true"}, {Name: "A", Value: "a"}}
	secret := newRedactor()
	secret.learn(goal)
	message := goal.ID + "-0 on 8080: observed false, want true"
	if got := secret.text(message); got != message {
		t.Error(got)
	}
	if got := HideQuoted(`env "DB_PASSWORD" is "a\"b" at https://u:p@example.com/x?t=1`); got != `env "…" is "…" at https://example.com/x?…` {
		t.Error(got)
	}
}

func TestTheHistoryFollowsTheLog(t *testing.T) {
	history := newViewHistory()
	log := []control.Event{}
	add := func(goal string, n int) {
		for range n {
			log = append(log, control.Event{Sequence: uint64(len(log) + 1), GoalID: goal, Type: control.EventGoalAchieved})
		}
	}
	reads, records := 0, 0
	read := func(after uint64) ([]control.Event, error) {
		reads++
		batch := log[after:min(len(log), int(after)+500)]
		records += len(batch)
		return batch, nil
	}
	add("a", 1300)
	add("b", 3)
	if err := history.catchUp(read); err != nil {
		t.Fatal(err)
	}
	events, _ := history.of("a")
	if other, _ := history.of("b"); len(events) != keptEvents || events[len(events)-1].Sequence != 1300 || len(other) != 3 {
		t.Errorf("%d events up to %d, and %d", len(events), events[len(events)-1].Sequence, len(other))
	}
	if held := len(history.goals["a"].events); held > 2*keptEvents {
		t.Errorf("%d events are held", held)
	}
	reads, records = 0, 0
	add("a", 1)
	if err := history.catchUp(read); err != nil || records != 1 || reads != 2 {
		t.Errorf("%v: %d records in %d reads for one new event", err, records, reads)
	}
	if none, secret := history.of("none"); none != nil || secret.text("x") != "x" {
		t.Error(none)
	}
}

func TestAReaderCannotFillTheMemory(t *testing.T) {
	rig := newViewRig(t)
	now := time.Now().UTC()
	envelope := operatorapi.RequestEnvelope{
		Nonce: strings.Repeat("n", operatorapi.MaxNonce+1), Method: http.MethodGet, Path: "/v1/view", IssuedBy: "screen", IssuedAt: now, ExpiresAt: now.Add(time.Minute),
	}
	if _, err := operatorapi.SignRequest(envelope, "screen", rig.reader); err == nil {
		t.Error("a long nonce is signed")
	}
	// Somebody who does not use this client signs it all the same.
	envelope.Version, envelope.KeyID = operatorapi.RequestVersion, "screen"
	raw, _ := json.Marshal(envelope)
	signed := operatorapi.SignedRequest{EnvelopeBytes: raw, KeyID: "screen", Signature: base64.StdEncoding.EncodeToString(ed25519.Sign(rig.reader, raw))}
	if got := issue(t, rig.api, signed, http.MethodGet, "/v1/view", nil); got.Code != http.StatusUnauthorized {
		t.Errorf("a long nonce: %d", got.Code)
	}
	for i := range maxReaderNonces {
		rig.api.nonces.observe("screen", strconv.Itoa(i), now.Add(time.Minute), now)
	}
	if got := ask(t, rig.api.Handler(), "screen", rig.reader, http.MethodGet, "/v1/view"); got.Code != http.StatusTooManyRequests {
		t.Errorf("one too many: %d", got.Code)
	}
	if got := ask(t, rig.api.Handler(), "operator-arc", rig.operator, http.MethodGet, "/v1/view"); got.Code != http.StatusOK {
		t.Errorf("a reader keeps the operator out: %d", got.Code)
	}
	if rig.api.nonces.full("screen", now.Add(2*time.Minute)) {
		t.Error("it stays full after the requests have expired")
	}
}

func TestSince(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 5, 4, 10, minute, 0, 0, time.UTC) }
	state := func(blocked bool, minute, other int) GoalState {
		return GoalState{Status: &control.GoalStatus{Conditions: map[string]control.Condition{
			control.ConditionBlocked: {Status: blocked, LastTransition: at(minute)}, "current": {LastTransition: at(other)},
		}}}
	}
	if got := since(state(true, 5, 9)); !got.Equal(at(5)) {
		t.Errorf("not met since it is blocked: %s", got)
	}
	if got := since(state(false, 5, 9)); !got.Equal(at(9)) {
		t.Errorf("on its way since the other condition changed: %s", got)
	}
	old, leaving, suspended := state(false, 5, 9), state(false, 5, 9), state(false, 5, 9)
	old.Generation, leaving.Leaving, suspended.Suspended = 2, true, "why"
	for name, state := range map[string]GoalState{"new": old, "leaving": leaving, "suspended": suspended, "never driven": {}} {
		if got := since(state); !got.IsZero() {
			t.Errorf("%s: %s is about something else", name, got)
		}
	}
}

func TestWhatDoesNotRunHasNoNextTime(t *testing.T) {
	goal := testGoal()
	goal.Workload.Schedule = &control.Schedule{Cron: "0 0 * * *"}
	for name, state := range map[string]GoalState{"suspended": {Goal: goal, Suspended: "why"}, "leaving": {Goal: goal, Leaving: true}} {
		if view := viewGoal(state, control.World{}, nil, time.Now(), newRedactor()); !view.Job.Next.IsZero() {
			t.Errorf("%s runs next at %s", name, view.Job.Next)
		}
	}
}

func TestACopyOfAnotherVersionIsNotCurrent(t *testing.T) {
	// The short form, whose parts a copy reports one by one.
	goal := testGoal()
	world := baseWorld()
	world.Allocations = map[string]*control.Allocation{}
	for i, memory := range []int{goal.Workload.Resources.MemoryMB, goal.Workload.Resources.MemoryMB + 1} {
		id := control.AllocationID(goal.Workload.Name, i)
		resources := goal.Workload.Resources
		resources.MemoryMB = memory
		world.Allocations[id] = &control.Allocation{ID: id, Workload: goal.Workload.Name, Replica: i, Node: slices.Sorted(maps.Keys(world.Nodes))[0],
			Image: goal.Workload.Image, Resources: resources, Port: goal.Workload.Port}
	}
	view := viewGoal(GoalState{Goal: goal}, world, nil, time.Now(), newRedactor())
	if len(view.Replicas) != 2 || !view.Replicas[0].Current || view.Replicas[1].Current {
		t.Errorf("%+v", view.Replicas)
	}
}
