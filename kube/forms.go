package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/arcbjorn/a4s/control"
)

// long returns a goal with its workload in the long form, with containers, which is the one
// that looks like a pod. It means the same.
func long(goal control.Goal) control.Goal {
	goal = goal.Clone()
	w := &goal.Workload
	if w.Grouped() {
		return goal
	}
	container := control.WorkloadContainer{
		Name: w.Name, Image: w.Image, Attestation: w.Attestation, RollbackAttestation: w.RollbackAttestation,
		Command: w.Command, Args: w.Args, Requests: w.Resources, WritableRoot: true,
	}
	if w.Port != 0 {
		container.Ports = []control.ContainerPort{{Port: w.Port}}
	}
	if user, group, both := strings.Cut(w.User, ":"); user != "" {
		container.User = &control.ContainerUser{UID: number(user)}
		// Without a group it is the one in /etc/passwd of the image, here and in
		// Kubernetes. The long form of a goal cannot say that, and nobody runs this one.
		if both {
			container.User.GID = number(group)
		}
	}
	for _, variable := range w.Env {
		container.Env = append(container.Env, control.ContainerEnv{Name: variable.Name, Value: variable.Value})
	}
	for index := range w.Secrets {
		ref := &w.Secrets[index]
		for _, name := range ref.Env {
			container.Env = append(container.Env, control.ContainerEnv{Name: name, Secret: &control.SecretKey{Name: ref.Name, Key: name}})
		}
		if ref.MountPath != "" {
			container.Mounts = append(container.Mounts, control.ContainerMount{Secret: ref.Name, Key: ref.Key, Path: ref.MountPath})
		}
		if control.IsSecretFile(ref.Version) {
			ref.Format = control.SecretMap
		}
		ref.Env, ref.MountPath, ref.Key = nil, "", ""
	}
	for index := range w.Volumes {
		ref := &w.Volumes[index]
		container.Mounts = append(container.Mounts, control.ContainerMount{Volume: ref.Name, Path: ref.MountPath, ReadOnly: ref.ReadOnly || ref.Shared})
		ref.MountPath = ""
	}
	for _, file := range w.Files {
		name := fileName(file.Path)
		w.Configs = append(w.Configs, control.Config{Name: name, Content: file.Content})
		container.Mounts = append(container.Mounts, control.ContainerMount{Config: name, Path: file.Path})
	}
	w.Containers = []control.WorkloadContainer{container}
	w.Image, w.Port, w.Resources, w.LaunchSpec = "", 0, control.Resources{}, control.LaunchSpec{}
	w.Attestation, w.RollbackAttestation = nil, nil
	return goal
}

func number(text string) *int {
	value, _ := strconv.Atoi(text)
	return &value
}

// fileName calls a file by where it is, so that it keeps its name when another one is added.
func fileName(path string) string {
	name := strings.Trim(notInName.ReplaceAllString(strings.ToLower(path), "-"), "-")
	if len(name) > 63 || name == "" {
		digest := sha256.Sum256([]byte(path))
		name = strings.Trim("file-"+name[max(0, len(name)-40):], "-") + "-" + hex.EncodeToString(digest[:4])
	}
	return name
}

// short returns a goal in the short form, if it can be said in that. It is the way back from
// long, for a goal that was written that way: changing the form replaces every copy.
func short(goal control.Goal) (control.Goal, bool) {
	goal = goal.Clone()
	w := &goal.Workload
	if len(w.Containers) != 1 || len(w.Init) > 0 || len(w.Scratch) > 0 || len(w.HostPaths) > 0 || w.DNS != nil || w.TerminationSeconds != 0 {
		return goal, false
	}
	c := w.Containers[0]
	limited := c.Limits != (control.Resources{}) && c.Limits != c.Requests
	if limited || c.WorkDir != "" || !c.WritableRoot || len(c.AddCapabilities) > 0 || c.ShmMB != 0 ||
		c.StopSignal != "" || c.PreStopSeconds != 0 || c.Ready != nil || c.Startup != nil || c.Live != nil || len(c.Ports) > 1 {
		return goal, false
	}
	w.Image, w.Resources, w.Command, w.Args = c.Image, c.Requests, c.Command, c.Args
	w.Attestation, w.RollbackAttestation = c.Attestation, c.RollbackAttestation
	if len(c.Ports) == 1 {
		w.Port = c.Ports[0].Port
	}
	if user := c.User; user != nil {
		if user.UID == nil || len(user.Groups) > 0 {
			return goal, false
		}
		w.User = strconv.Itoa(*user.UID)
		if user.GID != nil {
			w.User += ":" + strconv.Itoa(*user.GID)
		}
	}
	secret := func(name string) *control.SecretRef {
		at := slices.IndexFunc(w.Secrets, func(ref control.SecretRef) bool { return ref.Name == name })
		if at < 0 {
			return nil
		}
		return &w.Secrets[at]
	}
	for _, variable := range c.Env {
		if variable.Secret == nil {
			w.Env = append(w.Env, control.EnvVar{Name: variable.Name, Value: variable.Value})
			continue
		}
		ref := secret(variable.Secret.Name)
		if ref == nil || variable.Secret.Key != variable.Name {
			return goal, false
		}
		ref.Env = append(ref.Env, variable.Name)
	}
	contents := make(map[string]string)
	for _, config := range w.Configs {
		contents[config.Name] = config.Content
	}
	mounted := make(map[string]bool)
	for _, mount := range c.Mounts {
		switch {
		case mount.Config != "":
			content, known := contents[mount.Config]
			if !known {
				return goal, false
			}
			w.Files = append(w.Files, control.ConfigFile{Path: mount.Path, Content: content})
		case mount.Secret != "":
			ref := secret(mount.Secret)
			if ref == nil || ref.MountPath != "" || len(ref.Env) > 0 {
				return goal, false
			}
			ref.MountPath, ref.Key = mount.Path, mount.Key
		case mount.Volume != "":
			at := slices.IndexFunc(w.Volumes, func(ref control.VolumeRef) bool { return ref.Name == mount.Volume })
			if at < 0 || mounted[mount.Volume] || mount.ReadOnly != (w.Volumes[at].ReadOnly || w.Volumes[at].Shared) {
				return goal, false
			}
			mounted[mount.Volume] = true
			w.Volumes[at].MountPath = mount.Path
		default:
			return goal, false
		}
	}
	for index := range w.Secrets {
		w.Secrets[index].Format = ""
	}
	if slices.ContainsFunc(w.Volumes, func(ref control.VolumeRef) bool { return ref.Owner != nil }) {
		return goal, false
	}
	w.ContainerGroup = control.ContainerGroup{}
	return goal, true
}
