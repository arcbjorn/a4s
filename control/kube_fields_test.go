package control

import (
	"strings"
	"testing"
	"time"
)

const fieldsImage = "registry.example.com/app@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func fieldsGoal() Goal {
	id := func(value int) *int { return &value }
	container := func(name string) WorkloadContainer {
		return WorkloadContainer{
			Name: name, Image: fieldsImage, Requests: Resources{CPUMillis: 10, MemoryMB: 16},
			User: &ContainerUser{UID: id(1000), GID: id(1000)},
		}
	}
	web, side := container("web"), container("side")
	web.Ports = []ContainerPort{{Name: "http", Port: 3000}}
	web.Mounts = []ContainerMount{{Scratch: "shared", Path: "/shared", SubPath: "web/cache"}}
	web.Env = []ContainerEnv{{Name: "POD_NAME", From: EnvFromCopy}, {Name: "POD_IP", From: EnvFromAddress}}
	web.Ready = &ProbeSpec{Kind: ProbeExec, Command: []string{"/bin/check", "-q"}, TimeoutSeconds: 5}
	side.Mounts = []ContainerMount{{Scratch: "shared", Path: "/shared"}}
	step := InitStep{WorkloadContainer: container("prepare")}
	step.Mounts = []ContainerMount{{Scratch: "shared", Path: "/out"}}
	return Goal{
		APIVersion: APIVersion, ID: "shop-web", Objective: "Keep it running.",
		Workload: WorkloadSpec{Name: "shop-web", Replicas: 1, ContainerGroup: ContainerGroup{
			Containers: []WorkloadContainer{web, side}, Init: []InitStep{step},
			Scratch:  []ScratchVolume{{Name: "shared", OnDisk: true}},
			DNS:      &DNSConfig{Search: []string{"shop.svc.cluster.local", "svc.cluster.local", "cluster.local"}},
			Services: []ServiceAlias{{Name: "web.shop.svc.cluster.local", Ports: []ServicePort{{Port: 80, To: 3000}}}},
			Revision: "2026-01-02T03:04:05Z",
		}},
	}
}

