package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// newGoal writes a goal that can be submitted as it is. A goal names an image by its digest,
// so that everybody who reads it knows what runs, and nobody wants to look that up by hand.
func (c *cli) newGoal(args []string) error {
	flags := c.flagSet("new")
	name := flags.String("name", "", "`name` of the goal and its workload")
	image := flags.String("image", "", "`image` with a tag, such as docker.io/library/caddy:2")
	port := flags.Int("port", 0, "the TCP `port` the app listens on")
	host := flags.String("host", "", "`name` under which it is served over HTTPS, with a port if that is not 443")
	public := flags.Bool("public", false, "for everybody: its certificate comes from a public authority, and it needs an approval")
	replicas := flags.Int("replicas", 1, "how many copies")
	cpu := flags.Int("cpu", 100, "`thousandths` of a processor for each copy")
	memory := flags.Int("memory", 128, "`megabytes` of memory for each copy")
	volume := flags.String("volume", "", "keep data: `name:/path` in the container")
	user := flags.String("user", "", "`uid:gid` to run as (default: that of the image)")
	on := flags.String("node", "", "the only `node` it may run on, which a server for production wants to know")
	internet := flags.Bool("internet", false, "let it reach the internet, on ports 80 and 443")
	if err := parse(flags, args, "name"); err != nil {
		return err
	}
	if *name == "" || *image == "" {
		return errors.New("name and image are required")
	}
	named, err := reference.ParseDockerRef(*image)
	if err != nil {
		return fmt.Errorf("image %q: %w", *image, err)
	}
	ctx, stop := signalContext()
	defer stop()
	facts, err := inspectImage(ctx, named.String())
	if err != nil {
		return err
	}
	goal := control.Goal{APIVersion: control.APIVersion, ID: *name, Objective: "Keep " + *name + " running."}
	goal.Workload = control.WorkloadSpec{
		Name: *name, Image: reference.TrimNamed(named).String() + "@" + facts.Digest,
		Replicas: *replicas, Port: *port, Resources: control.Resources{CPUMillis: *cpu, MemoryMB: *memory},
		Policy: &control.NetworkPolicy{Ingress: []control.IngressRule{}, Egress: []control.EgressRule{}},
	}
	if tagged, ok := named.(reference.Tagged); ok {
		// It is kept for whoever reads the goal, and for programs that look for a later one.
		goal.Workload.Image = reference.TrimNamed(named).String() + ":" + tagged.Tag() + "@" + facts.Digest
	}
	if *on != "" {
		goal.Constraints.AllowedNodes = []string{*on}
	}
	runsAs := cmp.Or(*user, fmt.Sprintf("%d:%d", facts.UID, facts.GID))
	if !strings.HasPrefix(runsAs, "0") {
		goal.Workload.User = runsAs
	}
	if *internet {
		for _, to := range []int{80, 443} {
			goal.Workload.Policy.Egress = append(goal.Workload.Policy.Egress, control.EgressRule{ToCIDR: "0.0.0.0/0", Port: to})
		}
	}
	if *volume != "" {
		at, path, ok := strings.Cut(*volume, ":")
		if !ok {
			return fmt.Errorf("volume is name:/path, and not %q", *volume)
		}
		goal.Workload.Stateful = true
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
	if err := validateAlone(goal); err != nil {
		return err
	}
	if err := writeGoal(c.stdout, goal); err != nil {
		return err
	}
	if goal.Workload.User == "" {
		fmt.Fprintf(c.stderr, "a4s: %s runs as root in its container; a server for production refuses that, and --user names another one\n", *image)
	}
	return nil
}

// writeGoal writes a goal as a person would, with where its schema is.
func writeGoal(out io.Writer, goal control.Goal) error {
	raw, err := json.Marshal(goal)
	if err != nil {
		return err
	}
	raw = append([]byte(`{"$schema":"`+schemaAddress+`",`), raw[1:]...)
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
