package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/remotes/docker"
)

// A registry that fails for a moment must not end what somebody is typing, and one that says no
// is not asked again.
func TestARegistryIsAskedAgain(t *testing.T) {
	var answer atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := int(answer.Load())
		if status == 0 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(status)
	}))
	defer server.Close()
	images := &RegistryImages{options: []docker.RegistryOpt{docker.WithPlainHTTP(docker.MatchLocalhost)}}
	for status, want := range map[int]int{503: 3, 0: 3, 404: 1, 403: 1} {
		answer.Store(int64(status))
		tries := 0
		err := untilItHolds(context.Background(), []time.Duration{0, 0}, func() error {
			tries++
			_, err := images.inspect(context.Background(), strings.TrimPrefix(server.URL, "http://")+"/team/app:1")
			return err
		})
		if err == nil || tries != want {
			t.Errorf("status %d: asked %d times, want %d (%v)", status, tries, want, err)
		}
	}
	server.Close()
	tries := 0
	if err := untilItHolds(context.Background(), []time.Duration{0, 0}, func() error {
		if tries++; tries == 1 {
			_, err := images.inspect(context.Background(), strings.TrimPrefix(server.URL, "http://")+"/team/app:1")
			return err
		}
		return nil
	}); err != nil || tries != 2 {
		t.Errorf("it is back after %d tries: %v", tries, err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := untilItHolds(ended, []time.Duration{time.Hour}, func() error { return http.ErrHandlerTimeout }); err == nil {
		t.Error("an error is lost")
	}
}

func TestTheUserOfAnImage(t *testing.T) {
	files := map[string]string{
		"etc/passwd": "root:x:0:0:root:/root:/bin/sh\nnode:x:1000:1001::/home/node:/bin/sh\nbroken\n",
		"etc/group":  "root:x:0:\nweb:x:33:\n",
	}
	read := func(name string) ([]byte, error) {
		content, there := files[name]
		if !there {
			return nil, errors.New("none")
		}
		return []byte(content), nil
	}
	for user, want := range map[string][2]int64{
		"": {0, 0}, "root": {0, 0}, "node": {1000, 1001}, "node:web": {1000, 33}, "node:5": {1000, 5},
		"1000": {1000, 1001}, "4000": {4000, 0}, "4000:4000": {4000, 4000}, "0:0": {0, 0},
	} {
		uid, gid, err := imageUser(user, read)
		if err != nil || uid != want[0] || gid != want[1] {
			t.Errorf("%q is %d:%d, %v", user, uid, gid, err)
		}
	}
	for _, user := range []string{"nobody", "node:nobody"} {
		if _, _, err := imageUser(user, read); err == nil {
			t.Errorf("%q is somebody", user)
		}
	}
	files = nil
	if uid, gid, err := imageUser("65532", read); err != nil || uid != 65532 || gid != 0 {
		t.Errorf("a number in an image without accounts: %d:%d, %v", uid, gid, err)
	}
	if _, _, err := imageUser("node", read); err == nil {
		t.Error("a name in an image without accounts is somebody")
	}
}
