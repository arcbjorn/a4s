package node

import (
	"errors"
	"testing"
)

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
