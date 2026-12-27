package kube

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/arcbjorn/a4s/control"
)

// random makes goals that a server would take, with whatever Kubernetes can say.
type random struct{ *rand.Rand }

func (r random) chance(percent int) bool { return r.IntN(100) < percent }

func pick[T any](r random, values ...T) T { return values[r.IntN(len(values))] }

func (r random) image() string {
	digits := make([]byte, 64)
	for i := range digits {
		digits[i] = "0123456789abcdef"[r.IntN(16)]
	}
	return pick(r, "registry.example.com/team/app:1.2", "docker.io/library/app", "registry.example.com:5000/app") + "@sha256:" + string(digits)
}

// text has everything in it that means something to a shell, to kubelet, to YAML or to JSON.
func (r random) text() string {
	return pick(r, "plain", "with space", "a=b", "$(MODE)", "$$", "$$(MODE)", "$", "50% & <more>", "yes", "1.0", "null", "#no", "- list", "a: b",
		"line\nbreak\n", "\ttab", "ümlaut", `"quoted"`, "'single'", "{json: true}", "[]", "0x10", "trailing ", "%", "$(unclosed", "~", "db.a4s.internal:5432", "http://web.a4s.internal/x",
		"mail.a4s.internal, web.a4s.internal:80.", "db.shop.svc", "web:8080", "//db")
}

func (r random) header() string { return pick(r, "text/html", "*/*;q=0.8", "a, b", `"x"`) }

func (r random) resources() control.Resources {
	return control.Resources{CPUMillis: 1 + r.IntN(4000), MemoryMB: 1 + r.IntN(8000)}
}

func (r random) files(prefix string) []string {
	var paths []string
	for i := range r.IntN(3) {
		paths = append(paths, fmt.Sprintf("/%s/%d/%s", prefix, i, pick(r, "a.conf", "UPPER", "x_y.z")))
	}
	return paths
}

func (r random) environment() []control.EnvVar {
	var env []control.EnvVar
	for _, name := range []string{"MODE", "lower_case", "URL"} {
		if r.chance(50) {
			env = append(env, control.EnvVar{Name: name, Value: r.text()})
		}
	}
	return env
}

func (r random) policy(others []string) *control.NetworkPolicy {
	policy := &control.NetworkPolicy{}
	for range r.IntN(3) {
		policy.Ingress = append(policy.Ingress, pick(r,
			control.IngressRule{FromCIDR: "192.0.2.0/24"}, control.IngressRule{FromCIDR: "0.0.0.0/0"}, control.IngressRule{FromWorkload: pick(r, others...)}))
	}
	for range r.IntN(3) {
		policy.Egress = append(policy.Egress, pick(r,
			control.EgressRule{ToCIDR: "0.0.0.0/0", Port: 443}, control.EgressRule{ToCIDR: "10.1.0.0/16"},
			control.EgressRule{ToWorkload: pick(r, others...), Port: 5432}, control.EgressRule{ToWorkload: pick(r, others...)}))
	}
	policy.Ingress, policy.Egress = once(policy.Ingress), once(policy.Egress)
	return policy
}

const sealed = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

