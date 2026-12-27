package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
	a4snode "github.com/arcbjorn/a4s/node"
)

func newGoalWith(t *testing.T, args ...string) (control.Goal, string, error) {
	t.Helper()
	before := inspectImage
	t.Cleanup(func() { inspectImage = before })
	inspectImage = func(context.Context, string) (a4snode.ImageFacts, error) {
		return a4snode.ImageFacts{Digest: "sha256:" + strings.Repeat("a", 64), UID: 1000, GID: 1000}, nil
	}
	stdout, _, err := runCLI(t, append([]string{"new", "agent", "--image", "example.com/agent:1"}, args...)...)
	var goal control.Goal
	if err == nil {
		if err := json.Unmarshal([]byte(stdout), &goal); err != nil {
			t.Fatal(err)
		}
	}
	return goal, stdout, err
}

// The command writes the goal of an agent that has no key and reaches what was said.
func TestNewWithModels(t *testing.T) {
	goal, text, err := newGoalWith(t, "--model", "anthropic/claude-opus-5-6", "--model", "openrouter/qwen/qwen3-coder",
		"--model", "openrouter/moonshotai/kimi-k2", "--model", "llama/*", "--keys", "keys.enc.yaml", "--tokens-per-day", "1000",
		"--to", "api.github.com", "--to", "*.example.com:8443", "--to", "search:8888")
	if err != nil {
		t.Fatal(err)
	}
	access := goal.Workload.Models
	if access == nil || len(access.Providers) != 3 || access.Budget.TokensPerDay != 1000 {
		t.Fatalf("models: %+v", access)
	}
	if first := access.Providers[0]; first.Name != "anthropic" || first.Models[0].Name != "claude-opus-5-6" || *first.Key != (control.SecretKey{Name: "keys", Key: "ANTHROPIC_API_KEY"}) {
		t.Errorf("first provider: %+v", first)
	}
	if second := access.Providers[1]; len(second.Models) != 2 || second.Models[0].Name != "qwen/qwen3-coder" {
		t.Errorf("second provider: %+v", second)
	}
	if third := access.Providers[2]; third.Workload != "llama" || third.Key != nil || third.Models[0].Name != "*" {
		t.Errorf("third provider: %+v", third)
	}
	if ref := goal.Workload.Secrets; len(ref) != 1 || ref[0].From != "keys.enc.yaml" || ref[0].Format != control.SecretMap {
		t.Errorf("secrets: %+v", ref)
	}
	want := []control.EgressRule{{ToHost: "api.github.com", Port: 443}, {ToHost: "*.example.com", Port: 8443}, {ToWorkload: "search", Port: 8888}}
	for i, rule := range goal.Workload.Policy.Egress {
		if rule != want[i] {
			t.Errorf("rule %d: %+v", i, rule)
		}
	}
	if strings.Contains(text, `""`) {
		t.Errorf("empty fields are written:\n%s", text)
	}

	goal, _, err = newGoalWith(t, "--model", "llama/qwen3", "--every", "0 6 * * *")
	if err != nil || goal.Workload.Schedule == nil || goal.Workload.Schedule.Cron != "0 6 * * *" || goal.Workload.Models == nil {
		t.Errorf("a job with a model: %+v, %v", goal.Workload, err)
	}
	for says, args := range map[string][]string{
		"--keys is required":         {"--model", "openai/gpt-5"},
		"require --model":            {"--tokens-per-day", "5"},
		"PROVIDER/MODEL":             {"--model", "gpt-5"},
		".enc.":                      {"--model", "openai/gpt-5", "--keys", "keys.yaml"},
		"HOST:PORT":                  {"--to", "search"},
		"must be between":            {"--model", "llama/x", "--tokens-per-day", "-5"},
		"egress rule 0 has port 700": {"--to", "api.github.com:70000"},
	} {
		if _, _, err := newGoalWith(t, args...); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// A provider without its key would only be noticed when the agent asks it.
func TestNewSaysWhichKeysAreMissing(t *testing.T) {
	before := inspectImage
	t.Cleanup(func() { inspectImage = before })
	inspectImage = func(context.Context, string) (a4snode.ImageFacts, error) {
		return a4snode.ImageFacts{Digest: "sha256:" + strings.Repeat("a", 64), UID: 1000, GID: 1000}, nil
	}
	t.Chdir(t.TempDir())
	if err := os.WriteFile("keys.enc.yaml", []byte("DASHSCOPE_API_KEY: ENC[x]\nOPENAI_API_KEY: ENC[x]\nsops:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runCLI(t, "new", "agent", "--image", "example.com/agent:1", "--keys", "keys.enc.yaml",
		"--model", "openai/m", "--model", "qwen/m", "--model", "llama/m")
	if err != nil || strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, "a4s secret keys.enc.yaml --set QWEN_API_KEY") {
		t.Errorf("%v: %s", err, stderr)
	}
}

func TestWhereTheModelGatewayIs(t *testing.T) {
	for _, each := range []struct{ configured, names, want, url string }{
		{"auto", "10.42.0.1", "10.42.0.1:7470", "http://models.node.a4s.internal:7470"},
		{"auto", "", "invalid AddrPort", ""}, {"", "10.42.0.1", "invalid AddrPort", ""},
		{"10.42.0.1:9000", "10.42.0.1", "10.42.0.1:9000", "http://models.node.a4s.internal:9000"},
		{"10.42.0.1:9000", "", "10.42.0.1:9000", "http://10.42.0.1:9000"},
	} {
		at, err := modelsAddress(each.configured, each.names)
		if err != nil || at.String() != each.want || modelsURL(at, each.names != "") != each.url {
			t.Errorf("%+v: %s, %s, %v", each, at, modelsURL(at, each.names != ""), err)
		}
	}
	for _, wrong := range []string{"127.0.0.1:7470", "0.0.0.0:7470", "10.42.0.1", "[::1]:7470", "models:7470"} {
		if at, err := modelsAddress(wrong, "10.42.0.1"); err == nil {
			t.Errorf("%s is taken as %s", wrong, at)
		}
	}
	if modelsURL(netip.AddrPort{}, true) != "" {
		t.Error("a node without a gateway names one")
	}
}

// Somebody who looks right after a request sees it.
func TestUsageIsWrittenAtOnce(t *testing.T) {
	path := t.TempDir() + "/usage.json"
	meter, err := a4snode.OpenModelMeter(path)
	if err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, `{"usage":{"prompt_tokens":28,"completion_tokens":19}}`)
	}))
	defer provider.Close()
	access := &control.ModelAccess{Providers: []control.ModelProvider{{Name: "llama", Workload: "llama", Models: []control.ModelGrant{{Name: "*"}}}}}
	gateway := a4snode.NewModelGateway(a4snode.ModelGatewayConfig{
		Meter: meter,
		Caller: func(netip.Addr) (a4snode.DesiredAllocation, bool) {
			return a4snode.DesiredAllocation{ID: "agent-0", Workload: "agent", Group: &control.ContainerGroup{Models: access}}, true
		},
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", provider.Listener.Addr().String())
		},
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := listener.Addr().String()
	_ = listener.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go serveModels(ctx, slog.New(slog.DiscardHandler), gateway, meter, at)
	defer gateway.Close()
	// The first second passes, in which nothing is used.
	time.Sleep(1200 * time.Millisecond)
	response, err := http.Post("http://"+at+"/llama/v1/chat/completions", "application/json", strings.NewReader(`{"model":"qwen3"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	for begun := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if out := mustRun(t, "usage", "--file", path); strings.Contains(out, "llama/qwen3") {
			return
		}
		if time.Since(begun) > 500*time.Millisecond {
			t.Fatal("the request is not there half a second later")
		}
	}
}

func TestUsageTable(t *testing.T) {
	stdout := mustRun(t, "usage", "--file", t.TempDir()+"/none.json")
	if !strings.Contains(stdout, "No workload") {
		t.Errorf("printed %q", stdout)
	}
	path := written(t, "usage.json", `{"day":"2999-01-01","workloads":{"agent":{"tokens":150,"cost_nanos":12345678,"models":{
		"anthropic/claude-opus-5-6":{"input":10,"cached_input":100,"output":40,"requests":3,"cost_nanos":12345678}}}}}`)
	stdout = mustRun(t, "usage", "--file", path)
	fields := strings.Fields(strings.Split(stdout, "\n")[1])
	if got := strings.Join(fields, " "); got != "2999-01-01 agent anthropic/claude-opus-5-6 3 110 100 40 0.0123" {
		t.Errorf("printed %q", got)
	}
	if out := mustRun(t, "usage", "--json", "--file", path); !strings.Contains(out, `"cached_input":100`) {
		t.Errorf("printed %s", out)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runCLI(t, "usage", "--file", path); err == nil {
		t.Error("a damaged file is shown as no usage")
	}
}
