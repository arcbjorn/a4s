package control

import (
	"encoding/json"
	"fmt"
	"net/textproto"
	"path"
	"regexp"
	"strings"
)

const (
	maxRouteRules      = 32
	maxRouteRuleLength = 256
)

var (
	// rulePathPattern leaves out what a gateway reads as more than a character: other
	// wildcards, escapes, and placeholders.
	rulePathPattern   = regexp.MustCompile(`^/[A-Za-z0-9._~!$&'()+,;=:@/-]*\*?$`)
	headerNamePattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

// probeHeaders are on the request that finds out whether a route answers.
var probeHeaders = map[string]bool{"Host": true, "User-Agent": true, "Accept-Encoding": true, "Connection": true}

// Pattern is what a header's whole value has to match for a request to be passed on.
// Empty means that no value will do.
func (r RouteRule) Pattern() string {
	if r.Unless == "" {
		return ""
	}
	return "^(?:" + r.Unless + ")$"
}

// RulesFingerprint identifies what a gateway is to block. It is empty for nothing.
func RulesFingerprint(rules []RouteRule) string {
	if len(rules) == 0 {
		return ""
	}
	// Strings always marshal.
	raw, _ := json.Marshal(rules)
	return digestOf(string(raw))
}

func validateRouteRules(rules []RouteRule, below string) error {
	if len(rules) > maxRouteRules {
		return fmt.Errorf("route blocks more than %d kinds of requests", maxRouteRules)
	}
	for i, rule := range rules {
		if err := rule.validate(below); err != nil {
			return fmt.Errorf("route block %d: %w", i+1, err)
		}
	}
	return nil
}

// validate checks a rule of a route that begins at a path, or at the start of its host if
// that is empty.
func (r RouteRule) validate(below string) error {
	if r.Path == "" && r.Header == "" {
		return fmt.Errorf("a path or a header is required")
	}
	if len(r.Path)+len(r.Header)+len(r.Unless) > maxRouteRuleLength {
		return fmt.Errorf("it is longer than %d characters", maxRouteRuleLength)
	}
	if r.Path != "" {
		// A gateway cleans the path of a request before it compares, so one that is
		// not clean would never match.
		plain := strings.TrimSuffix(r.Path, "*")
		if !rulePathPattern.MatchString(r.Path) || path.Clean(plain) != plain && path.Clean(plain)+"/" != plain {
			return fmt.Errorf("path %q must be a plain absolute path, with a * at most at its end", r.Path)
		}
		// The rest of the host belongs to other goals.
		if below != "" && r.Path != below && !strings.HasPrefix(r.Path, below+"/") {
			return fmt.Errorf("path %q is not below %q, where the route begins", r.Path, below)
		}
	}
	if r.Header != "" && !headerNamePattern.MatchString(r.Header) {
		return fmt.Errorf("header %q must be letters, digits, and dashes", r.Header)
	}
	if r.Unless != "" {
		if r.Header == "" {
			return fmt.Errorf("unless is about the value of a header, and none is named")
		}
		// Compiled as it was written. Inside of a group, one with a stray bracket
		// could pass and mean something else.
		if _, err := regexp.Compile(r.Unless); err != nil {
			return fmt.Errorf("unless is not a regular expression: %w", err)
		}
	}
	// The gateway's own 404 would look like an answer of the workload.
	start := r.Path == "" || r.Path == below || below == "" && (r.Path == "/" || r.Path == "/*")
	if start && (r.Header == "" || probeHeaders[textproto.CanonicalMIMEHeaderKey(r.Header)]) {
		return fmt.Errorf("it would block the request that checks whether the route answers")
	}
	return nil
}
