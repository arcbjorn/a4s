package control

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Language models that a workload calls.
//
// Most agents call a model over the internet, with a key that costs money. Given both, the
// program in the container can disclose the one and use the other for anything else, and a
// program that takes instructions from what it reads will be asked to. So the goal says which
// models a workload may call, and the node calls them: it holds the key, lets nothing else
// through, and counts what is used.
//
// Every provider here speaks one of two formats, that of OpenAI or that of Anthropic, and
// clients exist for both. The node passes requests on as they are and does not translate.

// ModelAccess gives a workload access to language models through the model gateway of its
// node. The containers get no key and need no internet access.
type ModelAccess struct {
	// Required. Providers that the workload can use, 1 to 16.
	Providers []ModelProvider `json:"providers"`
	// Daily limits. Default: none. Usage is measured either way.
	Budget *ModelBudget `json:"budget,omitempty"`
}

// ModelProvider is a service that runs language models: a known one, any other one with an
// OpenAI- or Anthropic-compatible API, or a workload.
type ModelProvider struct {
	// Required. A known provider: `anthropic`, `deepseek`, `gemini`, `groq`, `minimax`,
	// `mistral`, `moonshot`, `openai`, `openrouter`, `qwen`, `xai` or `zai`. For any other
	// name, set BaseURL or Workload. The name is the first part of the path at the gateway.
	Name string `json:"name"`
	// Required. Models that the workload can call, 1 to 64. All others are rejected.
	Models []ModelGrant `json:"models"`
	// API key, as an entry in `secrets` of the workload. The node adds it to each request.
	// Required for a known provider.
	Key *SecretKey `json:"key,omitempty"`
	// Address of the API. For a known provider, scheme and host of another region, as in
	// `https://api.moonshot.cn`. Otherwise the base URL in the documentation of the provider,
	// as in `https://llm.example.com/v1`. Requires HTTPS, except for a private IPv4 address.
	BaseURL string `json:"base_url,omitempty"`
	// API format at BaseURL: `openai` (default) or `anthropic`. Rejected for a known provider.
	Format string `json:"format,omitempty"`
	// Workload that serves the models, instead of BaseURL. If it has a network policy, its
	// `ingress` must allow the connection.
	Workload string `json:"workload,omitempty"`
}

// ModelGrant is a model that a workload can call.
type ModelGrant struct {
	// Required. Identifier of the model at the provider, or `*` for all models.
	Name string `json:"name"`
	// Price of the model. Required for a budget with `cost_millis_per_day`.
	Price *ModelPrice `json:"price,omitempty"`
}

// ModelPrice is what a million tokens cost, in thousandths of a currency unit: 4000 is 4.00.
// a4s has no price list, because prices change.
type ModelPrice struct {
	// Input tokens.
	Input int `json:"input"`
	// Input tokens that the provider read from its cache. Default: the price of Input.
	CachedInput int `json:"cached_input,omitempty"`
	// Input tokens that the provider wrote to its cache. Default: the price of Input.
	CacheWrite int `json:"cache_write,omitempty"`
	// Output tokens, including reasoning.
	Output int `json:"output"`
}

// ModelBudget limits what a workload uses per day, in UTC. The gateway rejects requests with
// status 429 once a limit is reached. Each node counts for the replicas that it runs.
type ModelBudget struct {
	// Maximum number of tokens per day: input, cached input and output.
	TokensPerDay int64 `json:"tokens_per_day,omitempty"`
	// Maximum cost per day, in thousandths of a currency unit. Requires a `price` for each
	// model.
	CostMillisPerDay int64 `json:"cost_millis_per_day,omitempty"`
}

// The two formats of requests to a model.
const (
	ModelFormatOpenAI    = "openai"
	ModelFormatAnthropic = "anthropic"
)

// AnyModel stands for every model of a provider.
const AnyModel = "*"

const (
	maxModelProviders = 16
	maxModelGrants    = 64
	maxModelPrice     = 100_000_000
	maxModelBudget    = 1_000_000_000_000
)

// ModelEndpoint is where a provider is reached.
type ModelEndpoint struct {
	// Base is scheme and host. It is empty for a workload.
	Base string
	// Workload serves the models.
	Workload string
	// OpenAI and Anthropic are the paths below which a client of that format expects its
	// endpoints. An empty one says that the provider does not have the format.
	OpenAI, Anthropic string
	// SilentStreams says that the provider reports usage in every stream, and refuses the
	// option that asks others to.
	SilentStreams bool
}