func (r random) goal(name string, others []string) control.Goal {
	goal := control.Goal{APIVersion: control.APIVersion, ID: name, Objective: "Keep " + name + " " + r.text() + "."}
	w := &goal.Workload
	w.Name, w.Replicas = name, 1
	job := r.chance(25)
	if job {
		w.Schedule = &control.Schedule{Cron: pick(r, "0 3 * * *", "*/5 * * * 1-5", "15,45 0 1 */2 *"), Retries: r.IntN(4)}
		if r.chance(30) {
			w.Schedule.Cron, w.Schedule.Once = "", true
		}
		if r.chance(50) {
			w.Schedule.Deadline = control.Duration(time.Duration(1+r.IntN(9000)) * time.Second)
		}
		if r.chance(50) {
			w.Schedule.Concurrency = pick(r, control.ConcurrencyForbid, control.ConcurrencyReplace)
		}
	}
	volumes := r.IntN(3)
	if volumes == 0 && !job && r.chance(40) {
		w.Replicas = 2 + r.IntN(3)
		if r.chance(50) {
			w.Placement = &control.Placement{MaxPerDomain: 1}
		}
	}
	for i := range volumes {
		w.Volumes = append(w.Volumes, control.VolumeRef{Name: fmt.Sprintf("%s-data-%d", name, i)})
	}
	switch {
	case volumes > 0 && !job && r.chance(40):
		w.Replicas = 2 + r.IntN(3)
		for i := range w.Volumes {
			w.Volumes[i].Each = true
		}
		if r.chance(50) {
			w.StartOrder = control.StartOrderByReplica
		}
	case volumes == 0 && !job && w.Replicas <= 1 && r.chance(20):
		w.Replicas, w.Placement = 1, &control.Placement{EveryNode: true}
	}
	w.Stateful = volumes > 0
	if r.chance(50) {
		w.Policy = r.policy(others)
		if job {
			w.Policy.Ingress = nil
		}
	}
	if !job && r.chance(40) {
		w.Health = &control.Health{Startup: control.Duration(time.Duration(r.IntN(900)) * time.Second), Unhealthy: control.Duration(time.Duration(r.IntN(900)) * time.Second)}
		if r.chance(30) {
			w.Health.Restart = control.RestartNever
		}
	}
	if volumes == 0 && !job && (w.Placement == nil || !w.Placement.EveryNode) && r.chance(30) {
		w.Replace = pick(r, control.ReplaceStopFirst, control.ReplaceStartFirst)
	}
	if r.chance(30) {
		goal.Constraints.AllowedNodes = pick(r, []string{"one"}, []string{"one", "two", "three", "four"})
	}
	if r.chance(30) {
		goal.Constraints.RequiredLabels = map[string]string{"example.com/disk": "ssd"}
	}
	if r.chance(50) {
		r.brief(w, job)
	} else {
		r.grouped(w, job)
	}
	if _, serves := firstPort(*w); serves && !job && r.chance(50) {
		goal.Route = &control.RouteSpec{Host: name + ".example.com", Port: pick(r, 80, 443), Exposure: "public"}
		if r.chance(40) {
			goal.Route.Aliases = []string{"www." + name + ".example.com", "*." + name + ".example.org"}
		}
		if r.chance(40) {
			goal.Route.Path, goal.Route.Node = "/below", "one"
			goal.Constraints.AllowedNodes = nil
		}
		if r.chance(30) && goal.Route.Port == 443 {
			age := control.Duration(time.Hour)
			goal.Route.HSTS = &control.HSTS{MaxAge: &age}
		}
	}
	if w.Policy != nil && !serves(*w) {
		w.Policy.Ingress = nil
	}
	return goal
}

func serves(w control.WorkloadSpec) bool { _, port := firstPort(w); return port }

func (r random) brief(w *control.WorkloadSpec, job bool) {
	w.Image, w.Resources = r.image(), r.resources()
	if !job {
		w.Port = 1 + r.IntN(65535)
	}
	if r.chance(50) {
		w.Command = []string{"/bin/app", r.text()}
	}
	if r.chance(50) {
		w.Args = []string{r.text(), r.text()}
	}
	w.Env = r.environment()
	w.User = pick(r, "", "1000", "1000:1000", "0:0", "1000:2000")
	for _, path := range r.files("etc") {
		w.Files = append(w.Files, control.ConfigFile{Path: path, Content: r.text()})
	}
	for i := range w.Volumes {
		w.Volumes[i].MountPath = fmt.Sprintf("/data/%d", i)
	}
	if r.chance(40) {
		w.Secrets = append(w.Secrets, control.SecretRef{Name: "login", Version: sealed, Env: []string{"USER_NAME", "PASS_PHRASE"}})
	}
	if r.chance(40) {
		w.Secrets = append(w.Secrets, control.SecretRef{Name: "key.file", Version: sealed, Key: "tls.key", MountPath: "/run/secrets/key"})
	}
	if r.chance(20) {
		w.Secrets = append(w.Secrets, control.SecretRef{Name: "raw", Version: "v3", MountPath: "/run/secrets/raw"})
	}
}

