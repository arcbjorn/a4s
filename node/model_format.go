package node

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// What the model gateway knows about the two formats: where a request names its model, and
// where an answer says what it has used. Everything else passes as it is.

// modelCall is one kind of request that workloads can make.
type modelCall struct {
	format string
	// list says that it asks for the models, and free that nothing is used.
	list, free bool
	// chat says that a stream reports usage only when it is asked to.
	chat bool
	// limits are the fields that limit the answer. Others of that kind mean nothing here.
	limits []string
}

// modelCalls are the endpoints that the gateway serves, by format. The key of a provider opens
// more than that, such as files, finished batches and the keys of others, which is no business
// of a workload that may call a model.
var modelCalls = map[string]map[string]modelCall{
	control.ModelFormatOpenAI: {
		"POST /chat/completions": {format: control.ModelFormatOpenAI, chat: true, limits: []string{"max_completion_tokens", "max_tokens"}},
		"POST /completions":      {format: control.ModelFormatOpenAI, chat: true, limits: []string{"max_tokens"}},
		"POST /responses":        {format: control.ModelFormatOpenAI, limits: []string{"max_output_tokens"}},
		"POST /embeddings":       {format: control.ModelFormatOpenAI},
		"GET /models":            {format: control.ModelFormatOpenAI, list: true},
	},
	control.ModelFormatAnthropic: {
		"POST /v1/messages":              {format: control.ModelFormatAnthropic, limits: []string{"max_tokens"}},
		"POST /v1/messages/count_tokens": {format: control.ModelFormatAnthropic, free: true},
		"GET /v1/models":                 {format: control.ModelFormatAnthropic, list: true},
	},
}

// findModelCall tells what a request to a provider is for, by the path behind its name.
func findModelCall(endpoint control.ModelEndpoint, method, path string) (modelCall, bool) {
	for _, offered := range []struct{ format, root string }{
		{control.ModelFormatOpenAI, endpoint.OpenAI}, {control.ModelFormatAnthropic, endpoint.Anthropic},
	} {
		if offered.root == "" {
			continue
		}
		rest, below := strings.CutPrefix(path, strings.TrimSuffix(offered.root, "/"))
		if !below {
			continue
		}
		if call, known := modelCalls[offered.format][method+" "+rest]; known {
			return call, true
		}
	}
	return modelCall{}, false
}

// modelRequest is what the gateway has to know about the body of a request.
type modelRequest struct {
	model string
	// others are further models that the request lets the provider use.
	others []string
	// output is the longest answer that the request allows, and zero if it does not say.
	output int64
	// asked says that the gateway asked for the usage and the client did not.
	asked bool
	// parts are the body as it is sent on. All but a few bytes of it is what the client sent.
	parts [][]byte
}

func (r modelRequest) length() int64 {
	length := int64(0)
	for _, part := range r.parts {
		length += int64(len(part))
	}
	return length
}

func (r modelRequest) reader() io.Reader {
	readers := make([]io.Reader, len(r.parts))
	for i, part := range r.parts {
		readers[i] = bytes.NewReader(part)
	}
	return io.MultiReader(readers...)
}

// modelFields are the ones that the gateway reads.
var modelFields = []string{
	"model", "models", "fallbacks", "tools", "background", "stream", "stream_options",
	"max_tokens", "max_completion_tokens", "max_output_tokens", "n", "best_of",
}

