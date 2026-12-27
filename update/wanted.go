// Package update replaces the a4s of a host with a release, and goes back by itself if
// that does not come through.
//
// Which version a host should run is a wish like any other: a file in the repository with
// the goals. The server, which has no right to change anything on its host, only hands it
// on. What it hands on is a version and never a program, and this package takes nothing
// that is not signed with a key it was built with. So whoever gets hold of the server or of
// the repository can choose among releases, and only later ones than the one that runs.
//
// The rules are those that Kubernetes has for its own parts: look before anything is
// touched, never back, leave no minor version out, the server before the node. Containers
// belong to containerd and go on running.
package update

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/release"
)

// ChannelStable follows the newest release that is not a preview.
const ChannelStable = "stable"

// Wanted says which release a host should run. Nothing in it is trusted.
type Wanted struct {
	// Version is one release, and Channel follows the newest one. There is one of them.
	Version string `json:"version,omitempty"`
	Channel string `json:"channel,omitempty"`
	// Window is when an update may begin. Without one, that is at once.
	Window *Window `json:"window,omitempty"`
	// After lets another host go first.
	After *Promotion `json:"after,omitempty"`
	// Attempt is raised to try a version once more that went back. Without that, one that
	// did not come through is left alone.
	Attempt int `json:"attempt,omitempty"`
}

// Promotion holds a version back until another host has shown that it works: that one runs
// it, has not gone back, has every goal met, and has done so for a while. A version that is
// good for one host can still be wrong for another, but most mistakes show on the first.
type Promotion struct {
	// Metrics is where the server of that host serves its metrics.
	Metrics string `json:"metrics"`
	// For is how long it has to have run there, such as "3h".
	For string `json:"for"`
}

func (p *Promotion) validate() error {
	if p == nil {
		return nil
	}
	address, err := url.Parse(p.Metrics)
	if err != nil || address.Scheme != "http" && address.Scheme != "https" || address.Host == "" || address.User != nil || address.RawQuery != "" || address.Path != "/metrics" {
		return errors.New("after needs the address of the metrics of another host, such as http://100.64.0.7:7481/metrics")
	}
	if while, err := time.ParseDuration(p.For); err != nil || while < 0 || while > 30*24*time.Hour {
		return fmt.Errorf("after has to say for how long, such as 3h, and not %q", p.For)
	}
	return nil
}

// clock is a time of the day that can be compared as text.
var clock = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// Window is a time of the day in UTC, on some days or on all.
type Window struct {
	Days  []string `json:"days,omitempty"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

var weekdays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParseWanted reads a wish. A field it does not know is refused: a wish that is only half
// understood is not carried out.
func ParseWanted(raw []byte) (Wanted, error) {
	var wanted Wanted
	if len(raw) > 16<<10 {
		return wanted, errors.New("the wanted release is too long a file")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wanted); err != nil {
		return wanted, fmt.Errorf("read the wanted release: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return wanted, errors.New("the wanted release is followed by something else")
	}
	return wanted, wanted.validate()
}

func (w Wanted) validate() error {
	switch {
	case w.Version != "" && w.Channel != "":
		return errors.New("the wanted release has a version and a channel; it can only be one of them")
	case w.Version == "" && w.Channel == "":
		return errors.New("the wanted release has neither a version nor a channel")
	case w.Channel != "" && w.Channel != ChannelStable:
		return fmt.Errorf("there is no channel %q, only %q", w.Channel, ChannelStable)
	case w.Version != "":
		version, err := release.ParseVersion(w.Version)
		if err != nil {
			return err
		}
		// It becomes part of an address, so it has to be written the one way.
		if version.String() != w.Version {
			return fmt.Errorf("write the version as %s", version)
		}
	}
	if err := w.After.validate(); err != nil {
		return err
	}
	if w.Window == nil {
		return nil
	}
	for _, day := range w.Window.Days {
		if !slices.Contains(weekdays, day) {
			return fmt.Errorf("the window has a day %q; they are %s", day, strings.Join(weekdays, ", "))
		}
	}
	for _, at := range []string{w.Window.Start, w.Window.End} {
		if !clock.MatchString(at) {
			return fmt.Errorf("the window has a time %q; write it with four digits, as 02:30", at)
		}
	}
	if w.Window.Start == w.Window.End {
		return errors.New("the window begins when it ends")
	}
	return nil
}

// Open reports whether an update may begin now. A window that goes over midnight belongs to
// the day it begins on.
func (w *Window) Open(now time.Time) bool {
	if w == nil {
		return true
	}
	now = now.UTC()
	at := now.Format("15:04")
	day := int(now.Weekday())
	in := at >= w.Start && at < w.End
	if w.Start > w.End {
		in = at >= w.Start || at < w.End
		if at < w.End {
			day = (day + 6) % 7
		}
	}
	return in && (len(w.Days) == 0 || slices.Contains(w.Days, weekdays[day]))
}