func (r random) grouped(w *control.WorkloadSpec, job bool) {
	number := func(value int) *int { return &value }
	container := func(name string) control.WorkloadContainer {
		made := control.WorkloadContainer{Name: name, Image: r.image(), Requests: r.resources(), WritableRoot: r.chance(50)}
		made.User = &control.ContainerUser{UID: number(r.IntN(3) * 500), GID: number(r.IntN(3) * 500)}
		if r.chance(30) {
			made.User.Groups = []int{3000}
		}
		if r.chance(60) {
			made.Limits = control.Resources{CPUMillis: made.Requests.CPUMillis + r.IntN(1000), MemoryMB: made.Requests.MemoryMB + r.IntN(1000)}
		}
		if r.chance(40) {
			made.Command = []string{"/bin/app", r.text()}
		}
		if r.chance(40) {
			made.Args = []string{r.text()}
		}
		if r.chance(20) {
			made.WorkDir = "/srv"
		}
		if r.chance(20) {
			made.AddCapabilities = []string{"NET_BIND_SERVICE"}
		}
		if r.chance(20) {
			made.ShmMB = 1 + r.IntN(512)
		}
		for _, variable := range r.environment() {
			made.Env = append(made.Env, control.ContainerEnv{Name: variable.Name, Value: variable.Value})
		}
		if r.chance(20) {
			made.Env = append(made.Env, control.ContainerEnv{Name: "SELF", From: pick(r, control.EnvFromCopy, control.EnvFromAddress, control.EnvFromNode, control.EnvFromNothing)})
		}
		return made
	}
	count := 1
	if !job {
		count += r.IntN(3)
		for i := range r.IntN(3) {
			w.Init = append(w.Init, control.InitStep{
				WorkloadContainer: container(fmt.Sprintf("step-%d", i)), Run: pick(r, "", control.RunPerAllocation),
				Rerun: control.RerunAllowed, MaxAttempts: r.IntN(4),
			})
		}
	}
	for i := range count {
		made := container(fmt.Sprintf("part-%d", i))
		if !job {
			for j := range r.IntN(3) {
				port := control.ContainerPort{Port: 1000 + 10*i + j}
				if r.chance(60) {
					port.Name = pick(r, "http", "a-very-long-name-for-a-port", "p") + fmt.Sprintf("-%d-%d", i, j)
				}
				made.Ports = append(made.Ports, port)
			}
		}
		w.Containers = append(w.Containers, made)
	}
	first := &w.Containers[0]
	if !job && len(first.Ports) > 0 && r.chance(60) {
		first.Ready = &control.ProbeSpec{Kind: control.ProbeHTTP, Port: first.Ports[0].Name, Path: pick(r, "", "/ready"), TimeoutSeconds: r.IntN(5), Failures: r.IntN(5), Successes: r.IntN(3)}
		if r.chance(30) {
			first.Ready.Kind, first.Ready.Path = control.ProbeTCP, ""
		} else if r.chance(30) {
			first.Ready.Kind = control.ProbeHTTPS
		} else if r.chance(30) {
			first.Ready.Headers = []control.ProbeHeader{{Name: "Host", Value: "shop.example.com"}, {Name: "Accept", Value: r.header()}}
		} else if r.chance(30) {
			first.Ready.Kind, first.Ready.Path, first.Ready.Port = control.ProbeExec, "", ""
			first.Ready.Command = []string{"/bin/check", r.text()}
		}
	}
	each := func(use func(*control.WorkloadContainer)) {
		at := r.IntN(len(w.Containers) + len(w.Init))
		if at < len(w.Containers) {
			use(&w.Containers[at])
			return
		}
		use(&w.Init[at-len(w.Containers)].WorkloadContainer)
	}
	mount := func(c *control.WorkloadContainer, m control.ContainerMount) { c.Mounts = append(c.Mounts, m) }
	for i := range w.Volumes {
		each(func(c *control.WorkloadContainer) {
			mount(c, control.ContainerMount{Volume: w.Volumes[i].Name, Path: fmt.Sprintf("/data/%d", i), SubPath: pick(r, "", "", "part", "deep/er")})
		})
		if i == 0 && r.chance(50) {
			w.Volumes[i].Owner = &control.VolumeOwner{UID: 500, GID: 2500, Mode: pick(r, "", "0750")}
		}
	}
	for i := range r.IntN(3) {
		name := fmt.Sprintf("config-%d", i)
		w.Configs = append(w.Configs, control.Config{Name: name, Content: r.text(), Executable: r.chance(20)})
		each(func(c *control.WorkloadContainer) {
			mount(c, control.ContainerMount{Config: name, Path: "/etc/" + name, ReadOnly: r.chance(50)})
		})
	}
	for i := range r.IntN(3) {
		name := fmt.Sprintf("scratch-%d", i)
		if r.chance(40) {
			w.Scratch = append(w.Scratch, control.ScratchVolume{Name: name, OnDisk: true})
			for range 2 {
				each(func(c *control.WorkloadContainer) {
					if !slices.ContainsFunc(c.Mounts, func(m control.ContainerMount) bool { return m.Scratch == name }) {
						mount(c, control.ContainerMount{Scratch: name, Path: "/shared/" + name, SubPath: pick(r, "", "part"), ReadOnly: r.chance(20)})
					}
				})
			}
			continue
		}
		w.Scratch = append(w.Scratch, control.ScratchVolume{Name: name, SizeMB: 1 + r.IntN(1024)})
		each(func(c *control.WorkloadContainer) {
			mount(c, control.ContainerMount{Scratch: name, Path: "/tmp/" + name})
		})
	}
	if r.chance(20) {
		w.HostPaths = []control.HostPath{{Name: "logs", Path: "/var/log/app", Write: r.chance(50)}}
		each(func(c *control.WorkloadContainer) {
			mount(c, control.ContainerMount{HostPath: "logs", Path: "/logs", ReadOnly: true})
		})
	}
	if r.chance(50) {
		w.Secrets = []control.SecretRef{{Name: "login", Version: sealed, Format: control.SecretMap}}
		each(func(c *control.WorkloadContainer) {
			c.Env = append(c.Env, control.ContainerEnv{Name: "PASS_PHRASE", Secret: &control.SecretKey{Name: "login", Key: "phrase"}})
			mount(c, control.ContainerMount{Secret: "login", Key: "tls.key", Path: "/run/key", Executable: r.chance(20)})
		})
	}
	if len(w.Configs) > 0 && r.chance(40) {
		files := []control.MountedFile{{Name: "app.conf", Config: w.Configs[0].Name}}
		if len(w.Secrets) > 0 {
			files = append(files, control.MountedFile{Name: "deep/tls.key", Secret: "login", Key: "tls.key", Executable: r.chance(30)})
		}
		each(func(c *control.WorkloadContainer) {
			mount(c, control.ContainerMount{Files: files, Path: "/etc/together"})
		})
	}
	if r.chance(40) {
		w.TerminationSeconds = 1 + r.IntN(110)
	}
	if r.chance(20) {
		w.DNS = &control.DNSConfig{Search: []string{"shop.svc.cluster.local", "cluster.local"}}
	}
	if r.chance(20) {
		w.Revision = r.text()
	}
}

// goals makes some that know each other, in namespaces or without.
func (r random) goals() []control.Goal {
	names := []string{"web", "db", "tidy-up", "mail"}[:1+r.IntN(4)]
	var goals []control.Goal
	for _, name := range names {
		others := slices.DeleteFunc(slices.Clone(names), func(other string) bool { return other == name })
		if len(others) == 0 {
			others = []string{"elsewhere"}
		}
		goal := r.goal(name, others)
		if r.chance(40) {
			goal.Kubernetes = &control.KubernetesForm{Namespace: pick(r, "shop", "tools")}
		}
		goals = append(goals, goal)
	}
	slices.SortFunc(goals, func(a, b control.Goal) int { return strings.Compare(a.ID, b.ID) })
	return goals
}