// readModelRequest reads a request. What a provider could understand in another way than the
// gateway is refused.
func readModelRequest(raw []byte, call modelCall, silent bool) (modelRequest, error) {
	if !json.Valid(raw) {
		return modelRequest{}, errors.New("the body is not valid JSON")
	}
	fields, err := fieldsOf(raw)
	if err != nil {
		return modelRequest{}, fmt.Errorf("the body: %w", err)
	}
	values := make(map[string][]byte, len(fields))
	for _, field := range fields {
		if err := inOneCase(field.name, modelFields); err != nil {
			return modelRequest{}, err
		}
		values[field.name] = field.value
	}
	request := modelRequest{}
	if err := json.Unmarshal(values["model"], &request.model); err != nil || request.model == "" {
		return modelRequest{}, errors.New("the body names no model")
	}
	if request.others, err = furtherModels(values); err != nil {
		return modelRequest{}, err
	}
	background, err := yesOrNo(values, "background")
	if err != nil {
		return modelRequest{}, err
	}
	if background {
		return modelRequest{}, errors.New("the model gateway does not support background responses, because it could not count what they use")
	}
	stream, err := yesOrNo(values, "stream")
	if err != nil {
		return modelRequest{}, err
	}
	for _, name := range call.limits {
		request.output = max(request.output, wholeNumber(values[name], 1_000_000_000))
	}
	if call.chat {
		request.output *= max(1, wholeNumber(values["n"], 1000), wholeNumber(values["best_of"], 1000))
	}
	options := values["stream_options"]
	if stream && call.chat && !silent {
		if options, request.asked, err = askForUsage(options); err != nil {
			return modelRequest{}, err
		}
	}
	request.parts = append(request.parts, []byte("{"))
	written := 0
	write := func(name string, value []byte) {
		key, _ := json.Marshal(name)
		if written++; written > 1 {
			key = append([]byte(","), key...)
		}
		request.parts = append(request.parts, append(key, ':'), value)
	}
	for _, field := range fields {
		if field.name != "stream_options" {
			write(field.name, field.value)
		}
	}
	if options != nil {
		write("stream_options", options)
	}
	request.parts = append(request.parts, []byte("}"))
	return request, nil
}

// inOneCase refuses a name that a server which does not care about case takes for another one.
func inOneCase(name string, known []string) error {
	for _, each := range known {
		if name != each && strings.EqualFold(name, each) {
			return fmt.Errorf("the body has a field %q; write it as %q", name, each)
		}
	}
	return nil
}

func yesOrNo(values map[string][]byte, name string) (bool, error) {
	raw := values[name]
	if isNull(raw) {
		return false, nil
	}
	var value bool
	if json.Unmarshal(raw, &value) != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return value, nil
}

func wholeNumber(raw []byte, most float64) int64 {
	var number float64
	if len(raw) == 0 || json.Unmarshal(raw, &number) != nil || number < 1 {
		return 0
	}
	return int64(min(number, most))
}

// askForUsage has a stream report what was used, and reports whether that is new.
func askForUsage(options []byte) ([]byte, bool, error) {
	var fields []jsonField
	if !isNull(options) {
		var err error
		if fields, err = fieldsOf(options); err != nil {
			return nil, false, fmt.Errorf("stream_options: %w", err)
		}
	}
	out := []byte(`{"include_usage":true`)
	asked := true
	for _, field := range fields {
		if err := inOneCase(field.name, []string{"include_usage"}); err != nil {
			return nil, false, err
		}
		if field.name == "include_usage" {
			asked = !bytes.Equal(field.value, []byte("true"))
			continue
		}
		key, _ := json.Marshal(field.name)
		out = append(append(append(append(out, ','), key...), ':'), field.value...)
	}
	return append(out, '}'), asked, nil
}

// furtherModels finds the models that a request names beside its own: those to fall back to,
// and those that a tool of the provider calls.
func furtherModels(values map[string][]byte) ([]string, error) {
	var names []string
	for _, field := range []string{"models", "fallbacks", "tools"} {
		raw := values[field]
		// "default" leaves the choice to the provider.
		if isNull(raw) || field == "fallbacks" && bytes.Equal(raw, []byte(`"default"`)) {
			continue
		}
		entries, err := entriesOf(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		for _, entry := range entries {
			name := entry
			if entry[0] == '{' {
				fields, err := fieldsOf(entry)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", field, err)
				}
				name = nil
				for _, each := range fields {
					if err := inOneCase(each.name, []string{"model"}); err != nil {
						return nil, err
					}
					if each.name == "model" {
						name = each.value
					}
				}
				if isNull(name) {
					continue
				}
			}
			var model string
			if json.Unmarshal(name, &model) != nil {
				return nil, fmt.Errorf("%s: an entry names a model that is not text", field)
			}
			names = append(names, model)
		}
	}
	return names, nil
}

