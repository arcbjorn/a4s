package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// toNext is a host that is about to get v0.2.1, with another gateway in it.
func toNext(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.publish("v0.2.1", true, map[string]string{"caddy": "caddy 2"})
	w.want(`{"channel":"stable"}`)
	return w
}

func (w *world) later() { w.now = w.now.Add(15 * time.Minute) }

// A goal that a new version has forgotten is as bad as one that it does not get met.
func TestAGoalThatIsNotReportedAnyMoreIsLost(t *testing.T) {
	w := toNext(t)
	w.silent["v0.2.1"] = []string{"db"}
	if _, err := w.run(); !errors.Is(err, ErrWentBack) || !strings.Contains(err.Error(), "goal db is not reported") {
		t.Fatalf("err %v", err)
	}
	w.isAsBefore()
}

// A gateway that runs without its sites is no gateway.
func TestAGatewayWithoutItsSitesDoesNotComeThrough(t *testing.T) {
	w := toNext(t)
	w.deaf = true
	status, err := w.run()
	if !errors.Is(err, ErrNotBack) || !strings.Contains(err.Error(), "the gateway does not know web.example") {
		t.Fatalf("err %v", err)
	}
	if status.Failed == nil || status.Running != "v0.2.0" {
		t.Errorf("status %+v", status)
	}
}

