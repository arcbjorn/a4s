package control

import (
	"fmt"
	"testing"
)

// eachSeed plays one story for each of many seeds, side by side: they share nothing.
//
// With -short it is a tenth of them. CI runs all of them, and with the race detector only those:
// it makes them many times slower, and one engine in one goroutine has little to race with.
func eachSeed[N int64 | uint64](t *testing.T, count int, story func(*testing.T, N)) {
	t.Helper()
	if testing.Short() {
		count = max(count/10, 5)
	}
	for seed := range count {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Parallel()
			story(t, N(seed))
		})
	}
}