// reportedUsage has the names of both formats, and those that some providers have of their own.
type reportedUsage struct {
	// OpenAI, chat completions. The prompt includes what came from the cache.
	Prompt        *int64 `json:"prompt_tokens"`
	Completion    int64  `json:"completion_tokens"`
	Total         int64  `json:"total_tokens"`
	PromptDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CacheHit int64 `json:"prompt_cache_hit_tokens"`
	// OpenAI, responses. The input includes what came from the cache.
	Input        *int64 `json:"input_tokens"`
	Output       int64  `json:"output_tokens"`
	InputDetails *struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	// Anthropic. The input is what did not come from the cache.
	CacheRead    int64 `json:"cache_read_input_tokens"`
	CacheCreated int64 `json:"cache_creation_input_tokens"`
	// Iterations are the single steps of a request, some of them with another model, which
	// the sums above leave out.
	Iterations []struct {
		Model string `json:"model"`
		reportedStep
	} `json:"iterations"`
}

type reportedStep struct {
	Input        int64 `json:"input_tokens"`
	Output       int64 `json:"output_tokens"`
	CacheRead    int64 `json:"cache_read_input_tokens"`
	CacheCreated int64 `json:"cache_creation_input_tokens"`
}

// count returns the tokens by model, with the model that was asked for as an empty name, and
// nothing if there is no usage in it.
func (u *reportedUsage) count(format string) map[string]control.ModelUsage {
	if u == nil {
		return nil
	}
	if format == control.ModelFormatAnthropic {
		var input int64
		if u.Input != nil {
			input = *u.Input
		}
		whole := control.ModelUsage{Input: input, CachedInput: u.CacheRead, CacheWrite: u.CacheCreated, Output: u.Output}
		steps, sum := make(map[string]control.ModelUsage), control.ModelUsage{}
		for _, step := range u.Iterations {
			used := control.ModelUsage{Input: step.Input, CachedInput: step.CacheRead, CacheWrite: step.CacheCreated, Output: step.Output}
			name := step.Model
			if !control.ValidModel(name) {
				name = ""
			}
			steps[name], sum = steps[name].Add(used), sum.Add(used)
		}
		if sum.Total() >= whole.Total() && sum.Total() > 0 {
			return positive(steps)
		}
		return positive(map[string]control.ModelUsage{"": whole})
	}
	var input, output, cached int64
	switch {
	case u.Prompt != nil:
		input, output, cached = *u.Prompt, u.Completion, max(u.PromptDetails.Cached, u.CacheHit)
		// Some leave reasoning out of the completion and have it in the total alone.
		output = max(output, u.Total-input)
	case u.Input != nil:
		input, output = *u.Input, max(u.Output, u.Total-*u.Input)
		if u.InputDetails != nil {
			cached = u.InputDetails.Cached
		}
	default:
		return nil
	}
	cached = min(max(cached, 0), max(input, 0))
	return positive(map[string]control.ModelUsage{"": {Input: input - cached, CachedInput: cached, Output: output}})
}

// maxReportedTokens is far more than one request can use.
const maxReportedTokens = 1_000_000_000

// positive takes only numbers that can be true. What is wrong must not lower a count.
func positive(counts map[string]control.ModelUsage) map[string]control.ModelUsage {
	total := int64(0)
	for model, used := range counts {
		for _, number := range []*int64{&used.Input, &used.CachedInput, &used.CacheWrite, &used.Output} {
			*number = min(max(*number, 0), maxReportedTokens)
		}
		counts[model] = used
		total += used.Total()
	}
	if total == 0 {
		return nil
	}
	return counts
}

// maxHeldEvent is the longest event that is held back to be looked at as a whole.
const maxHeldEvent = 64 << 10

// modelStream passes a stream of events on and notes what it says about usage.
type modelStream struct {
	format string
	// drop leaves out the event with the usage, for a client that did not ask for it.
	drop bool
	// usage is the last that was reported, and bytes how much of an answer there was.
	usage map[string]control.ModelUsage
	bytes int64
}