// modelProviders are the known ones. What is here was checked against the providers, and a
// goal can always say otherwise with base_url.
var modelProviders = map[string]ModelEndpoint{
	"anthropic":  {Base: "https://api.anthropic.com", Anthropic: "/"},
	"deepseek":   {Base: "https://api.deepseek.com", OpenAI: "/", Anthropic: "/anthropic"},
	"gemini":     {Base: "https://generativelanguage.googleapis.com", OpenAI: "/v1beta/openai"},
	"groq":       {Base: "https://api.groq.com", OpenAI: "/openai/v1"},
	"minimax":    {Base: "https://api.minimax.io", OpenAI: "/v1", Anthropic: "/anthropic"},
	"mistral":    {Base: "https://api.mistral.ai", OpenAI: "/v1", SilentStreams: true},
	"moonshot":   {Base: "https://api.moonshot.ai", OpenAI: "/v1", Anthropic: "/anthropic"},
	"openai":     {Base: "https://api.openai.com", OpenAI: "/v1"},
	"openrouter": {Base: "https://openrouter.ai", OpenAI: "/api/v1", Anthropic: "/api"},
	"qwen":       {Base: "https://dashscope-intl.aliyuncs.com", OpenAI: "/compatible-mode/v1", Anthropic: "/apps/anthropic"},
	"xai":        {Base: "https://api.x.ai", OpenAI: "/v1"},
	"zai":        {Base: "https://api.z.ai", OpenAI: "/api/paas/v4", Anthropic: "/api/anthropic"},
}

// KnownModelProviders lists the providers whose address a4s knows.
func KnownModelProviders() []string { return sortedNames(modelProviders) }

// Known reports whether a4s knows the address of the provider.
func (p ModelProvider) Known() bool {
	_, known := modelProviders[p.Name]
	return known && p.Workload == ""
}

// Endpoint is where the node reaches the provider.
func (p ModelProvider) Endpoint() (ModelEndpoint, error) {
	if p.Workload != "" {
		// What serves models on a server of one's own has both formats at these paths, or
		// that of OpenAI alone.
		return ModelEndpoint{Workload: p.Workload, OpenAI: "/v1", Anthropic: "/"}, nil
	}
	known, is := modelProviders[p.Name]
	if p.BaseURL == "" {
		if !is {
			return ModelEndpoint{}, fmt.Errorf("a4s does not know it; set base_url or workload, or use one of %s", joined(KnownModelProviders()))
		}
		return known, nil
	}
	base, err := url.Parse(p.BaseURL)
	if err != nil || base.Host == "" || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Opaque != "" {
		return ModelEndpoint{}, errors.New("base_url must be a URL like https://llm.example.com/v1")
	}
	if err := reachableForModels(base); err != nil {
		return ModelEndpoint{}, err
	}
	at, path := base.Scheme+"://"+strings.ToLower(base.Host), strings.TrimSuffix(base.Path, "/")
	if is {
		if path != "" {
			return ModelEndpoint{}, errors.New("base_url of a known provider is scheme and host, without a path")
		}
		known.Base = at
		return known, nil
	}
	if !cleanModelPath.MatchString(path) {
		return ModelEndpoint{}, errors.New("the path of base_url can have letters, digits, dots, dashes and underscores")
	}
	if path == "" {
		path = "/"
	}
	if p.Format == ModelFormatAnthropic {
		return ModelEndpoint{Base: at, Anthropic: path}, nil
	}
	return ModelEndpoint{Base: at, OpenAI: path}, nil
}

var (
	cleanModelPath = regexp.MustCompile(`^(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)
	modelPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,254}$`)
)

// reachableForModels keeps keys and prompts off the internet in plain text, and the gateway off
// the services of its own node. The gateway is a program of the node, so it could reach them.
func reachableForModels(base *url.URL) error {
	address, err := netip.ParseAddr(base.Hostname())
	if err == nil {
		if !address.Is4() {
			return errors.New("base_url takes a name or an IPv4 address")
		}
		if address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsUnspecified() || address.IsMulticast() {
			return errors.New("base_url leads to the node itself; name the workload that serves the models")
		}
		if (base.Scheme == "http" || base.Scheme == "https") && IsPrivateRange(netip.PrefixFrom(address, 32)) {
			return nil
		}
	} else if err := validateHostName(strings.ToLower(base.Hostname())); err != nil {
		return fmt.Errorf("base_url: %w", err)
	}
	if base.Scheme != "https" {
		return errors.New("base_url must use https, except for a private IPv4 address")
	}
	return nil
}

// ValidModel reports whether a name could be that of a model.
func ValidModel(name string) bool { return modelPattern.MatchString(name) }

// Grant returns the entry that lets the workload call a model.
func (p ModelProvider) Grant(model string) (ModelGrant, bool) {
	for _, name := range []string{model, AnyModel} {
		if at := slices.IndexFunc(p.Models, func(grant ModelGrant) bool { return grant.Name == name }); at >= 0 {
			return p.Models[at], true
		}
	}
	return ModelGrant{}, false
}

// Provider returns one by its name.
func (m *ModelAccess) Provider(name string) (ModelProvider, bool) {
	if m != nil {
		for _, provider := range m.Providers {
			if provider.Name == name {
				return provider, true
			}
		}
	}
	return ModelProvider{}, false
}

// ModelUsage counts tokens. No token is in two of the counts.
type ModelUsage struct {
	Input       int64 `json:"input"`
	CachedInput int64 `json:"cached_input,omitempty"`
	CacheWrite  int64 `json:"cache_write,omitempty"`
	Output      int64 `json:"output"`
}

