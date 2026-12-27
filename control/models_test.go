package control

import (
	"encoding/json"
	"strings"
	"testing"
)

func workloadWithModels() WorkloadSpec {
	id := 1000
	return WorkloadSpec{
		Name: "agent", Replicas: 1,
		Secrets: []SecretRef{{Name: "keys", Version: "v1", Format: SecretMap}},
		ContainerGroup: ContainerGroup{
			Containers: []WorkloadContainer{{
				Name: "agent", Image: "registry.example/agent@sha256:" + strings.Repeat("a", 64),
				User: &ContainerUser{UID: &id, GID: &id}, Requests: Resources{CPUMillis: 100, MemoryMB: 128},
			}},
			Models: &ModelAccess{
				Providers: []ModelProvider{{
					Name: "anthropic", Models: []ModelGrant{{Name: "claude-opus-5-6", Price: &ModelPrice{Input: 4000, Output: 20000}}},
					Key: &SecretKey{Name: "keys", Key: "ANTHROPIC_API_KEY"},
				}},
				Budget: &ModelBudget{TokensPerDay: 1_000_000, CostMillisPerDay: 5000},
			},
		},
	}
}

func TestValidateModels(t *testing.T) {
	if err := validateGroup(workloadWithModels()); err != nil {
		t.Fatal(err)
	}
	custom := func(p *ModelProvider) { p.Name = "own"; p.Key = nil }
	for name, each := range map[string]struct {
		change func(*ModelAccess, *ModelProvider)
		says   string
	}{
		"no provider":          {func(m *ModelAccess, _ *ModelProvider) { m.Providers = nil }, "1 to 16 providers"},
		"one twice":            {func(m *ModelAccess, p *ModelProvider) { m.Providers = append(m.Providers, *p) }, "there twice"},
		"an odd name":          {func(_ *ModelAccess, p *ModelProvider) { p.Name = "../x" }, "DNS-style"},
		"one nobody knows":     {func(_ *ModelAccess, p *ModelProvider) { p.Name = "unheard-of" }, "set base_url or workload"},
		"no key":               {func(_ *ModelAccess, p *ModelProvider) { p.Key = nil }, "key is required"},
		"a key from nowhere":   {func(_ *ModelAccess, p *ModelProvider) { p.Key.Name = "other" }, "not among the secrets"},
		"a key without entry":  {func(_ *ModelAccess, p *ModelProvider) { p.Key.Key = "" }, "several entries"},
		"no model":             {func(_ *ModelAccess, p *ModelProvider) { p.Models = nil }, "1 to 64 entries"},
		"a model with a space": {func(_ *ModelAccess, p *ModelProvider) { p.Models[0].Name = "a b" }, "not the identifier"},
		"a negative price":     {func(_ *ModelAccess, p *ModelProvider) { p.Models[0].Price.Output = -1 }, "a price must be"},
		"no price":             {func(_ *ModelAccess, p *ModelProvider) { p.Models[0].Price = nil }, "needs the price"},
		"an empty budget":      {func(m *ModelAccess, _ *ModelProvider) { m.Budget = &ModelBudget{} }, "needs tokens_per_day or"},
		"a negative budget":    {func(m *ModelAccess, _ *ModelProvider) { m.Budget.TokensPerDay = -1 }, "must be between"},
		"a format of its own":  {func(_ *ModelAccess, p *ModelProvider) { p.Format = "openai" }, "does not know"},
		"itself":               {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.Workload = "agent" }, "its own model provider"},
		"two places": {func(_ *ModelAccess, p *ModelProvider) {
			custom(p)
			p.Workload, p.BaseURL = "llama", "https://a.example"
		}, "cannot be combined"},
		"plain text":          {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "http://llm.example.com/v1" }, "must use https"},
		"another scheme":      {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "ftp://10.0.0.5/v1" }, "must use https"},
		"this host":           {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "http://127.0.0.1:8080/v1" }, "the node itself"},
		"cloud metadata":      {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "http://169.254.169.254/latest" }, "the node itself"},
		"a password in it":    {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "https://a:b@llm.example.com" }, "must be a URL like"},
		"a query in it":       {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "https://llm.example.com/?a=b" }, "must be a URL like"},
		"a way up in it":      {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "https://llm.example.com/a/../b" }, "path of base_url"},
		"a name inside a4s":   {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL = "https://llama.a4s.internal/v1" }, "inside a4s"},
		"a path for a region": {func(_ *ModelAccess, p *ModelProvider) { p.BaseURL = "https://eu.example.com/v1" }, "without a path"},
		"a third format":      {func(_ *ModelAccess, p *ModelProvider) { custom(p); p.BaseURL, p.Format = "https://a.example", "soap" }, "format must be"},
	} {
		t.Run(name, func(t *testing.T) {
			w := workloadWithModels()
			each.change(w.Models, &w.Models.Providers[0])
			if err := validateGroup(w); err == nil || !strings.Contains(err.Error(), each.says) {
				t.Errorf("got %v, want a refusal with %q", err, each.says)
			}
		})
	}
	short := workloadWithModels()
	short.Containers = nil
	if err := validateForms(short); err == nil {
		t.Error("a workload without containers would lose its models without a word")
	}
}

