package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/distribution/reference"

	"github.com/arcbjorn/a4s/control"
	"github.com/arcbjorn/a4s/node"
)

// schemaAddress is what editors read to complete and check a goal.
const schemaAddress = "https://raw.githubusercontent.com/arcbjorn/a4s/master/docs/goal.schema.json"

// inspectImage asks a registry what a tag stands for. A test asks nobody.
var inspectImage = func(ctx context.Context, image string) (node.ImageFacts, error) {
	return (&node.RegistryImages{}).Inspect(ctx, image)
}

// listFlag is a flag that can be given several times.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }

func (l *listFlag) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// newGoal writes a goal that can be submitted as it is. A goal names an image by its digest,
// so that everybody who reads it knows what runs, and nobody wants to look that up by hand.
//
// It may reach nothing that was not said. That is the point with a program that somebody else
// can talk into things, and no harm for others.
func (c *cli) newGoal(args []string) error {
	// What comes after -- is for the app.
	var arguments []string
	if at := slices.Index(args, "--"); at >= 0 {
		args, arguments = args[:at], args[at+1:]
	}
	flags := c.flagSet("new")
	name := flags.String("name", "", "`name` of the goal and its workload")
	image := flags.String("image", "", "`image` with a tag, such as docker.io/library/caddy:2")
	port := flags.Int("port", 0, "TCP `port` that the workload listens on; omit it for a workload that accepts no connections")
	ready := flags.String("ready", "", "HTTP `path` that answers once the workload is ready, such as /health (default: the port accepts connections)")
	host := flags.String("host", "", "host `name` of the HTTPS route, optionally with a port")
	public := flags.Bool("public", false, "expose the route to the internet, with a Let's Encrypt certificate; requires an approval")
	replicas := flags.Int("replicas", 1, "number of replicas")
	cpu := flags.Int("cpu", 100, "CPU limit of each replica, in `thousandths` of a CPU")
	memory := flags.Int("memory", 128, "memory limit of each replica, in `megabytes`")
	gpus := flags.Int("gpus", 0, "number of GPUs of each replica")
	gpuMemory := flags.Int("gpu-memory", 0, "minimum memory of each GPU, in `megabytes`; with --gpu-shared, the amount that the replica uses")
	gpuKind := flags.String("gpu-kind", "", "`vendor/class` of the GPU, such as nvidia.com/gpu")
	gpuShared := flags.Bool("gpu-shared", false, "allow other shared workloads on the same GPU; requires --gpu-memory")
	volume := flags.String("volume", "", "mount a persistent volume, as `name:/path`")
	user := flags.String("user", "", "`uid:gid` of the process (default: the user of the image)")
	on := flags.String("node", "", "run only on this `node`; required in production")
	once := flags.Bool("once", false, "run as a job, once")
	every := flags.String("every", "", "run as a job on a cron `schedule` in UTC, such as \"0 6 * * *\"")
	internet := flags.Bool("internet", false, "allow connections to the internet on ports 80 and 443")
	var to, from, env listFlag
	flags.Var(&to, "to", "allow connections to `workload:port`; repeatable")
	flags.Var(&from, "from", "allow connections from `workload`; repeatable")
	flags.Var(&env, "env", "environment variable, as `NAME=value`; not for secrets; repeatable")
	if err := parse(flags, args, "name"); err != nil {
		return err
	}
	if *name == "" || *image == "" {
		return errors.New("name and image are required")
	}
	if *once && *every != "" {
		return errors.New("a job runs once or on a schedule, and not both")
	}
	if *ready != "" && (*port == 0 || *once || *every != "") {
		return errors.New("--ready is for a service, and requires --port")
	}
	named, err := reference.ParseDockerRef(*image)
	if err != nil {
		return fmt.Errorf("image %q: %w", *image, err)
	}
	policy, err := onlyThese(to, from, *port, *internet)
	if err != nil {
		return err
	}
	variables := make([]control.EnvVar, len(env))
	for i, each := range env {
		variable, value, ok := strings.Cut(each, "=")
		if !ok {
			return fmt.Errorf("env is NAME=value, and not %q", each)
		}
		variables[i] = control.EnvVar{Name: variable, Value: value}
	}
	ctx, stop := signalContext()
	defer stop()
	facts, err := inspectImage(ctx, named.String())
	if err != nil {
		return err
	}
	pinned := reference.TrimNamed(named).String() + "@" + facts.Digest
	if tagged, ok := named.(reference.Tagged); ok {
		// It is kept for whoever reads the goal, and for programs that look for a later one.
		pinned = reference.TrimNamed(named).String() + ":" + tagged.Tag() + "@" + facts.Digest
	}
	goal := control.Goal{APIVersion: control.APIVersion, ID: *name, Objective: "Keep " + *name + " running."}
	goal.Workload = control.WorkloadSpec{
		Name: *name, Image: pinned, Replicas: *replicas, Port: *port,
		Resources:  control.Resources{CPUMillis: *cpu, MemoryMB: *memory},
		LaunchSpec: control.LaunchSpec{Args: arguments, Env: variables}, Policy: policy,
	}
	if *gpus != 0 || *gpuMemory != 0 || *gpuShared || *gpuKind != "" {
		goal.Workload.GPU = &control.GPURequest{Count: cmp.Or(*gpus, 1), Kind: *gpuKind, MemoryMB: *gpuMemory, Shared: *gpuShared}
	}
	switch {
	case *once:
		goal.Objective = "Run " + *name + " one time."
		goal.Workload.Schedule = &control.Schedule{Once: true}
	case *every != "":
		goal.Objective = "Run " + *name + " when it is due."
		goal.Workload.Schedule = &control.Schedule{Cron: *every}
	}
	if *on != "" {
		goal.Constraints.AllowedNodes = []string{*on}
	}
	runsAs := cmp.Or(*user, fmt.Sprintf("%d:%d", facts.UID, facts.GID))
	if !strings.HasPrefix(runsAs, "0") {
		goal.Workload.User = runsAs
	}
	if *volume != "" {
		at, path, ok := strings.Cut(*volume, ":")
		if !ok {
			return fmt.Errorf("volume is name:/path, and not %q", *volume)
		}
		goal.Workload.Stateful = goal.Workload.Schedule == nil
		goal.Workload.Volumes = []control.VolumeRef{{Name: at, MountPath: path}}
	}
	if *host != "" {
		name, at, named := strings.Cut(*host, ":")
		goal.Route = &control.RouteSpec{Host: name, Port: 443, Exposure: "tailnet"}
		if named {
			if goal.Route.Port, err = strconv.Atoi(at); err != nil {
				return fmt.Errorf("host is NAME or NAME:PORT, and not %q", *host)
			}
		}
		if *public {
			goal.Route.Exposure = "public"
		}
	}
	if (*port == 0 || *ready != "") && goal.Workload.Schedule == nil {
		if goal.Workload, err = inContainers(goal.Workload, *ready); err != nil {
			return err
		}
	}
	if err := validateAlone(goal); err != nil {
		return err
	}
	if err := writeGoal(c.stdout, goal); err != nil {
		return err
	}
	if strings.HasPrefix(runsAs, "0") {
		fmt.Fprintf(c.stderr, "a4s: %s runs as root in its container; a server for production refuses that, and --user names another one\n", *image)
	}
	return nil
}