// Total is all tokens together.
func (u ModelUsage) Total() int64 { return u.Input + u.CachedInput + u.CacheWrite + u.Output }

// Add returns the sum of two counts.
func (u ModelUsage) Add(other ModelUsage) ModelUsage {
	return ModelUsage{
		Input: u.Input + other.Input, CachedInput: u.CachedInput + other.CachedInput,
		CacheWrite: u.CacheWrite + other.CacheWrite, Output: u.Output + other.Output,
	}
}

// CostNanos is what the tokens cost, in billionths of a currency unit, which is exact. It is
// nothing without a price.
func (p *ModelPrice) CostNanos(usage ModelUsage) int64 {
	if p == nil {
		return 0
	}
	cached, written := p.CachedInput, p.CacheWrite
	if cached == 0 {
		cached = p.Input
	}
	if written == 0 {
		written = p.Input
	}
	return usage.Input*int64(p.Input) + usage.CachedInput*int64(cached) + usage.CacheWrite*int64(written) + usage.Output*int64(p.Output)
}

// NanosPerMilli converts what CostNanos returns to thousandths.
const NanosPerMilli = 1_000_000

// validateModels checks what a workload says about models, and which secrets that takes.
func validateModels(w WorkloadSpec, has sources) error {
	if w.Models == nil {
		return nil
	}
	if len(w.Models.Providers) == 0 || len(w.Models.Providers) > maxModelProviders {
		return fmt.Errorf("models needs 1 to %d providers", maxModelProviders)
	}
	seen := make(map[string]bool)
	for _, provider := range w.Models.Providers {
		if !namePattern.MatchString(provider.Name) {
			return fmt.Errorf("model provider name %q must be lowercase DNS-style text", provider.Name)
		}
		if seen[provider.Name] {
			return fmt.Errorf("model provider %q is there twice", provider.Name)
		}
		seen[provider.Name] = true
		if err := provider.validate(w, has); err != nil {
			return fmt.Errorf("model provider %q: %w", provider.Name, err)
		}
	}
	return w.Models.validateBudget()
}

func (p ModelProvider) validate(w WorkloadSpec, has sources) error {
	switch {
	case p.Workload != "" && (p.BaseURL != "" || p.Format != ""):
		return errors.New("workload cannot be combined with base_url or format")
	case p.Workload != "" && !namePattern.MatchString(p.Workload):
		return fmt.Errorf("workload %q must be lowercase DNS-style text", p.Workload)
	case p.Workload == w.Name:
		return errors.New("a workload cannot be its own model provider")
	case p.Format != "" && p.Known():
		return errors.New("format is for a provider that a4s does not know")
	case p.Format != "" && p.Format != ModelFormatOpenAI && p.Format != ModelFormatAnthropic:
		return fmt.Errorf("format must be %q or %q, not %q", ModelFormatOpenAI, ModelFormatAnthropic, p.Format)
	case p.Known() && p.Key == nil:
		return errors.New("key is required: name an entry in secrets")
	}
	if _, err := p.Endpoint(); err != nil {
		return err
	}
	if p.Key != nil {
		if err := has.takeSecret(p.Key.Name, p.Key.Key); err != nil {
			return err
		}
	}
	if len(p.Models) == 0 || len(p.Models) > maxModelGrants {
		return fmt.Errorf("models needs 1 to %d entries, or %q for all", maxModelGrants, AnyModel)
	}
	seen := make(map[string]bool)
	for _, model := range p.Models {
		if model.Name != AnyModel && !modelPattern.MatchString(model.Name) {
			return fmt.Errorf("%q is not the identifier of a model", model.Name)
		}
		if seen[model.Name] {
			return fmt.Errorf("model %q is there twice", model.Name)
		}
		seen[model.Name] = true
		if price := model.Price; price != nil {
			for _, amount := range []int{price.Input, price.CachedInput, price.CacheWrite, price.Output} {
				if amount < 0 || amount > maxModelPrice {
					return fmt.Errorf("model %q: a price must be between 0 and %d", model.Name, maxModelPrice)
				}
			}
		}
	}
	return nil
}

func (m *ModelAccess) validateBudget() error {
	budget := m.Budget
	if budget == nil {
		return nil
	}
	if budget.TokensPerDay < 0 || budget.TokensPerDay > maxModelBudget || budget.CostMillisPerDay < 0 || budget.CostMillisPerDay > maxModelBudget {
		return fmt.Errorf("the limits of a model budget must be between 1 and %d", int64(maxModelBudget))
	}
	if budget.TokensPerDay == 0 && budget.CostMillisPerDay == 0 {
		return errors.New("a model budget needs tokens_per_day or cost_millis_per_day")
	}
	if budget.CostMillisPerDay == 0 {
		return nil
	}
	for _, provider := range m.Providers {
		for _, model := range provider.Models {
			if model.Price == nil {
				return fmt.Errorf("cost_millis_per_day needs the price of model %q of provider %q", model.Name, provider.Name)
			}
		}
	}
	return nil
}