func TestModelEndpoints(t *testing.T) {
	for name, each := range map[string]struct {
		provider ModelProvider
		want     ModelEndpoint
	}{
		"known":          {ModelProvider{Name: "zai"}, ModelEndpoint{Base: "https://api.z.ai", OpenAI: "/api/paas/v4", Anthropic: "/api/anthropic"}},
		"another region": {ModelProvider{Name: "moonshot", BaseURL: "https://api.moonshot.cn/"}, ModelEndpoint{Base: "https://api.moonshot.cn", OpenAI: "/v1", Anthropic: "/anthropic"}},
		"custom":         {ModelProvider{Name: "own", BaseURL: "https://LLM.example.com:8443/v1/"}, ModelEndpoint{Base: "https://llm.example.com:8443", OpenAI: "/v1"}},
		"custom, anthropic": {ModelProvider{Name: "own", BaseURL: "https://llm.example.com", Format: ModelFormatAnthropic},
			ModelEndpoint{Base: "https://llm.example.com", Anthropic: "/"}},
		"in the own network": {ModelProvider{Name: "own", BaseURL: "http://10.0.0.5:8000/v1"}, ModelEndpoint{Base: "http://10.0.0.5:8000", OpenAI: "/v1"}},
		"a workload":         {ModelProvider{Name: "own", Workload: "llama"}, ModelEndpoint{Workload: "llama", OpenAI: "/v1", Anthropic: "/"}},
	} {
		if got, err := each.provider.Endpoint(); err != nil || got != each.want {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	for _, name := range KnownModelProviders() {
		provider := ModelProvider{Name: name, BaseURL: modelProviders[name].Base}
		if got, err := provider.Endpoint(); err != nil || got != modelProviders[name] {
			t.Errorf("the address of %s is not one that a goal could have: %v", name, err)
		}
	}
}

func TestModelPrices(t *testing.T) {
	usage := ModelUsage{Input: 1_000_000, CachedInput: 2_000_000, CacheWrite: 1_000_000, Output: 500_000}
	if got := (&ModelPrice{Input: 4000, CachedInput: 200, CacheWrite: 5000, Output: 20000}).CostNanos(usage); got != 19_400*NanosPerMilli {
		t.Errorf("cost %d", got)
	}
	// Without prices of their own, both kinds of cached input cost what input does.
	if got := (&ModelPrice{Input: 1000}).CostNanos(usage); got != 4000*NanosPerMilli {
		t.Errorf("cost %d", got)
	}
	if got := (*ModelPrice)(nil).CostNanos(usage); got != 0 {
		t.Errorf("cost %d without a price", got)
	}
}

// Whoever changes what an agent may call changes the workload. One without models is what it
// was before there were any, so its copies stay.
func TestModelsArePartOfTheVersion(t *testing.T) {
	w := workloadWithModels()
	before := w.Digest()
	w.Models.Budget.TokensPerDay++
	if w.Digest() == before {
		t.Error("a changed budget would reach no replica")
	}
	w.Models = nil
	raw, err := json.Marshal(w)
	if err != nil || strings.Contains(string(raw), "models") {
		t.Errorf("a workload without models mentions them: %s", raw)
	}
}

func TestValidateHostRules(t *testing.T) {
	for host, says := range map[string]string{
		"api.github.com": "", "*.example.com": "", "xn--bcher-kva.example": "", "_dmarc.example.com": "",
		"API.github.com": "not a host name", "github": "not a host name", "10.0.0.1": "not a host name", "*": "not a host name",
		"*.com": "not a host name", "a.*.com": "not a host name", "https://a.com": "not a host name", "a.com/": "not a host name",
		"a..com": "not a host name", ".com": "not a host name", "a.com.": "not a host name", "-a.com": "not a host name",
		"db.a4s.internal": "to_workload", "*.a4s.internal": "to_workload", "x.svc.cluster.local": "to_workload",
	} {
		policy := NetworkPolicy{Workload: "agent", Egress: []EgressRule{{ToHost: host, Port: 443}}}
		err := policy.Validate()
		if says == "" && err != nil || says != "" && (err == nil || !strings.Contains(err.Error(), says)) {
			t.Errorf("%s: %v", host, err)
		}
	}
	for _, rule := range []EgressRule{{ToHost: "a.example"}, {ToHost: "a.example", ToWorkload: "db", Port: 1}, {ToHost: "a.example", ToCIDR: "10.0.0.0/8", Port: 1}, {ToHost: "a.example", AnyPort: true}} {
		if err := (NetworkPolicy{Workload: "agent", Egress: []EgressRule{rule}}).Validate(); err == nil {
			t.Errorf("%+v is accepted", rule)
		}
	}
	compiled, err := CompilePolicies(World{}, nil, []NetworkPolicy{{Workload: "agent", Egress: []EgressRule{{ToHost: "a.example", Port: 443}}}}, "alpha")
	if err != nil || compiled.Validate() != nil || compiled.Workloads[0].Egress[0].Host != "a.example" {
		t.Errorf("%+v, %v", compiled, err)
	}
	compiled.Workloads[0].Ingress = []Opening{{Host: "a.example", Port: 443}}
	if compiled.Validate() == nil {
		t.Error("nobody can tell who connects by a name")
	}
}