func TestFieldsForAppsFromKubernetes(t *testing.T) {
	if err := validateGroup(fieldsGoal().Workload); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		change func(*Goal)
		says   string
	}{
		"a probe without a command": {func(g *Goal) { g.Workload.Containers[0].Ready.Command = nil }, "has a command"},
		"a command for http": {func(g *Goal) {
			g.Workload.Containers[0].Ready = &ProbeSpec{Kind: ProbeHTTP, Command: []string{"x"}}
		}, "for a probe of the kind exec"},
		"a header for tcp": {func(g *Goal) {
			g.Workload.Containers[0].Ready = &ProbeSpec{Kind: ProbeTCP, Headers: []ProbeHeader{{"Host", "x"}}}
		}, "headers are for http"},
		"a header that breaks out": {func(g *Goal) {
			g.Workload.Containers[0].Ready = &ProbeSpec{Kind: ProbeHTTP, Headers: []ProbeHeader{{"Host", "x\r\nX-Other: y"}}}
		}, "not one that http knows"},
		"a login in a header": {func(g *Goal) {
			g.Workload.Containers[0].Ready = &ProbeSpec{Kind: ProbeHTTP, Headers: []ProbeHeader{{"X_API_TOKEN", "x"}}}
		}, "looks like a credential"},
		"a size on the disk":   {func(g *Goal) { g.Workload.Scratch[0].SizeMB = 5 }, "nothing holds it"},
		"shared memory":        {func(g *Goal) { g.Workload.Scratch[0] = ScratchVolume{Name: "shared", SizeMB: 5} }, "sub_path is for a volume"},
		"a part of memory":     {func(g *Goal) { g.Workload.Scratch[0] = ScratchVolume{Name: "shared", SizeMB: 5} }, "sub_path"},
		"a part above":         {func(g *Goal) { g.Workload.Containers[0].Mounts[0].SubPath = "../other" }, "must be clean"},
		"a part from the root": {func(g *Goal) { g.Workload.Containers[0].Mounts[0].SubPath = "/etc" }, "must be clean"},
		"a part that climbs":   {func(g *Goal) { g.Workload.Containers[0].Mounts[0].SubPath = "a/../../b" }, "must be clean"},
		"two sources":          {func(g *Goal) { g.Workload.Containers[0].Env[0].Value = "x" }, "either a value"},
		"an unknown source":    {func(g *Goal) { g.Workload.Containers[0].Env[0].From = "host" }, "from must be"},
		"a public name":        {func(g *Goal) { g.Workload.Services[0].Name = "example.com" }, "below cluster.local"},
		"the domain itself":    {func(g *Goal) { g.Workload.Services[0].Name = "cluster.local" }, "below cluster.local"},
		"a port of its own":    {func(g *Goal) { g.Workload.Services[0].Ports[0] = ServicePort{3000, 4000} }, "listens on 3000 itself"},
		"a port with two ends": {func(g *Goal) {
			g.Workload.Services = append(g.Workload.Services, ServiceAlias{Name: "b.shop.svc.cluster.local", Ports: []ServicePort{{80, 4000}}})
		}, "leads to 3000 and to 4000"},
		"a name twice":          {func(g *Goal) { g.Workload.Services = append(g.Workload.Services, g.Workload.Services[0]) }, "two services"},
		"another name server":   {func(g *Goal) { g.Workload.DNS.Servers = []string{"192.0.2.1"} }, "dns.servers is not supported"},
		"a search that is none": {func(g *Goal) { g.Workload.DNS.Search[0] = "x\noptions" }, "is not a domain"},
	} {
		goal := fieldsGoal()
		test.change(&goal)
		if err := validateGroup(goal.Workload); err == nil || !strings.Contains(err.Error(), test.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnotherRevisionReplacesTheCopies(t *testing.T) {
	goal := fieldsGoal()
	before := goal.Workload.Digest()
	goal.Workload.Revision = "now"
	if goal.Workload.Digest() == before {
		t.Error("nobody would notice")
	}
}

func TestFurtherNamesBelongToOneGoal(t *testing.T) {
	first, second := fieldsGoal(), fieldsGoal()
	second.ID, second.Workload.Name = "other", "other"
	if err := CheckOwnership(second, []Goal{first}); err == nil || !strings.Contains(err.Error(), "web.shop.svc.cluster.local") {
		t.Errorf("err %v", err)
	}
	zone := ServiceZone{Node: "one"}
	without := zone.Fingerprint()
	zone.Aliases = serviceAliases([]Goal{first})
	if zone.Aliases["web.shop.svc.cluster.local"] != "shop-web" || zone.Fingerprint() == without {
		t.Errorf("aliases %v", zone.Aliases)
	}
}

func TestAJobThatRunsOnce(t *testing.T) {
	begin := time.Date(2026, 1, 2, 3, 4, 5, 6789, time.UTC)
	goal := Goal{ID: "migrate", Workload: WorkloadSpec{Name: "migrate", Image: "a", Replicas: 1, Schedule: &Schedule{Once: true}}}
	if err := goal.Workload.Schedule.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (&Schedule{Once: true, Cron: "* * * * *"}).Validate(); err == nil {
		t.Error("it is to run once and by the clock")
	}
	goal = goal.AcceptedAfter(nil, begin)
	world := World{ObservedAt: begin.Add(time.Minute)}
	slot, due := dueSlot(goal, world)
	if !due || !slot.Equal(begin.Truncate(time.Second)) {
		t.Fatalf("due %v at %v", due, slot)
	}
	world.Jobs = map[string]*JobRun{"migrate": {JobTerms: goal.Workload.Schedule.terms(slot), StartedAt: begin}}
	if _, due := dueSlot(goal, world); due {
		t.Error("it is due while it runs")
	}
	world.Jobs["migrate"].Succeeded = []int{0}
	world.ObservedAt = begin.Add(1000 * time.Hour)
	if _, due := dueSlot(goal, world); due {
		t.Error("it is due once more")
	}
	// The same goal again, as after a restart or with another number of retries.
	again := goal.Clone()
	again.Workload.Schedule.Retries = 3
	if again = again.AcceptedAfter(&goal, begin.Add(time.Hour)); !again.AcceptedAt.Equal(goal.AcceptedAt) {
		t.Error("it begins anew although it does the same")
	}
	// Nor does it begin anew for what changes while it runs: a common name, or a live variable.
	named := goal.Clone()
	named.Workload.Image, named.Workload.Containers = "", []WorkloadContainer{{Name: "a", Image: "a", Env: []ContainerEnv{{Name: "ROLE", Value: "one", Live: true}}}}
	other := named.Clone()
	other.Workload.Names, other.Workload.Containers[0].Env[0].Value = []string{"db.shop.svc.cluster.local"}, "two"
	if other = other.AcceptedAfter(&named, begin.Add(time.Hour)); !other.AcceptedAt.Equal(named.AcceptedAt) {
		t.Error("it begins anew for another name")
	}
	if named.Workload.Containers[0].Env[0].Value != "one" {
		t.Error("comparing two goals has changed one")
	}
	// A Job of a Kubernetes API runs once, whatever else changes about it, and another one of its name again.
	job := goal.Clone()
	job.Kubernetes, job.Workload.Revision = &KubernetesForm{Namespace: "shop", Live: true}, "one"
	token := job.Clone()
	token.Workload.Image = "b"
	if token = token.AcceptedAfter(&job, begin.Add(time.Hour)); !token.AcceptedAt.Equal(job.AcceptedAt) {
		t.Error("the same Job begins anew")
	}
	next := job.Clone()
	next.Workload.Revision = "two"
	if next = next.AcceptedAfter(&job, begin.Add(time.Hour)); next.AcceptedAt.Equal(job.AcceptedAt) {
		t.Error("another Job is not run")
	}
	changed := goal.Clone()
	changed.Workload.Image = "b"
	if changed = changed.AcceptedAfter(&goal, begin.Add(time.Hour)); changed.AcceptedAt.Equal(goal.AcceptedAt) {
		t.Error("another image is not run")
	}
	if _, due := dueSlot(changed, world); !due {
		t.Error("the changed job is not due")
	}
}

// A short job is over within less than a second, and the next version of it can come within the same one.
func TestTwoJobsInOneSecond(t *testing.T) {
	begin := time.Date(2026, 1, 2, 3, 4, 5, 98_000_000, time.UTC)
	version := func(image string) *Goal {
		return &Goal{ID: "ask", Workload: WorkloadSpec{Name: "ask", Image: image, Replicas: 1, Schedule: &Schedule{Once: true}}}
	}
	first := Event{At: begin, Goal: version("a")}.Accepted(nil, nil)
	world := World{ObservedAt: begin.Add(700 * time.Millisecond)}
	slot, _ := dueSlot(first, world)
	world.Jobs = map[string]*JobRun{"ask": {JobTerms: first.Workload.Schedule.terms(slot), StartedAt: begin, Succeeded: []int{0}}}

	last := first
	for name, standing := range map[string]*Goal{"standing": &first, "withdrawn": nil} {
		second := Event{At: begin.Add(800 * time.Millisecond), Goal: version("b")}.Accepted(standing, &last)
		slot, due := dueSlot(second, world)
		if !due {
			t.Fatalf("%s: the second job looks as if it had run", name)
		}
		// The third one comes in the same second as well.
		later := World{ObservedAt: begin.Add(850 * time.Millisecond), Jobs: map[string]*JobRun{"ask": {JobTerms: second.Workload.Schedule.terms(slot), StartedAt: begin, Succeeded: []int{0}}}}
		third := Event{At: begin.Add(900 * time.Millisecond), Goal: version("c")}.Accepted(&second, &second)
		if _, due := dueSlot(third, later); !due {
			t.Errorf("%s: the third job looks as if it had run", name)
		}
		// The same one again is still the same.
		again := Event{At: begin.Add(950 * time.Millisecond), Goal: version("c")}.Accepted(&third, &third)
		if !again.AcceptedAt.Equal(third.AcceptedAt) {
			t.Errorf("%s: the same job begins anew", name)
		}
	}
}

func TestGrantsForManyGoals(t *testing.T) {
	policy := &WorkloadPolicy{Grants: []WorkloadGrant{
		{Goal: "shop-*", Workload: "shop-*", Root: true}, {Goal: "shop-db", Workload: "shop-db"},
	}}
	if err := policy.Validate(); err != nil {
		t.Fatal(err)
	}
	for id, root := range map[string]bool{"shop-web": true, "shop-db": false, "shopping": false, "other": false} {
		if got := policy.grantFor(Goal{ID: id, Workload: WorkloadSpec{Name: id}}); got.Root != root {
			t.Errorf("%s: root %v", id, got.Root)
		}
	}
	for _, bad := range []string{"", "*-web", "sh*op", "Shop*", "**"} {
		if err := (&WorkloadPolicy{Grants: []WorkloadGrant{{Goal: bad, Workload: "*"}}}).Validate(); err == nil {
			t.Errorf("%q is a grant", bad)
		}
	}
}

func TestWhoMayEndAnAppWithData(t *testing.T) {
	goal := Goal{ID: "shop-db", Workload: WorkloadSpec{Name: "shop-db", Replicas: 1}}
	copied := &Allocation{ID: "shop-db-0", Workload: "shop-db", Stateful: true}
	with := func(grant WorkloadGrant) World {
		grant.Goal, grant.Workload = "shop-*", "shop-*"
		return World{}.WithPolicy(Policy{Workloads: &WorkloadPolicy{Grants: []WorkloadGrant{grant}}})
	}
	for name, test := range map[string]struct {
		grant       WorkloadGrant
		update, end bool
	}{
		"neither": {WorkloadGrant{}, false, false},
		"update":  {WorkloadGrant{ReplaceStateful: true}, true, false},
		"end":     {WorkloadGrant{EndStateful: true}, false, true},
		"both":    {WorkloadGrant{ReplaceStateful: true, EndStateful: true}, true, true},
	} {
		if err := checkMayDelete(goal, with(test.grant), copied); (err == nil) != test.update {
			t.Errorf("%s: an update: %v", name, err)
		}
		if err := checkMayDelete(goal.Leaving(), with(test.grant), copied); (err == nil) != test.end {
			t.Errorf("%s: the end: %v", name, err)
		}
	}
}

func TestDirectoriesOfFiles(t *testing.T) {
	with := func(files ...MountedFile) error {
		goal := fieldsGoal()
		w := &goal.Workload
		w.Configs = []Config{{Name: "conf", Content: "x"}}
		w.Secrets = []SecretRef{{Name: "login", Version: "v1", Format: SecretMap}}
		w.Containers[0].Env = append(w.Containers[0].Env, ContainerEnv{Name: "USED", Secret: &SecretKey{Name: "login", Key: "a"}})
		w.Containers[0].Mounts = append(w.Containers[0].Mounts, ContainerMount{Path: "/etc/app", Files: files})
		return validateGroup(*w)
	}
	if err := with(MountedFile{Name: "app.conf", Config: "conf"}, MountedFile{Name: "deep/key", Secret: "login", Key: "key", Executable: true}); err != nil {
		t.Error(err)
	}
	for name, files := range map[string][]MountedFile{
		"above":             {{Name: "../x", Config: "conf"}},
		"absolute":          {{Name: "/x", Config: "conf"}},
		"the link itself":   {{Name: "..data", Config: "conf"}},
		"twice":             {{Name: "x", Config: "conf"}, {Name: "x", Config: "conf"}},
		"a file and below":  {{Name: "x", Config: "conf"}, {Name: "x/y", Config: "conf"}},
		"nothing":           {{Name: "x"}},
		"two sources":       {{Name: "x", Config: "conf", Secret: "login", Key: "a"}},
		"an unknown config": {{Name: "x", Config: "other"}},
		"an unknown secret": {{Name: "x", Secret: "other", Key: "a"}},
		"a key of a config": {{Name: "x", Config: "conf", Key: "a"}},
	} {
		if err := with(files...); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
