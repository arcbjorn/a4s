package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// provider is a stand-in for one on the internet. It keeps what it was sent.
type provider struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	answer   func(http.ResponseWriter, *http.Request)
}

func (p *provider) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	body, _ := io.ReadAll(request.Body)
	p.mu.Lock()
	p.requests, p.bodies = append(p.requests, request), append(p.bodies, string(body))
	p.mu.Unlock()
	p.answer(writer, request)
}

func (p *provider) last(t *testing.T) (*http.Request, string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requests) == 0 {
		t.Fatal("the provider was not asked")
	}
	return p.requests[len(p.requests)-1], p.bodies[len(p.bodies)-1]
}

func (p *provider) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// toServer sends requests for the internet to a test server, and leaves their host as it was.
type toServer struct{ address string }

func (s toServer) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Host = request.URL.Host
	request.URL.Scheme, request.URL.Host = "http", s.address
	return http.DefaultTransport.RoundTrip(request)
}

type gatewayFixture struct {
	*ModelGateway
	provider *provider
	url      string
	access   *control.ModelAccess
	log      *bytes.Buffer
}

func newGatewayFixture(t *testing.T, access *control.ModelAccess) *gatewayFixture {
	t.Helper()
	meter, err := OpenModelMeter(filepath.Join(t.TempDir(), "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	f := &gatewayFixture{provider: &provider{}, access: access, log: &bytes.Buffer{}}
	f.ModelGateway = NewModelGateway(ModelGatewayConfig{
		Meter: meter, Logger: slog.New(slog.NewTextHandler(f.log, nil)),
		Caller: func(address netip.Addr) (DesiredAllocation, bool) {
			return DesiredAllocation{ID: "agent-0", Workload: "agent", Running: true,
				Group: &control.ContainerGroup{Models: f.access}}, address.IsLoopback() && f.access != nil
		},
		Key: func(_ context.Context, _ DesiredAllocation, name, key string) ([]byte, error) {
			return []byte("real-" + key + "\n"), nil
		},
	})
	outside := httptest.NewServer(f.provider)
	t.Cleanup(outside.Close)
	f.internet = toServer{outside.Listener.Addr().String()}
	inside := httptest.NewServer(f.ModelGateway)
	t.Cleanup(inside.Close)
	f.url = inside.URL
	return f
}

func (f *gatewayFixture) post(t *testing.T, path, body string, headers ...string) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, f.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response, string(raw)
}

// used waits for the count, which is made after the client has its answer.
func (f *gatewayFixture) used(t *testing.T, want ModelDay) {
	t.Helper()
	var got ModelDay
	for range 200 {
		if got = f.config.Meter.Usage()["agent"]; got.Tokens == want.Tokens && got.CostNanos == want.CostNanos {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("used %+v, want %+v", got, want)
}

func grants(names ...string) []control.ModelGrant {
	var models []control.ModelGrant
	for _, name := range names {
		models = append(models, control.ModelGrant{Name: name})
	}
	return models
}

func cloudAccess() *control.ModelAccess {
	key := func(entry string) *control.SecretKey { return &control.SecretKey{Name: "keys", Key: entry} }
	return &control.ModelAccess{Providers: []control.ModelProvider{
		{Name: "anthropic", Models: grants("claude-opus-5-6"), Key: key("ANTHROPIC")},
		{Name: "openai", Models: grants("gpt-5", "gpt-5-mini"), Key: key("OPENAI")},
		{Name: "deepseek", Models: grants("deepseek-chat"), Key: key("DEEPSEEK")},
		{Name: "mistral", Models: grants("*"), Key: key("MISTRAL")},
	}}
}

func answerWith(contentType, body string) func(http.ResponseWriter, *http.Request) {
	return func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(writer, body)
	}
}

// The agent has no key and can say what it likes. The provider gets the real one, at the right
// place for each format, and nothing that the agent claims to be.
func TestTheGatewayAddsTheKey(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{}`)
	for _, each := range []struct{ path, model, host, upstream, bearer, header string }{
		{"/anthropic/v1/messages?beta=true", "claude-opus-5-6", "api.anthropic.com", "/v1/messages?beta=true", "", "real-ANTHROPIC"},
		{"/openai/v1/chat/completions", "gpt-5", "api.openai.com", "/v1/chat/completions", "Bearer real-OPENAI", ""},
		{"/openai/v1/responses", "gpt-5-mini", "api.openai.com", "/v1/responses", "Bearer real-OPENAI", ""},
		{"/openai/v1/embeddings", "gpt-5-mini", "api.openai.com", "/v1/embeddings", "Bearer real-OPENAI", ""},
		{"/deepseek/chat/completions", "deepseek-chat", "api.deepseek.com", "/chat/completions", "Bearer real-DEEPSEEK", ""},
		{"/deepseek/anthropic/v1/messages", "deepseek-chat", "api.deepseek.com", "/anthropic/v1/messages", "Bearer real-DEEPSEEK", "real-DEEPSEEK"},
	} {
		response, body := f.post(t, each.path, `{"model":"`+each.model+`","messages":[]}`,
			"Authorization", "Bearer stolen", "X-Api-Key", "stolen", "Cookie", "a=b", "X-Forwarded-For", "192.0.2.1",
			"Openai-Organization", "other", "Anthropic-Version", "2026-10-21", "Anthropic-Beta", "something-new")
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", each.path, response.StatusCode, body)
		}
		got, _ := f.provider.last(t)
		if got.Host != each.host || got.RequestURI != each.upstream {
			t.Errorf("%s went to %s%s", each.path, got.Host, got.RequestURI)
		}
		if got.Header.Get("Authorization") != each.bearer || got.Header.Get("X-Api-Key") != each.header {
			t.Errorf("%s: keys %q and %q", each.path, got.Header.Get("Authorization"), got.Header.Get("X-Api-Key"))
		}
		if got.Header.Get("Cookie")+got.Header.Get("X-Forwarded-For")+got.Header.Get("Openai-Organization") != "" {
			t.Errorf("%s: passed on %v", each.path, got.Header)
		}
		if got.Header.Get("Anthropic-Beta") != "something-new" {
			t.Errorf("%s: a header of the client is missing", each.path)
		}
	}
	if strings.Contains(f.log.String(), "real-") {
		t.Error("a key is in the log")
	}
}

// What the goal does not say is refused before anybody outside hears of it.
func TestTheGatewayRefuses(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{}`)
	for name, each := range map[string]struct {
		path, body string
		status     int
		says       string
	}{
		"a model that is not in the goal":  {"/openai/v1/chat/completions", `{"model":"gpt-5-pro"}`, 403, `does not allow model \"gpt-5-pro\"`},
		"a provider that is not":           {"/groq/openai/v1/chat/completions", `{"model":"x"}`, 403, "does not allow the model provider"},
		"another use of the key":           {"/openai/v1/files", `{"model":"gpt-5"}`, 404, "does not serve"},
		"batches":                          {"/anthropic/v1/messages/batches", `{"requests":[]}`, 404, "does not serve"},
		"a way around by the path":         {"/openai/v1/chat/../files", `{"model":"gpt-5"}`, 404, "does not serve"},
		"a path that has to be decoded":    {"/openai/v1/chat%2Fcompletions", `{"model":"gpt-5"}`, 404, "does not serve"},
		"no model":                         {"/openai/v1/chat/completions", `{"messages":[]}`, 400, "names no model"},
		"no object":                        {"/openai/v1/chat/completions", `[]`, 400, "not a JSON object"},
		"null":                             {"/openai/v1/chat/completions", `null`, 400, "not a JSON object"},
		"a second model in another case":   {"/openai/v1/chat/completions", `{"model":"gpt-5","Model":"gpt-5-pro"}`, 400, `\"Model\"`},
		"another model to fall back to":    {"/anthropic/v1/messages", `{"model":"claude-opus-5-6","fallbacks":[{"model":"claude-fable-5-2"}]}`, 403, "claude-fable-5-2"},
		"another model in a tool":          {"/anthropic/v1/messages", `{"model":"claude-opus-5-6","tools":[{"type":"advisor","model":"claude-fable-5-2"}]}`, 403, "claude-fable-5-2"},
		"a model that cannot be one":       {"/mistral/v1/chat/completions", `{"model":"` + strings.Repeat("x", 300) + `"}`, 400, "cannot be one"},
		"a list of models":                 {"/openai/v1/chat/completions", `{"model":"gpt-5","models":["gpt-5","gpt-5-pro"]}`, 403, "gpt-5-pro"},
		"an answer that nobody can count":  {"/openai/v1/responses", `{"model":"gpt-5","background":true}`, 400, "background"},
		"a background that is almost true": {"/openai/v1/responses", `{"model":"gpt-5","background":"true"}`, 400, "true or false"},
		"a stream that is almost true":     {"/openai/v1/chat/completions", `{"model":"gpt-5","stream":1}`, 400, "true or false"},
		"a model that is there twice":      {"/openai/v1/chat/completions", `{"model":"gpt-5-pro","model":"gpt-5"}`, 400, "there twice"},
		"a second model inside":            {"/anthropic/v1/messages", `{"model":"claude-opus-5-6","fallbacks":[{"model":"claude-fable-5-2","model":"claude-opus-5-6"}]}`, 400, "there twice"},
		"another case inside":              {"/anthropic/v1/messages", `{"model":"claude-opus-5-6","tools":[{"Model":"claude-fable-5-2"}]}`, 400, `\"Model\"`},
		"fallbacks in another form":        {"/anthropic/v1/messages", `{"model":"claude-opus-5-6","fallbacks":{"model":"claude-fable-5-2"}}`, 400, "fallbacks: not a list"},
		"an option that is there twice":    {"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true,"include_usage":false}}`, 400, "there twice"},
		"a letter that folds to another":   {"/openai/v1/chat/completions", `{"model":"gpt-5","\u017ftream":true}`, 400, "write it as"},
		"an option that is no object":      {"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true,"stream_options":1}`, 400, "stream_options"},
		"the format of somebody else":      {"/openai/v1/messages", `{"model":"gpt-5"}`, 404, "does not serve"},
		"a provider and nothing behind it": {"/openai", `{"model":"gpt-5"}`, 404, "does not serve"},
	} {
		t.Run(name, func(t *testing.T) {
			response, body := f.post(t, each.path, each.body)
			if response.StatusCode != each.status || !strings.Contains(body, each.says) {
				t.Errorf("status %d: %s", response.StatusCode, body)
			}
		})
	}
	if response, _ := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`, "Content-Encoding", "gzip"); response.StatusCode != 415 {
		t.Errorf("a compressed request got status %d", response.StatusCode)
	}
	if got := f.provider.asked(); got != 0 {
		t.Errorf("the provider was asked %d times", got)
	}
	f.access = nil
	if response, _ := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`); response.StatusCode != 403 {
		t.Errorf("a stranger got status %d", response.StatusCode)
	}
}

// What a client sent arrives as it was, in the type that was checked, and without a key in the
// address.
func TestTheGatewayChangesNoContent(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{}`)
	f.post(t, "/openai/v1/chat/completions?key=stolen&beta=true&beta=x", ` {"model" : "gpt-5", "messages":[ {"content":"a <b> \u00e9  c, \"}{"} ],"x":-1.50e3 , "y":null}`+"\n",
		"Content-Type", "application/x-www-form-urlencoded")
	got, body := f.provider.last(t)
	if body != `{"model":"gpt-5","messages":[ {"content":"a <b> \u00e9  c, \"}{"} ],"x":-1.50e3,"y":null}` {
		t.Errorf("the provider got %s", body)
	}
	if got.Header.Get("Content-Type") != "application/json" || got.URL.RawQuery != "beta=true" || got.ContentLength != int64(len(body)) {
		t.Errorf("the provider got %v, query %q, length %d", got.Header, got.URL.RawQuery, got.ContentLength)
	}
}

// Usage as the providers report it, with what each of them does differently.
func TestTheGatewayCountsTokens(t *testing.T) {
	const events = "text/event-stream; charset=utf-8"
	openAIStream := "data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}],\"usage\":null}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"total_tokens\":120,\"prompt_tokens_details\":{\"cached_tokens\":60}}}\n\n" +
		"data: [DONE]\n\n"
	for name, each := range map[string]struct {
		path, body, contentType, answer string
		want                            control.ModelUsage
		passes                          string
	}{
		"openai": {"/openai/v1/chat/completions", `{"model":"gpt-5"}`, "application/json",
			`{"id":"x","choices":[{"message":{"content":"{\"usage\":{\"prompt_tokens\":9}}"}}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":60}}}`,
			control.ModelUsage{Input: 40, CachedInput: 60, Output: 20}, ""},
		"openai stream, usage asked for by the gateway": {"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true}`, events, openAIStream,
			control.ModelUsage{Input: 40, CachedInput: 60, Output: 20},
			"data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}],\"usage\":null}\n\ndata: [DONE]\n\n"},
		"openai stream, usage asked for by the client": {"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true}}`, events, openAIStream,
			control.ModelUsage{Input: 40, CachedInput: 60, Output: 20}, ""},
		"responses": {"/openai/v1/responses", `{"model":"gpt-5"}`, "application/json",
			`{"object":"response","usage":{"input_tokens":50,"input_tokens_details":{"cached_tokens":10},"output_tokens":7,"total_tokens":57}}`,
			control.ModelUsage{Input: 40, CachedInput: 10, Output: 7}, ""},
		"responses stream": {"/openai/v1/responses", `{"model":"gpt-5","stream":true}`, events,
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"usage\":null}}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":50,\"input_tokens_details\":{\"cached_tokens\":10},\"output_tokens\":7}}}\n\n",
			control.ModelUsage{Input: 40, CachedInput: 10, Output: 7}, ""},
		"embeddings": {"/openai/v1/embeddings", `{"model":"gpt-5"}`, "application/json",
			`{"data":[{"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":8,"total_tokens":8}}`, control.ModelUsage{Input: 8}, ""},
		"anthropic": {"/anthropic/v1/messages", `{"model":"claude-opus-5-6"}`, "application/json",
			`{"content":[],"usage":{"input_tokens":30,"cache_creation_input_tokens":5,"cache_read_input_tokens":200,"output_tokens":11}}`,
			control.ModelUsage{Input: 30, CachedInput: 200, CacheWrite: 5, Output: 11}, ""},
		"anthropic stream, where the last event says only what is new": {"/anthropic/v1/messages", `{"model":"claude-opus-5-6","stream":true}`, events,
			"event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":30,\"cache_read_input_tokens\":200,\"output_tokens\":1}}}\r\n\r\n" +
				"event: ping\r\ndata: {\"type\": \"ping\"}\r\n\r\n" +
				"event: message_delta\r\ndata: {\"type\":\"message_delta\",\"delta\":{},\"usage\":{\"output_tokens\":15}}\r\n\r\n",
			control.ModelUsage{Input: 30, CachedInput: 200, Output: 15}, ""},
		"anthropic with an advisor, which the sums leave out": {"/anthropic/v1/messages", `{"model":"claude-opus-5-6"}`, "application/json",
			`{"usage":{"input_tokens":10,"output_tokens":5,"iterations":[{"type":"message","input_tokens":10,"output_tokens":5},{"type":"advisor_message","model":"claude-opus-5-6","input_tokens":100,"output_tokens":50}]}}`,
			control.ModelUsage{Input: 110, Output: 55}, ""},
		"deepseek has its own name for the cache": {"/deepseek/chat/completions", `{"model":"deepseek-chat"}`, "application/json",
			`{"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_cache_hit_tokens":64,"prompt_cache_miss_tokens":36}}`,
			control.ModelUsage{Input: 36, CachedInput: 64, Output: 20}, ""},
		"reasoning that is in the total alone": {"/mistral/v1/chat/completions", `{"model":"anything"}`, "application/json",
			`{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":115}}`, control.ModelUsage{Input: 10, Output: 105}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGatewayFixture(t, cloudAccess())
			f.provider.answer = answerWith(each.contentType, each.answer)
			response, body := f.post(t, each.path, each.body)
			want := each.passes
			if want == "" {
				want = each.answer
			}
			if response.StatusCode != 200 || body != want {
				t.Errorf("status %d, the client got %q", response.StatusCode, body)
			}
			f.used(t, ModelDay{Tokens: each.want.Total()})
			var got control.ModelUsage
			for _, count := range f.config.Meter.Usage()["agent"].Models {
				got = got.Add(count.ModelUsage)
				if count.Estimated != 0 {
					t.Error("counted as an estimate")
				}
			}
			if got != each.want {
				t.Errorf("counted %+v, want %+v", got, each.want)
			}
		})
	}
}

// Only a provider that needs it is asked for usage, and what the client asked for stays.
func TestTheGatewayAsksForUsage(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("text/event-stream", "data: [DONE]\n\n")
	for _, each := range []struct{ path, body, want string }{
		{"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true}`, `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true}}`},
		{"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true,"stream_options":null}`, `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true}}`},
		{"/openai/v1/chat/completions", `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":false,"x":1}}`, `{"model":"gpt-5","stream":true,"stream_options":{"include_usage":true,"x":1}}`},
		{"/openai/v1/chat/completions", `{"model":"gpt-5"}`, `{"model":"gpt-5"}`},
		{"/openai/v1/responses", `{"model":"gpt-5","stream":true}`, `{"model":"gpt-5","stream":true}`},
		{"/mistral/v1/chat/completions", `{"model":"m","stream":true}`, `{"model":"m","stream":true}`},
		{"/anthropic/v1/messages", `{"model":"claude-opus-5-6","stream":true}`, `{"model":"claude-opus-5-6","stream":true}`},
	} {
		f.post(t, each.path, each.body)
		if _, body := f.provider.last(t); body != each.want {
			t.Errorf("%s became %s", each.body, body)
		}
	}
}

// A piece of a stream reaches the client before the next one exists.
func TestTheGatewayDoesNotHoldAStreamBack(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	proceed := make(chan struct{})
	f.provider.answer = func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, "data: {\"n\":1}\n\n")
		_ = http.NewResponseController(writer).Flush()
		<-proceed
		_, _ = io.WriteString(writer, "data: {\"n\":2}\n\n")
	}
	response, err := http.Post(f.url+"/openai/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: {\"n\":1}\n" {
		t.Fatalf("%q, %v", line, err)
	}
	close(proceed)
	if rest, err := io.ReadAll(reader); err != nil || string(rest) != "\ndata: {\"n\":2}\n\n" {
		t.Fatalf("%q, %v", rest, err)
	}
}

// Prices are per million tokens, and a workload that has spent its budget is told so in a way
// that its client understands and does not repeat.
func TestABudgetEndsRequests(t *testing.T) {
	access := cloudAccess()
	access.Providers[0].Models[0].Price = &control.ModelPrice{Input: 4000, CachedInput: 200, CacheWrite: 5000, Output: 20000}
	for name, budget := range map[string]control.ModelBudget{"tokens": {TokensPerDay: 2_000_000}, "cost": {CostMillisPerDay: 20_000}} {
		t.Run(name, func(t *testing.T) {
			access.Budget = &budget
			f := newGatewayFixture(t, access)
			f.provider.answer = answerWith("application/json",
				`{"usage":{"input_tokens":1000000,"cache_read_input_tokens":500000,"output_tokens":1000000}}`)
			if response, body := f.post(t, "/anthropic/v1/messages", `{"model":"claude-opus-5-6"}`); response.StatusCode != 200 {
				t.Fatalf("status %d: %s", response.StatusCode, body)
			}
			// 4.00 for the input, 0.10 for what was cached, and 20.00 for the output.
			f.used(t, ModelDay{Tokens: 2_500_000, CostNanos: 24_100_000_000})
			response, body := f.post(t, "/anthropic/v1/messages", `{"model":"claude-opus-5-6"}`)
			if response.StatusCode != 429 || !strings.Contains(body, "budget of this workload is used up") || !strings.Contains(body, `"type":"error"`) {
				t.Errorf("status %d: %s", response.StatusCode, body)
			}
			if response.Header.Get("X-Should-Retry") != "false" || response.Header.Get("Retry-After") == "" {
				t.Errorf("headers %v", response.Header)
			}
			if _, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`); !strings.Contains(body, "insufficient_quota") {
				t.Errorf("a client of the other format is told %s", body)
			}
			if f.provider.asked() != 1 {
				t.Error("the provider was asked again")
			}
		})
	}
}

// Many requests at the same time cannot get past the end of a budget together.
func TestRequestsUnderWayCountAgainstABudget(t *testing.T) {
	access := cloudAccess()
	access.Budget = &control.ModelBudget{TokensPerDay: 100_000}
	f := newGatewayFixture(t, access)
	proceed := make(chan struct{})
	f.provider.answer = func(writer http.ResponseWriter, _ *http.Request) {
		<-proceed
		_, _ = io.WriteString(writer, `{"usage":{"prompt_tokens":10,"completion_tokens":10}}`)
	}
	statuses := make(chan int, 10)
	for range 10 {
		go func() {
			response, err := http.Post(f.url+"/openai/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5","max_tokens":60000}`))
			if err != nil {
				statuses <- 0
				return
			}
			_ = response.Body.Close()
			statuses <- response.StatusCode
		}()
	}
	refused := 0
	for range 8 {
		if status := <-statuses; status == 429 {
			refused++
		}
	}
	close(proceed)
	if <-statuses+<-statuses != 400 || refused != 8 {
		t.Errorf("%d of 10 were refused, want 8", refused)
	}
	f.used(t, ModelDay{Tokens: 40})
	if response, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`); response.StatusCode != 200 {
		t.Errorf("what was held is not given back: %s", body)
	}
}

// Leaving before the end is no way around a budget: the answer is read to where it says what it
// used. Without a budget it is ended, which saves what nobody will read, and estimated.
func TestAnAnswerThatNobodyWaitsFor(t *testing.T) {
	const begins = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":70,\"output_tokens\":1}}}\n\n"
	for name, budget := range map[string]*control.ModelBudget{"with a budget": {TokensPerDay: 10_000_000}, "without": nil} {
		t.Run(name, func(t *testing.T) {
			access := cloudAccess()
			access.Budget = budget
			f := newGatewayFixture(t, access)
			ended, proceed := make(chan bool, 1), make(chan struct{})
			f.provider.answer = func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(writer, begins+"data: {\"text\":\""+strings.Repeat("word ", 600)+"\"}\n\n")
				_ = http.NewResponseController(writer).Flush()
				select {
				case <-request.Context().Done():
					ended <- true
				case <-proceed:
					_, _ = io.WriteString(writer, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":910000}}\n\n")
					ended <- false
				}
			}
			ctx, leave := context.WithCancel(context.Background())
			request, _ := http.NewRequestWithContext(ctx, http.MethodPost, f.url+"/anthropic/v1/messages",
				strings.NewReader(`{"model":"claude-opus-5-6","stream":true,"max_tokens":5000}`))
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadFull(response.Body, make([]byte, 2000))
			leave()
			if budget != nil {
				time.Sleep(50 * time.Millisecond)
				close(proceed)
			}
			select {
			case early := <-ended:
				if early != (budget == nil) {
					t.Errorf("the provider was cut off: %t", early)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the provider goes on answering nobody")
			}
			count := f.counted(t, "anthropic/claude-opus-5-6")
			if budget != nil && (count.Input != 70 || count.Output != 910_000 || count.Estimated != 0) {
				t.Errorf("counted %+v", count)
			}
			if budget == nil && (count.Input != 70 || count.Output < 900 || count.Output > 5000 || count.Estimated != 1) {
				t.Errorf("counted %+v", count)
			}
		})
	}
}

// counted waits until something was counted of a model.
func (f *gatewayFixture) counted(t *testing.T, model string) ModelCount {
	t.Helper()
	for range 400 {
		if count := f.config.Meter.Usage()["agent"].Models[model]; count.Requests > 0 {
			return count
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("nothing was counted")
	return ModelCount{}
}

// What is under way when the node agent stops is counted before the counts are written.
func TestClosingTheGatewayLosesNoCount(t *testing.T) {
	access := cloudAccess()
	access.Budget = &control.ModelBudget{TokensPerDay: 10_000_000}
	f := newGatewayFixture(t, access)
	f.provider.answer = func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, `{"choices":[],`)
		_ = http.NewResponseController(writer).Flush()
		<-request.Context().Done()
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = f.server.Serve(listener) }()
	go func() {
		response, err := http.Post("http://"+listener.Addr().String()+"/openai/v1/chat/completions", "application/json", strings.NewReader(`{"model":"gpt-5","max_tokens":9000}`))
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()
	for f.provider.asked() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	file, err := ReadModelUsage(f.config.Meter.path)
	if err != nil || file.Workloads["agent"] == nil || file.Workloads["agent"].Models["openai/gpt-5"].Requests != 1 {
		t.Errorf("the file has %+v, %v", file, err)
	}
}

// A request that waits for others to finish is not told to come back tomorrow.
func TestARestOfABudgetThatIsHeld(t *testing.T) {
	access := cloudAccess()
	access.Budget = &control.ModelBudget{TokensPerDay: 1000}
	f := newGatewayFixture(t, access)
	ticket, err := f.config.Meter.begin("agent", access.Budget)
	if err != nil {
		t.Fatal(err)
	}
	if err := ticket.hold(5000, 0); err != nil {
		t.Fatal(err)
	}
	response, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`)
	if response.StatusCode != 429 || response.Header.Get("X-Should-Retry") != "" || response.Header.Get("Retry-After") != "5" || !strings.Contains(body, "under way") {
		t.Errorf("status %d, %v: %s", response.StatusCode, response.Header, body)
	}
	ticket.end()
	f.provider.answer = answerWith("application/json", `{}`)
	if response, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`); response.StatusCode != 200 {
		t.Errorf("status %d: %s", response.StatusCode, body)
	}
}

// Several answers to one request are several times as long, and a limit that the endpoint does
// not know is none.
func TestTheLongestAnswer(t *testing.T) {
	for body, want := range map[string]int64{
		`{"model":"m","max_tokens":100}`:                          100,
		`{"model":"m","max_tokens":100,"n":4}`:                    400,
		`{"model":"m","max_completion_tokens":50,"max_tokens":1}`: 50,
		`{"model":"m","max_output_tokens":1}`:                     0,
		`{"model":"m","max_tokens":-5,"n":-1}`:                    0,
		`{"model":"m","max_tokens":1e300,"n":1e300}`:              1_000_000_000_000,
		`{"model":"m","max_tokens":"100"}`:                        0,
	} {
		request, err := readModelRequest([]byte(body), modelCalls[control.ModelFormatOpenAI]["POST /chat/completions"], false)
		if err != nil || request.output != want {
			t.Errorf("%s: %d, %v", body, request.output, err)
		}
	}
}

// A request takes the memory of its bytes, whatever is in it.
func TestARequestOfManySmallParts(t *testing.T) {
	call := modelCalls[control.ModelFormatOpenAI]["POST /chat/completions"]
	many := func(begin, part, end string) []byte {
		return []byte(begin + strings.Repeat(part, 8<<20/len(part)) + end)
	}
	for name, body := range map[string][]byte{
		"entries":       many(`{"model":"m","tools":[0`, `,0`, `]}`),
		"objects":       many(`{"model":"m","tools":[{}`, `,{}`, `]}`),
		"depth":         many(`{"model":"m","messages":`, `[`, ``),
		"other entries": many(`{"model":"m","messages":[0`, `,0`, `]}`),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		begun := time.Now()
		_, _ = readModelRequest(body, call, false)
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; used > 4<<20 {
			t.Errorf("%s: %d MB for a request of 8 MB", name, used>>20)
		}
		if took := time.Since(begun); took > 5*time.Second {
			t.Errorf("%s: %s", name, took)
		}
	}
	fields := &bytes.Buffer{}
	fields.WriteString(`{"model":"m"`)
	for i := range 300 {
		fmt.Fprintf(fields, `,"f%d":1`, i)
	}
	fields.WriteString("}")
	if _, err := readModelRequest(fields.Bytes(), call, false); err == nil {
		t.Error("an object of any size is taken")
	}
}

// The usage is found in an answer of any length, and only where an answer has it.
func TestFindUsage(t *testing.T) {
	long := strings.Repeat(`\\\"usage\":{}, `, 100_000)
	for answer, want := range map[string]int64{
		`{"a":"` + long + `","usage":{"prompt_tokens":7},"b":1}`:                                      7,
		`{"choices":[{"usage":{"prompt_tokens":9}}],"usage":{"prompt_tokens":7}}`:                     7,
		`{"usage" : {"prompt_tokens" : 7, "x":{"usage":{"prompt_tokens":9}}} }`:                       7,
		`{"response":{"output":["usage",{"usage":{"prompt_tokens":9}}],"usage":{"prompt_tokens":7}}}`: 7,
		`{"error":{"usage":{"prompt_tokens":9}}}`:                                                     -1,
		`{"usage":null}`: -1, `[{"usage":{"prompt_tokens":9}}]`: -1, `usage`: -1, ``: -1, `}}}}`: -1, `{"usage":{"prompt_tokens":7`: -1,
		`{"usage":{"prompt_tokens":7,"x":"` + strings.Repeat("x", maxUsage) + `"}}`: -1,
	} {
		finder, got := &usageFinder{}, int64(-1)
		// It comes in pieces of any size.
		for data := []byte(answer); len(data) > 0; {
			n := min(len(data), 1+len(answer)%1000)
			_, _ = finder.Write(data[:n])
			data = data[n:]
		}
		if usage := finder.usage(); usage != nil && usage.Prompt != nil {
			got = *usage.Prompt
		}
		if got != want {
			t.Errorf("%.80s: found %d, want %d", answer, got, want)
		}
	}
}

func FuzzModelJSON(f *testing.F) {
	for _, seed := range []string{`{"model":"m","tools":[{"model":"x"}],"stream":true}`, `{"a":[1,{"b":"\""}],"usage":{"input_tokens":1}}`, `[]`, `{}`, `{"a" : "\\"}`} {
		f.Add([]byte(seed))
	}
	call := modelCalls[control.ModelFormatOpenAI]["POST /chat/completions"]
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _ = (&usageFinder{}).Write(raw)
		if json.Valid(raw) {
			fields, err := fieldsOf(raw)
			for _, field := range fields {
				if err == nil && !json.Valid(field.value) {
					t.Fatalf("%q: field %q is %q", raw, field.name, field.value)
				}
			}
		}
		if request, err := readModelRequest(raw, call, false); err == nil {
			body, _ := io.ReadAll(request.reader())
			var sent struct {
				Model string `json:"model"`
			}
			if !json.Valid(body) || json.Unmarshal(body, &sent) != nil || sent.Model != request.model || int64(len(body)) != request.length() {
				t.Fatalf("%q became %q, checked as %q", raw, body, request.model)
			}
		}
	})
}

// Whoever announces a lot and sends nothing holds nothing, and not for long.
func TestARequestThatDoesNotArrive(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{}`)
	at := strings.TrimPrefix(f.url, "http://")
	for range 5 {
		conn, err := net.Dial("tcp", at)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST /openai/v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n{", maxModelBody)
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	held := f.allBuffered
	f.mu.Unlock()
	if held > 1<<20 {
		t.Errorf("%d bytes are held for what is not there", held)
	}
	if response, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`); response.StatusCode != 200 {
		t.Errorf("status %d: %s", response.StatusCode, body)
	}
}

// An address on this node is not one that a goal can have the node connect to.
func TestAddressesOfThisNode(t *testing.T) {
	gateway := NewModelGateway(ModelGatewayConfig{Inside: []netip.Prefix{netip.MustParsePrefix("10.42.0.0/24")}})
	own, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, each := range own {
		if prefix, err := netip.ParsePrefix(each.String()); err == nil && prefix.Addr().Is4() {
			if gateway.notThisNode("tcp", netip.AddrPortFrom(prefix.Addr(), 443).String(), nil) == nil {
				t.Errorf("%s can be reached", prefix.Addr())
			}
		}
	}
	for address, want := range map[string]bool{"10.42.0.17:8080": false, "127.0.0.2:80": false, "10.99.0.5:11434": true} {
		if got := gateway.notThisNode("tcp", address, nil) == nil; got != want {
			t.Errorf("%s can be reached: %t", address, got)
		}
	}
}

// Without numbers from the provider there are still some, and a failure costs nothing.
func TestUsageThatIsNotReported(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{"choices":[{"message":{"content":"`+strings.Repeat("word ", 300)+`"}}]}`)
	f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5","messages":[{"content":"`+strings.Repeat("word ", 300)+`"}]}`)
	count := f.counted(t, "openai/gpt-5")
	if count.Estimated != 1 || count.Input < 300 || count.Output < 300 || count.Total() > 2000 {
		t.Errorf("counted %+v", count)
	}
	f.provider.answer = func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Retry-After", "7")
		writer.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(writer, `{"error":{"message":"slow down"},"usage":{"prompt_tokens":5}}`)
	}
	response, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`)
	if response.StatusCode != 429 || response.Header.Get("Retry-After") != "7" || !strings.Contains(body, "slow down") {
		t.Errorf("an error of the provider became status %d: %s", response.StatusCode, body)
	}
	if after := f.config.Meter.Usage()["agent"].Models["openai/gpt-5"]; after != count {
		t.Errorf("a refusal was counted: %+v", after)
	}
}

// The key is for one address. A provider that sends a client elsewhere gets no second request.
func TestTheGatewayFollowsNobody(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Location", "https://elsewhere.example/")
		writer.WriteHeader(http.StatusTemporaryRedirect)
	}
	response, body := f.post(t, "/openai/v1/chat/completions", `{"model":"gpt-5"}`)
	if response.StatusCode != 502 || response.Header.Get("Location") != "" || f.provider.asked() != 1 {
		t.Errorf("status %d after %d requests: %s", response.StatusCode, f.provider.asked(), body)
	}
}

// The gateway is on the host. A name of the internet must not lead a workload to what only the
// host can reach, and it is the address that counts, at the moment of the connection.
func TestTheGatewayStaysOnTheInternet(t *testing.T) {
	for address, want := range map[string]bool{
		"127.0.0.1:443": false, "10.1.2.3:443": false, "169.254.169.254:80": false, "100.64.0.9:443": false, "192.168.1.1:443": false,
		"[::1]:443": false, "[fd00::1]:443": false, "[fe80::1]:443": false, "[::ffff:10.0.0.1]:443": false, "[64:ff9b::a00:1]:443": false,
		"0.0.0.0:443": false, "224.0.0.1:443": false, "8.8.8.8:443": true, "[2606:4700::1111]:443": true,
	} {
		if got := onlyInternet("tcp", address, nil) == nil; got != want {
			t.Errorf("%s may be reached: %t", address, got)
		}
	}
	gateway := NewModelGateway(ModelGatewayConfig{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	request, _ := http.NewRequest(http.MethodPost, "http://"+listener.Addr().String(), http.NoBody)
	if _, err := gateway.internet.RoundTrip(request); !errors.Is(err, errNotInternet) {
		t.Errorf("got %v", err)
	}
}

// A workload that serves models is asked in the name of the workload that calls it, and gets
// no key and no answer if its policy is against it.
func TestModelsOfAWorkload(t *testing.T) {
	access := &control.ModelAccess{Providers: []control.ModelProvider{{Name: "local", Workload: "llama", Models: grants("*")}}}
	f := newGatewayFixture(t, access)
	f.provider.answer = answerWith("application/json", `{"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
	server := httptest.NewServer(f.provider)
	defer server.Close()
	var asked []string
	refuse := false
	f.config.Dial = func(ctx context.Context, caller, workload string) (net.Conn, error) {
		asked = append(asked, caller+" to "+workload)
		if refuse {
			return nil, errors.New("the network policy of llama does not let agent connect to port 8080")
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	for _, path := range []string{"/local/v1/chat/completions", "/local/v1/messages"} {
		if response, body := f.post(t, path, `{"model":"qwen3"}`, "Authorization", "Bearer a4s"); response.StatusCode != 200 {
			t.Fatalf("%s: status %d: %s", path, response.StatusCode, body)
		}
		if got, _ := f.provider.last(t); got.Header.Get("Authorization") != "" || got.Host != "llama.a4s.internal" {
			t.Errorf("asked %s with %v", got.Host, got.Header)
		}
	}
	refuse = true
	if response, body := f.post(t, "/local/v1/chat/completions", `{"model":"qwen3"}`); response.StatusCode != 502 || !strings.Contains(body, "network policy of llama") {
		t.Errorf("status %d: %s", response.StatusCode, body)
	}
	if !slices.Equal(asked, []string{"agent to llama", "agent to llama", "agent to llama"}) {
		t.Errorf("connected %v", asked)
	}
}

// A client that asks for the models gets those it may call, in its own format.
func TestTheListOfModels(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{"data":[{"id":"from-the-provider"}]}`)
	for path, want := range map[string][]string{
		"/openai/v1/models": {"gpt-5", "gpt-5-mini"}, "/anthropic/v1/models": {"claude-opus-5-6"}, "/mistral/v1/models": {"from-the-provider"},
	} {
		response, err := http.Get(f.url + path)
		if err != nil {
			t.Fatal(err)
		}
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.NewDecoder(response.Body).Decode(&list); err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		var got []string
		for _, each := range list.Data {
			got = append(got, each.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s lists %v", path, got)
		}
	}
}

// The programs find the gateway in the variables that their clients read anyway.
func TestModelEnvironment(t *testing.T) {
	access := cloudAccess()
	const gateway = "http://models.node.a4s.internal:7470"
	want := []string{"A4S_MODELS_URL=" + gateway,
		"ANTHROPIC_BASE_URL=" + gateway + "/anthropic", "ANTHROPIC_API_KEY=a4s",
		"OPENAI_BASE_URL=" + gateway + "/openai/v1", "OPENAI_API_KEY=a4s"}
	if got := ModelEnvironment(access, gateway); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	// One provider can speak both.
	access.Providers = access.Providers[2:3]
	want = []string{"A4S_MODELS_URL=" + gateway,
		"OPENAI_BASE_URL=" + gateway + "/deepseek", "OPENAI_API_KEY=a4s",
		"ANTHROPIC_BASE_URL=" + gateway + "/deepseek/anthropic", "ANTHROPIC_API_KEY=a4s"}
	if got := ModelEnvironment(access, gateway); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	// A model of one's own may have both formats, and Claude has one for certain.
	access = cloudAccess()
	access.Providers = append([]control.ModelProvider{{Name: "llama", Workload: "llama", Models: grants("*")}}, access.Providers[0])
	want = []string{"A4S_MODELS_URL=" + gateway,
		"OPENAI_BASE_URL=" + gateway + "/llama/v1", "OPENAI_API_KEY=a4s",
		"ANTHROPIC_BASE_URL=" + gateway + "/anthropic", "ANTHROPIC_API_KEY=a4s"}
	if got := ModelEnvironment(access, gateway); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	for _, variable := range want {
		if name, value, _ := strings.Cut(variable, "="); strings.HasSuffix(name, "_URL") {
			if at, err := url.Parse(value); err != nil || at.Host == "" {
				t.Errorf("%s is no address", variable)
			}
		}
	}
}

// Counts outlast the process, a day ends at midnight, and a clock that goes back gives nobody
// a new budget.
func TestTheMeterKeepsItsCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	now := time.Date(2026, 3, 1, 23, 59, 0, 0, time.UTC)
	open := func() *ModelMeter {
		meter, err := OpenModelMeter(path)
		if err != nil {
			t.Fatal(err)
		}
		meter.now = func() time.Time { return now }
		return meter
	}
	budget := &control.ModelBudget{TokensPerDay: 100}
	use := func(meter *ModelMeter, tokens int64) error {
		ticket, err := meter.begin("agent", budget)
		if err != nil {
			return err
		}
		ticket.charges = []modelCharge{{model: "a/b", usage: control.ModelUsage{Input: tokens}}}
		ticket.end()
		return meter.Save()
	}
	if err := use(open(), 100); err != nil {
		t.Fatal(err)
	}
	var reached *BudgetReached
	if err := use(open(), 1); !errors.As(err, &reached) || !reached.Until.Equal(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("after a restart: %v", err)
	}
	for day := range 40 {
		now = time.Date(2026, 3, 2+day, 0, 0, 1, 0, time.UTC)
		if err := use(open(), 100); err != nil {
			t.Fatalf("on day %d: %v", day, err)
		}
	}
	now = now.AddDate(0, 0, -3)
	if err := use(open(), 1); err == nil {
		t.Error("a clock that goes back gives a new budget")
	}
	file, err := ReadModelUsage(path)
	if err != nil || len(file.Before) != modelDaysKept || file.Before[0].Day != "2026-04-09" || file.Before[0].Workloads["agent"].Tokens != 100 {
		t.Errorf("%d days are kept, %v", len(file.Before), err)
	}
}

func TestEstimates(t *testing.T) {
	text := []byte(`{"content":"` + strings.Repeat("some words of a prompt ", 1000) + `"}`)
	if got := estimateInput(text); got < 5000 || got > 10_000 {
		t.Errorf("%d tokens for %d bytes of text", got, len(text))
	}
	long := strings.Repeat("iVBORw0KGgo", 200_000)
	for _, image := range []string{`{"type":"base64","data":"` + long + `"}`, `{"url":"data:image/png;base64,` + long + `"}`} {
		if got := estimateInput([]byte(image)); got > 3000 {
			t.Errorf("%d tokens for an image", got)
		}
	}
	if got := estimateInput([]byte(`{"content":"` + long + `"}`)); got < 700_000 {
		t.Errorf("%d tokens for a text without spaces", got)
	}
	for _, each := range []struct {
		limit, streamed int64
		took            time.Duration
		want            int64
	}{{1000, 300, 0, 100}, {1000, 30_000, 0, 10_000}, {0, 0, 10 * time.Second, 1000}, {50, 0, time.Hour, 50}, {0, 0, time.Hour, unsaidOutput}} {
		if got := estimateOutput(each.limit, each.streamed, each.took); got != each.want {
			t.Errorf("%+v: %d", each, got)
		}
	}
}

// What a provider reports is a number from outside.
func TestReportedNumbersCannotLowerACount(t *testing.T) {
	for _, raw := range []string{
		`{"prompt_tokens":-100,"completion_tokens":5}`, `{"prompt_tokens":10,"completion_tokens":-3,"prompt_tokens_details":{"cached_tokens":500}}`,
		`{"input_tokens":9223372036854775807,"output_tokens":9223372036854775807}`,
	} {
		var usage reportedUsage
		if err := json.Unmarshal([]byte(raw), &usage); err != nil {
			t.Fatal(err)
		}
		for _, format := range []string{control.ModelFormatOpenAI, control.ModelFormatAnthropic} {
			for _, count := range usage.count(format) {
				if count.Input < 0 || count.CachedInput < 0 || count.Output < 0 || count.Total() < 0 || count.Total() > 4*maxReportedTokens {
					t.Errorf("%s: %+v", raw, count)
				}
			}
		}
	}
}

// One client cannot fill the memory of the node.
func TestLargeRequests(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
	fill := func(size int) io.Reader {
		return io.MultiReader(strings.NewReader(`{"model":"gpt-5","x":"`), bytes.NewReader(bytes.Repeat([]byte("a"), size)), strings.NewReader(`"}`))
	}
	send := func(size int) int {
		response, err := http.Post(f.url+"/openai/v1/chat/completions", "application/json", fill(size))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	if status := send(5 << 20); status != 200 {
		t.Errorf("5 MB got status %d", status)
	}
	if status := send(maxModelBody); status != 413 {
		t.Errorf("a request that is too long got status %d", status)
	}
	for _, others := range []struct {
		workload string
		bytes    int64
		status   int
	}{{"agent", maxWorkloadBuffers, 503}, {"greedy", maxWorkloadBuffers, 200}} {
		if !f.buffer(others.workload, others.bytes) {
			t.Fatal("no room at all")
		}
		if status := send(10); status != others.status {
			t.Errorf("while %s has its share, a request got status %d", others.workload, status)
		}
		f.buffer(others.workload, -others.bytes)
	}
	left := int64(-1)
	for range 200 {
		f.mu.Lock()
		left = f.allBuffered + int64(len(f.buffered))
		f.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("%d bytes are never given back", left)
}

// What a hostile workload can repeat without end has an end: names, connections, lines.
func TestNobodyFillsTheNode(t *testing.T) {
	f := newGatewayFixture(t, cloudAccess())
	f.provider.answer = answerWith("application/json", `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	const requests = maxModelLines + 50
	for i := range requests {
		f.post(t, "/mistral/v1/chat/completions", fmt.Sprintf(`{"model":"made-up-%d"}`, i))
		f.post(t, "/openai/v1/chat/completions", fmt.Sprintf(`{"model":"made-up-%d"}`, i))
	}
	f.used(t, ModelDay{Tokens: 2 * requests})
	if day := f.config.Meter.Usage()["agent"]; len(day.Models) != maxModelsCounted+1 || day.Models[otherModels].Requests != requests-maxModelsCounted {
		t.Errorf("%d models are counted by name, and %d requests of others", len(day.Models), day.Models[otherModels].Requests)
	}
	if lines := strings.Count(f.log.String(), "\n"); lines > maxModelLines+5 {
		t.Errorf("%d lines in the log", lines)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fair := &fairListener{Listener: listener, open: make(map[netip.Addr]int)}
	defer fair.Close()
	taken := make(chan net.Conn, maxModelConnections+10)
	go func() {
		for {
			conn, err := fair.Accept()
			if err != nil {
				return
			}
			taken <- conn
		}
	}()
	dial := func() net.Conn {
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	for range maxModelConnections {
		dial()
	}
	var first net.Conn
	for range maxModelConnections {
		first = <-taken
	}
	extra := dial()
	_ = extra.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := extra.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("one connection too many is kept: %v", err)
	}
	_, _ = first.Close(), first.Close()
	dial()
	select {
	case <-taken:
	case <-time.After(5 * time.Second):
		t.Error("a place that was given back is not used")
	}
}

func TestCostsDoNotWrapAround(t *testing.T) {
	if got := addUp(math.MaxInt64-5, 10); got != math.MaxInt64 {
		t.Errorf("got %d", got)
	}
}

func ExampleModelEnvironment() {
	access := &control.ModelAccess{Providers: []control.ModelProvider{{Name: "local", Workload: "llama"}}}
	for _, variable := range ModelEnvironment(access, "http://models.node.a4s.internal:7470") {
		fmt.Println(variable)
	}
	// Output:
	// A4S_MODELS_URL=http://models.node.a4s.internal:7470
	// OPENAI_BASE_URL=http://models.node.a4s.internal:7470/local/v1
	// OPENAI_API_KEY=a4s
	// ANTHROPIC_BASE_URL=http://models.node.a4s.internal:7470/local
	// ANTHROPIC_API_KEY=a4s
}