// onlyThese is a policy that opens what was said, and nothing else. The other side has to open
// it as well.
func onlyThese(to, from []string, port int, internet bool) (*control.NetworkPolicy, error) {
	policy := &control.NetworkPolicy{}
	for _, each := range to {
		workload, at, _ := strings.Cut(each, ":")
		number, err := strconv.Atoi(at)
		if err != nil || number < 1 {
			return nil, fmt.Errorf("to is workload:port, and not %q", each)
		}
		policy.Egress = append(policy.Egress, control.EgressRule{ToWorkload: workload, Port: number})
	}
	if internet {
		for _, at := range []int{80, 443} {
			policy.Egress = append(policy.Egress, control.EgressRule{ToCIDR: "0.0.0.0/0", Port: at})
		}
	}
	for _, workload := range from {
		if port == 0 {
			return nil, fmt.Errorf("%s cannot call an app without a port", workload)
		}
		policy.Ingress = append(policy.Ingress, control.IngressRule{FromWorkload: workload})
	}
	return policy, nil
}

// inContainers puts a workload into the form with containers. Only that form can have no port, in
// which case it is ready while its process runs, or an HTTP readiness probe.
func inContainers(short control.WorkloadSpec, ready string) (control.WorkloadSpec, error) {
	container := control.WorkloadContainer{Name: short.Name, Image: short.Image, Args: short.Args, Requests: short.Resources, GPU: short.GPU}
	for _, each := range short.Env {
		container.Env = append(container.Env, control.ContainerEnv{Name: each.Name, Value: each.Value})
	}
	if short.Port != 0 {
		container.Ports = []control.ContainerPort{{Port: short.Port}}
	}
	if ready != "" {
		container.Ready = &control.ProbeSpec{Kind: control.ProbeHTTP, Path: ready}
	}
	if short.User != "" {
		uid, gid, _ := strings.Cut(short.User, ":")
		user, err := strconv.Atoi(uid)
		if err != nil {
			return short, fmt.Errorf("user is uid:gid in numbers, and not %q", short.User)
		}
		group, err := strconv.Atoi(cmp.Or(gid, uid))
		if err != nil {
			return short, fmt.Errorf("user is uid:gid in numbers, and not %q", short.User)
		}
		container.User = &control.ContainerUser{UID: &user, GID: &group}
	}
	for _, each := range short.Volumes {
		container.Mounts = append(container.Mounts, control.ContainerMount{Volume: each.Name, Path: each.MountPath})
	}
	long := control.WorkloadSpec{Name: short.Name, Replicas: short.Replicas, Stateful: short.Stateful, Policy: short.Policy}
	long.Containers = []control.WorkloadContainer{container}
	for _, each := range short.Volumes {
		long.Volumes = append(long.Volumes, control.VolumeRef{Name: each.Name})
	}
	return long, nil
}

// unsaid leaves out what is written although it says nothing. A quote inside of a value has a
// backslash in front, so nothing that somebody gave is taken for one of these.
var unsaid = strings.NewReplacer(`"image":"",`, "", `"port":0,`, "", `"resources":{"cpu_millis":0,"memory_mb":0},`, "",
	`,"mount_path":""`, "", `"cron":"",`, "", `,"constraints":{}`, "")

// writeGoal writes a goal as a person would, with where its schema is.
func writeGoal(out io.Writer, goal control.Goal) error {
	raw, err := json.Marshal(goal)
	if err != nil {
		return err
	}
	raw = append([]byte(`{"$schema":"`+schemaAddress+`",`), unsaid.Replace(string(raw))[1:]...)
	var pretty strings.Builder
	encoder := json.NewEncoder(&pretty)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(json.RawMessage(raw)); err != nil {
		return err
	}
	_, err = io.WriteString(out, pretty.String())
	return err
}
