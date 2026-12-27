package control

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Which controller writes a history.
//
// One history has one writer, and a file lock keeps it so on one machine. A backup that
// is restored elsewhere, or a standby that is promoted, has the same history, the same
// key, and the same nodes as the controller it replaces. That one may only have been cut
// off, and come back. What tells the two apart is an epoch: whoever takes control over
// starts one, in the history itself, and a node that has served a later epoch serves no
// earlier one again.
//
// An epoch is a number and 128 random bits. The number says which of two is later. The
// random part tells apart two controllers that were both restored from one backup and so
// count to the same number: a node keeps to the first of them it meets.

// NextEpoch returns the one that follows, for a controller that takes over.
func NextEpoch(current string) (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("start epoch: %w", err)
	}
	number := EpochNumber(current)
	if number == math.MaxInt64 {
		return "", fmt.Errorf("start epoch: %d is the last one there is", number)
	}
	return fmt.Sprintf("%d-%s", number+1, hex.EncodeToString(raw)), nil
}

// EpochNumber returns how often control was taken over before and at an epoch. It is zero
// for a history that has only ever had one controller.
func EpochNumber(epoch string) uint64 {
	number, _, _ := strings.Cut(epoch, "-")
	// It fits into a signed number as well, which measurements are. A higher one counts as the highest:
	// as zero, it would come before all others, and nodes would serve a controller that was replaced.
	parsed, err := strconv.ParseUint(number, 10, 63)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0
	}
	return parsed
}

// Outranks reports whether a node that has served one epoch has to refuse another.
func Outranks(served, offered string) bool {
	return served != "" && served != offered && EpochNumber(served) >= EpochNumber(offered)
}

// CurrentEpoch returns the epoch a history is in.
func CurrentEpoch(events []Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == EventEpochStarted {
			return events[i].Epoch
		}
	}
	return ""
}

// EpochStarted is the event that begins one.
func EpochStarted(epoch, actor, reason string, at time.Time) Event {
	return Event{
		At: at.UTC(), Type: EventEpochStarted, Actor: actor, Epoch: epoch,
		Message: "took control over: " + reason,
	}
}