func TestGoingBackIsNoSuccessBeforeTheOldVersionIsWell(t *testing.T) {
	w := toNext(t)
	w.unmet["v0.2.1"] = []string{"db"}
	asks := 0
	w.updater.System = &watched{host: w.host, before: func(call string) {
		if call == "stop a4s-server a4s-node" {
			asks++
			w.mute = "v0.2.0"
		}
	}}
	status, err := w.run()
	if asks == 0 || !errors.Is(err, ErrNotBack) || errors.Is(err, ErrWentBack) {
		t.Fatalf("asked %d, err %v", asks, err)
	}
	if status.Failed == nil || status.Failed.Version != "v0.2.1" {
		t.Errorf("status %+v", status)
	}
	// The history goes on from there: the next run must not put the old one back once more.
	w.mute = ""
	if err := os.WriteFile(w.log, []byte("history that went on"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.later()
	if _, err := w.run(); err != nil {
		t.Fatal(err)
	}
	if got := w.read(w.log); got != "history that went on" {
		t.Errorf("the log is %q", got)
	}
}

// watched tells of every call before it is made.
type watched struct {
	*host
	before func(string)
}

func (h *watched) Systemctl(ctx context.Context, verb string, units ...string) error {
	h.before(verb + " " + strings.Join(units, " "))
	return h.host.Systemctl(ctx, verb, units...)
}

func TestWhoeverGoesBackStaysThere(t *testing.T) {
	w := toNext(t)
	if _, err := w.run(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.updater.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.isAsBefore()
	for range 3 {
		w.later()
		status, err := w.run()
		if err != nil || status.Running != "v0.2.0" || !strings.Contains(status.Pending, "somebody went back") {
			t.Fatalf("%v, %+v", err, status)
		}
		if !status.Failed.Chosen {
			t.Error("it is told as a failure")
		}
	}
	w.isAsBefore()
	// A later release may well be what somebody waits for, and an attempt says so as well.
	w.want(`{"channel":"stable","attempt":1}`)
	if status, err := w.run(); err != nil || status.Running != "v0.2.1" || status.Failed != nil {
		t.Errorf("with another attempt: %v, %+v", err, status)
	}
}

func TestARollbackLeavesOutWhatWasTakenAway(t *testing.T) {
	w := toNext(t)
	if _, err := w.run(); err != nil {
		t.Fatal(err)
	}
	// Somebody withdrew db since then, and the gateway got another site.
	w.silent["v0.2.0"], w.silent["v0.2.1"] = []string{"db"}, []string{"db"}
	w.gateway = strings.ReplaceAll(sites, "web.example", "new.example")
	if _, _, err := w.updater.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.gateway, "new.example") {
		t.Errorf("the gateway has %s", w.gateway)
	}
}

// The power goes at every call of a rollback, and the next run brings it to its end.
func TestAnInterruptedRollbackIsFinished(t *testing.T) {
	for at := 1; ; at++ {
		w := toNext(t)
		if _, err := w.run(); err != nil {
			t.Fatal(err)
		}
		w.calls, w.dies = nil, at
		if !dies(t, func() { _, _, _ = w.updater.Rollback(context.Background()) }) {
			if at < 6 {
				t.Fatalf("only %d calls", at)
			}
			return
		}
		begun := at > 2 // the first asks which version runs, and the second stops it
		w.dies = 0
		for unit := range w.running {
			_ = w.Systemctl(context.Background(), "start", unit)
		}
		w.gateway = sites
		for range 2 {
			w.later()
			if _, err := w.run(); err != nil {
				t.Fatalf("after call %d: %v", at, err)
			}
		}
		if begun || w.installed() == asBefore {
			w.isAsBefore()
		}
		if t.Failed() {
			t.Fatalf("the power went at call %d", at)
		}
	}
}

// A power cut is no reason to give a version up. Two of them in the same update are.
func TestAnInterruptedUpdateIsTriedOnceMore(t *testing.T) {
	for _, cuts := range []int{1, 2} {
		w := toNext(t)
		for cut := range cuts {
			w.calls, w.dies = nil, 0
			w.updater.System = &watched{host: w.host, before: func(call string) {
				if call == "start a4s-server" {
					panic(powerCut{})
				}
			}}
			if !dies(t, func() { _, _ = w.run() }) {
				t.Fatalf("cut %d did not happen", cut)
			}
			w.updater.System = w.host
			w.later()
			status, err := w.run()
			if err != nil || status.Running != "v0.2.0" || status.Pending == "" {
				t.Fatalf("after cut %d: %v, %+v", cut, err, status)
			}
			if slices.Contains(w.calls, "version") {
				t.Error("it began again in the same run")
			}
			w.isAsBefore()
			w.later()
		}
		status, err := w.run()
		if err != nil {
			t.Fatal(err)
		}
		if want := map[int]string{1: "v0.2.1", 2: "v0.2.0"}[cuts]; status.Running != want || (status.Failed != nil) != (cuts == 2) {
			t.Errorf("after %d cuts: %+v", cuts, status)
		}
	}
}

func TestAnotherHostGoesFirst(t *testing.T) {
	w := toNext(t)
	w.want(`{"channel":"stable","after":{"metrics":"http://other/metrics","for":"1h"}}`)
	says := func(version string, met, failed int) string {
		return fmt.Sprintf("a4s_build_info{version=\"%s+abc\"} 1\na4s_goal_met{goal=\"x\"} %d\na4s_update_failed %d\n", version, met, failed)
	}
	well := says("0.2.1", 1, 0)
	for _, step := range []struct{ other, pending string }{
		{"", "cannot be asked"},
		{says("0.2.0", 1, 0), "runs 0.2.0"},
		{well, "has been well with v0.2.1 for 0s"},
		{well, "for 15m0s"},
		{says("0.2.1", 0, 0), "does not meet 1 of its goals"}, // and it begins again
		{well, "for 0s"},
		{says("0.2.1", 1, 1), "went back"},
		{says("0.2.1", 1, 0)[:40], "cut off"},
		{well, "for 0s"}, {well, "for 15m0s"},
		{"", "cannot be asked"}, // that says nothing about the version
		{well, "for 45m0s"},
		{well, ""},
	} {
		w.other = step.other
		status, err := w.run()
		if err != nil {
			t.Fatal(err)
		}
		if step.pending == "" {
			if status.Running != "v0.2.1" || status.Pending != "" || status.Proving != nil {
				t.Errorf("in the end: %+v", status)
			}
			return
		}
		if !strings.Contains(status.Pending, step.pending) || status.Running != "v0.2.0" {
			t.Fatalf("pending is %q and not %q", status.Pending, step.pending)
		}
		w.later()
	}
}

func TestAPreviewIsNotStable(t *testing.T) {
	w := newWorld(t)
	w.publish("v0.3.0-rc.1", true, map[string]string{})
	w.want(`{"channel":"stable"}`)
	if status, err := w.run(); err == nil || status.Running != "v0.2.0" {
		t.Errorf("%v, %+v", err, status)
	}
}

func TestWishesThatAreRefused(t *testing.T) {
	for _, wish := range []string{
		`{"channel":"stable","window":{"start":"5:00","end":"6:00"}}`,
		`{"channel":"stable","window":{"start":"05:00","end":"24:00"}}`,
		`{"channel":"stable","after":{"metrics":"http://other/metrics"}}`,
		`{"channel":"stable","after":{"metrics":"file:///etc/shadow","for":"1h"}}`,
		`{"channel":"stable","after":{"metrics":"http://other/v1/approvals","for":"1h"}}`,
		`{"channel":"stable","after":{"metrics":"http://other/metrics","for":"-1h"}}`,
	} {
		if _, err := ParseWanted([]byte(wish)); err == nil {
			t.Errorf("%s was taken", wish)
		}
	}
}
