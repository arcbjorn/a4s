package node

import (
	"os"
	"path/filepath"
	"testing"
)

// kernelFiles writes what the kernel would say about one container.
func kernelFiles(t *testing.T, files map[string]string) *UsageReader {
	t.Helper()
	root := t.TempDir()
	reader := &UsageReader{proc: filepath.Join(root, "proc"), cgroups: filepath.Join(root, "cgroup")}
	group := filepath.Join(reader.cgroups, "a4s", "web-0")
	for _, directory := range []string{filepath.Join(reader.proc, "42"), group} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(reader.proc, "42", "cgroup"), []byte("0::/a4s/web-0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(group, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return reader
}

func TestUsageLeavesOutTheIdleCache(t *testing.T) {
	const events = "low 0\nhigh 0\nmax 8332\noom 1\noom_kill 2\noom_group_kill 0\n"
	for name, test := range map[string]struct {
		files map[string]string
		want  Usage
	}{
		"a copy that read a large file once": {
			files: map[string]string{
				"memory.current": "197132288\n", "memory.max": "201326592\n", "memory.events": events,
				"memory.stat": "anon 6291456\nfile 185597952\ninactive_file 176160768\nactive_file 9437184\n",
			},
			want: Usage{Measured: true, MemoryBytes: 20971520, LimitBytes: 201326592, OOMKills: 2},
		},
		"no limit": {
			files: map[string]string{
				"memory.current": "1000\n", "memory.max": "max\n", "memory.events": events, "memory.stat": "inactive_file 0\n",
			},
			want: Usage{Measured: true, MemoryBytes: 1000, OOMKills: 2},
		},
		"the cache grew between the two readings": {
			files: map[string]string{
				"memory.current": "1000\n", "memory.max": "5000\n", "memory.events": events, "memory.stat": "inactive_file 1200\n",
			},
			want: Usage{Measured: true, LimitBytes: 5000, OOMKills: 2},
		},
		"a kernel that does not name the field": {
			files: map[string]string{
				"memory.current": "1000\n", "memory.max": "5000\n", "memory.events": "oom 0\n", "memory.stat": "anon 10\n",
			},
			want: Usage{Measured: true, MemoryBytes: 1000, LimitBytes: 5000},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got Usage
			if err := kernelFiles(t, test.files).measure(42, &got); err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestUsageIsNotMeasuredWithoutTheKernel(t *testing.T) {
	complete := map[string]string{
		"memory.current": "1000\n", "memory.max": "5000\n", "memory.events": "oom_kill 0\n", "memory.stat": "inactive_file 10\n",
	}
	for missing := range complete {
		files := map[string]string{}
		for name, content := range complete {
			if name != missing {
				files[name] = content
			}
		}
		var got Usage
		if err := kernelFiles(t, files).measure(42, &got); err == nil || got.Measured {
			t.Fatalf("without %s: got %+v and error %v", missing, got, err)
		}
	}
	var got Usage
	complete["memory.stat"] = "inactive_file many\n"
	if err := kernelFiles(t, complete).measure(42, &got); err == nil || got.Measured {
		t.Fatalf("a number that is none: got %+v and error %v", got, err)
	}
}
