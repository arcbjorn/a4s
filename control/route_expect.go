package control

import (
	"fmt"
	"path"
	"slices"
	"strings"
)

// What a route has to answer.
//
// That a gateway passes a request on and gets some answer says nothing about the site. An
// update that breaks every page behind a working health endpoint would pass its trial, and
// the version that worked would be gone. So a goal may say what somebody who opens the site
// has to see. It is asked for through the gateway, by name and with TLS, and a route that
// answers something else counts as one that does not answer: the goal is not met, and a new
// image is undone.

// RouteCheck is one request and what has to come back.
type RouteCheck struct {
	// Path is what is asked for. Empty is where the route begins. One that the login
	// leaves open is asked for without the password.
	Path string `json:"path,omitempty"`
	// Status is what the answer has to have. Zero is 200.
	Status int `json:"status,omitempty"`
	// Contains has to be in the beginning of the answer, as it is written.
	Contains string `json:"contains,omitempty"`
	// Headers have to be there with exactly this value, or with any if that is "*".
	Headers map[string]string `json:"headers,omitempty"`
	// WithinMS is how long the answer may take until all of it is there.
	WithinMS int `json:"within_ms,omitempty"`
	// CertificateDays is for how long the certificate has to be good yet.
	CertificateDays int `json:"certificate_days,omitempty"`
}

const (
	maxRouteChecks  = 8
	maxLoginExcept  = 16
	maxCheckHeaders = 16
	// MaxCheckMS is less than the time one measurement of a route has.
	MaxCheckMS = 5000
	// maxCertificateDays is what a certificate that was issued today is still good for.
	maxCertificateDays = 60
)

func (r RouteSpec) validateExpect() error {
	if len(r.Expect) > maxRouteChecks {
		return fmt.Errorf("route expects more than %d answers", maxRouteChecks)
	}
	for i, check := range r.Expect {
		if err := check.validate(r); err != nil {
			return fmt.Errorf("route expect %d: %w", i+1, err)
		}
	}
	return nil
}

func (c RouteCheck) validate(route RouteSpec) error {
	if err := validateBelow(c.Path, route.Path); c.Path != "" && err != nil {
		return err
	}
	if strings.HasSuffix(c.Path, "*") {
		return fmt.Errorf("path %q has to be one that can be asked for", c.Path)
	}
	if c.Status != 0 && (c.Status < 200 || c.Status > 599) {
		return fmt.Errorf("status %d is none that an answer has", c.Status)
	}
	if c.WithinMS < 0 || c.WithinMS > MaxCheckMS {
		return fmt.Errorf("within_ms must be between 1 and %d", MaxCheckMS)
	}
	if c.CertificateDays < 0 || c.CertificateDays > maxCertificateDays {
		return fmt.Errorf("certificate_days must be between 1 and %d", maxCertificateDays)
	}
	if c.CertificateDays > 0 && route.Port == plainPort {
		return fmt.Errorf("port %d has no certificate", plainPort)
	}
	if c.CertificateDays > 0 && route.Exposure != "public" {
		// The gateway issues that one itself, and again every few hours.
		return fmt.Errorf("certificate_days is for a public route, and this one is %q", route.Exposure)
	}
	if len(c.Contains) > maxRouteRuleLength {
		return fmt.Errorf("contains is longer than %d characters", maxRouteRuleLength)
	}
	if err := plainText(c.Contains); err != nil {
		return fmt.Errorf("contains %w", err)
	}
	if len(c.Headers) > maxCheckHeaders {
		return fmt.Errorf("it names more than %d headers", maxCheckHeaders)
	}
	for name, value := range c.Headers {
		if !headerNamePattern.MatchString(name) || value == "" || len(value) > maxRouteRuleLength || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("header %q needs a plain name and a value in one line", name)
		}
	}
	return nil
}

// validateBelow checks a path that a gateway compares with those of requests, and that it
// belongs to the route.
func validateBelow(value, below string) error {
	plain := strings.TrimSuffix(value, "*")
	if len(value) > maxRouteRuleLength || !rulePathPattern.MatchString(value) ||
		path.Clean(plain) != plain && path.Clean(plain)+"/" != plain {
		return fmt.Errorf("path %q must be a plain absolute path, with a * at most at its end", value)
	}
	if below != "" && value != below && !strings.HasPrefix(value, below+"/") {
		return fmt.Errorf("path %q is not below %q, where the route begins", value, below)
	}
	return nil
}

// validateExcept checks what a login leaves open. The place where the route begins stays
// behind the password: that is where it is found out whether anybody is turned away.
func (l RouteLogin) validateExcept(below string) error {
	if len(l.Except) > maxLoginExcept {
		return fmt.Errorf("route login leaves more than %d paths open", maxLoginExcept)
	}
	for i, value := range l.Except {
		if err := validateBelow(value, below); err != nil {
			return fmt.Errorf("route login except: %w", err)
		}
		if slices.Contains(l.Except[:i], value) {
			return fmt.Errorf("route login except names %q twice", value)
		}
		start := below
		if start == "" {
			start = "/"
		}
		if PathMatches(value, start) || value == below+"/*" {
			return fmt.Errorf("route login except %q would open the whole route", value)
		}
	}
	return nil
}

// PathMatches reports whether a pattern with at most one * at its end covers a path.
func PathMatches(pattern, asked string) bool {
	if prefix, open := strings.CutSuffix(pattern, "*"); open {
		return strings.HasPrefix(asked, prefix)
	}
	return asked == pattern
}

// Open reports whether the login lets everybody ask for a path.
func (l *RouteLogin) Open(asked string) bool {
	return l != nil && slices.ContainsFunc(l.Except, func(pattern string) bool { return PathMatches(pattern, asked) })
}

// opensMore reports whether a goal lets somebody in whom the gateway turns away now, which
// is as good as publishing the route.
func opensMore(goal Goal, served *Route) bool {
	login := goal.Route.Login
	return served.Login != "" && (login == nil || len(login.Except) > 0 && LoginFingerprint(login) != served.Login)
}
