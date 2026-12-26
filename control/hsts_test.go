package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func hstsFor(age time.Duration, below bool) *HSTS {
	return &HSTS{MaxAge: new(Duration(age)), IncludeSubdomains: below}
}

func TestHSTSIsChecked(t *testing.T) {
	const year = 365 * 24 * time.Hour
	tests := map[string]struct {
		hsts   *HSTS
		port   int
		header string
		want   string
	}{
		"a year":               {hsts: hstsFor(year, false), header: "max-age=31536000"},
		"a year and all below": {hsts: hstsFor(year, true), header: "max-age=31536000; includeSubDomains"},
		"taken back":           {hsts: hstsFor(0, false), header: "max-age=0"},
		"another port":         {hsts: hstsFor(year, false), port: 8443, header: "max-age=31536000"},
		"the longest":          {hsts: hstsFor(2*year, false), header: "max-age=63072000"},

		"no age":          {hsts: &HSTS{IncludeSubdomains: true}, want: "needs a max_age"},
		"less than none":  {hsts: hstsFor(-time.Second, false), want: "whole seconds"},
		"part of one":     {hsts: hstsFor(1500*time.Millisecond, false), want: "whole seconds"},
		"too long":        {hsts: hstsFor(2*year+time.Second, false), want: "whole seconds"},
		"without HTTPS":   {hsts: hstsFor(year, false), port: 80, want: "needs HTTPS"},
		"none taken back": {hsts: hstsFor(0, false), port: 80, want: "needs HTTPS"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			scenario := validScenario()
			scenario.Goal.Route.HSTS = test.hsts
			if test.port != 0 {
				scenario.Goal.Route.Port = test.port
			}
			err := scenario.NormalizeAndValidate()
			if test.want != "" {
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("got %v, want %q", err, test.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			// As it is after the way through a file, the event log and a session.
			if got := scenario.Goal.Clone().Route.HSTS.Header(); got != test.header {
				t.Fatalf("got %q, want %q", got, test.header)
			}
		})
	}
}

// Without the field nothing changes for a route that is there already: neither its
// fingerprint, by which a gateway is given it again, nor the record of its goal.
func TestRouteWithoutHSTSStaysAsItWas(t *testing.T) {
	for _, value := range []any{RouteSnapshot{Host: "a"}, RouteSpec{Host: "a"}} {
		if raw, err := json.Marshal(value); err != nil || strings.Contains(string(raw), "hsts") {
			t.Fatalf("%s, %v", raw, err)
		}
	}
}

// It reaches the gateway by itself, changes there, and goes again, without a copy being
// replaced.
func TestHSTSReachesTheGateway(t *testing.T) {
	v := newVisited(t, servedBy("a", 2), linked(lossWorld()))
	v.watched(t)
	copies := v.wantCopies()
	for _, step := range []struct {
		name string
		hsts *HSTS
	}{
		{"added", hstsFor(5*time.Minute, false)}, {"longer", hstsFor(time.Hour, false)},
		{"with all below", hstsFor(time.Hour, true)}, {"removed", nil},
	} {
		v.goal = v.goal.Clone()
		v.goal.Route.HSTS = step.hsts
		v.settle(t, step.name)
		given := v.given["a/"+routeHost].HSTS
		if (given == nil) != (step.hsts == nil) || given != nil && given.Header() != step.hsts.Header() {
			t.Fatalf("%s: the gateway has %+v", step.name, given)
		}
	}
	if got := v.wantCopies(); got != copies {
		t.Fatalf("copies changed from %s to %s", copies, got)
	}
	v.unbroken(t, "all the time")
}