// copy returns when the stream ends, or cannot be passed on.
func (s *modelStream) copy(to io.Writer, flush func() error, from io.Reader) error {
	reader := bufio.NewReaderSize(from, 32<<10)
	var held bytes.Buffer
	finder, begins, data := &usageFinder{}, true, false
	release := func() error {
		if held.Len() == 0 {
			return nil
		}
		if _, err := to.Write(held.Bytes()); err != nil {
			return err
		}
		held.Reset()
		return flush()
	}
	whole := true
	for {
		line, err := reader.ReadSlice('\n')
		s.bytes += int64(len(line))
		if begins {
			var rest []byte
			if rest, data = bytes.CutPrefix(line, []byte("data:")); data {
				_, _ = finder.Write(rest)
			}
		} else if data {
			_, _ = finder.Write(line)
		}
		held.Write(line)
		ends := begins && err == nil && len(bytes.TrimRight(line, "\r\n")) == 0
		begins = err == nil
		if errors.Is(err, bufio.ErrBufferFull) {
			err = nil
		}
		if ends || err != nil {
			if counts := finder.usage().count(s.format); counts != nil {
				s.note(counts)
				if s.drop && whole && onlyUsage(held.Bytes()) {
					held.Reset()
				}
			}
			finder, whole = &usageFinder{}, true
		} else if held.Len() <= maxHeldEvent {
			continue
		} else {
			whole = false
		}
		if failed := release(); failed != nil {
			return failed
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// onlyUsage reports whether an event has nothing but the usage that the gateway asked for.
func onlyUsage(event []byte) bool {
	var data []byte
	for line := range bytes.Lines(event) {
		if rest, is := bytes.CutPrefix(line, []byte("data:")); is {
			data = append(data, rest...)
		}
	}
	var content struct {
		Usage   json.RawMessage    `json:"usage"`
		Choices *[]json.RawMessage `json:"choices"`
	}
	return json.Unmarshal(data, &content) == nil && !isNull(content.Usage) && content.Choices != nil && len(*content.Choices) == 0
}

// note takes a later report. The numbers of a stream only grow, and a later event leaves out
// what an earlier one said, so of each the larger counts.
func (s *modelStream) note(counts map[string]control.ModelUsage) {
	if len(counts) == 1 && len(s.usage) == 1 {
		if later, same := counts[""]; same {
			if before, had := s.usage[""]; had {
				s.usage = map[string]control.ModelUsage{"": {
					Input: max(before.Input, later.Input), CachedInput: max(before.CachedInput, later.CachedInput),
					CacheWrite: max(before.CacheWrite, later.CacheWrite), Output: max(before.Output, later.Output),
				}}
				return
			}
		}
	}
	s.usage = counts
}

// Estimates, for an answer that says nothing about usage and one that was cut off.
const (
	bytesPerToken = 3
	// unsaidOutput is what is held for a request that does not limit its answer.
	unsaidOutput = 32_000
	// tokensPerSecond is what a model may have produced without showing it.
	tokensPerSecond = 100
	// An image or a document is one long word in a request, and what it takes has nothing to
	// do with its length.
	encodedWord   = 8 << 10
	tokensPerWord = 2_000
)

func estimateInput(body []byte) int64 {
	tokens, counted, word := int64(0), 0, 0
	for i := 0; i <= len(body); i++ {
		if i < len(body) && encodes(body[i]) {
			word++
			continue
		}
		if word >= encodedWord && holdsFile(body[max(0, i-word-64):i-word]) {
			tokens += tokensPerWord
		} else {
			counted += word
		}
		counted, word = counted+1, 0
	}
	return tokens + int64(counted)/bytesPerToken
}

func encodes(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '+' || b == '/' || b == '='
}

// holdsFile tells by what comes before it whether a long word is a file. Text without a space
// would be a prompt that is hardly counted otherwise.
func holdsFile(before []byte) bool {
	return bytes.Contains(before, []byte("base64,")) || bytes.Contains(before, []byte(`"data"`))
}

func estimateOutput(limit, streamed int64, took time.Duration) int64 {
	if limit == 0 {
		limit = unsaidOutput
	}
	return max(streamed/bytesPerToken, min(limit, int64(took.Seconds()*tokensPerSecond)))
}

// modelError writes an error the way a client of the format expects it, so that a program
// shows the message instead of failing to read it.
func modelError(writer http.ResponseWriter, format string, status int, kind, message string) {
	var body any
	if format == control.ModelFormatAnthropic {
		body = map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}}
	} else {
		body = map[string]any{"error": map[string]any{"message": message, "type": kind, "code": kind, "param": nil}}
	}
	raw, _ := json.Marshal(body)
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_, _ = writer.Write(append(raw, '\n'))
}
