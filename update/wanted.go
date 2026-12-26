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
	// Attempt is raised to try a version once more that went back. Without that, one that
	// did not come through is left alone.
	Attempt int `json:"attempt,omitempty"`
}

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
	if w.Window == nil {
		return nil
	}
	for _, day := range w.Window.Days {
		if !slices.Contains(weekdays, day) {
			return fmt.Errorf("the window has a day %q; they are %s", day, strings.Join(weekdays, ", "))
		}
	}
	for _, at := range []string{w.Window.Start, w.Window.End} {
		if _, err := time.Parse("15:04", at); err != nil {
			return fmt.Errorf("the window has a time %q; write it as 02:30", at)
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
