package kube

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/arcbjorn/a4s/control"
)

// claim is a PersistentVolumeClaim, and who uses it. a4s has no claims: a volume belongs to
// the goal of whoever writes to it, and others may read it.
type claim struct {
	namespace, name string
	object          *Object
	writers         []*app
	readers         []*app
	looked          bool
	// first is the claim of pod 0 for one of another pod of the same StatefulSet, and ordinal
	// says of which. Its volume is called after the first one.
	first   *claim
	ordinal int
	others  []*claim
}

// ofPod makes the claim of another pod known, whose volume belongs to the same app.
func (i *importer) ofPod(first *claim, ordinal int, namespace, name string) {
	held := i.claim(namespace, name)
	held.first, held.ordinal = first, ordinal
	first.others = append(first.others, held)
}

func (i *importer) claim(namespace, name string) *claim {
	key := namespace + "/" + name
	if i.claims[key] == nil {
		i.claims[key] = &claim{namespace: namespace, name: name, object: i.find("PersistentVolumeClaim", namespace, name)}
	}
	return i.claims[key]
}

// volumeName is what the claim is called in a4s. One that was made from a volume of a4s has
// its name already.
func (c *claim) volumeName() string {
	if c.first != nil {
		return control.VolumeRef{Name: c.first.volumeName(), Each: true}.Volume(c.ordinal)
	}
	if c.object != nil {
		return ClaimVolume(c.object.typed.(*corev1.PersistentVolumeClaim))
	}
	return scoped(c.namespace, c.name)
}

// ClaimVolume is what the volume of a claim is called, unless it is one that a StatefulSet makes for a
// later copy.
func ClaimVolume(claim *corev1.PersistentVolumeClaim) string {
	if claim.Labels[managedByLabel] == managedBy {
		return claim.Name
	}
	return scoped(claim.Namespace, claim.Name)
}

// owner is whose volume it is: whoever writes to it, or else the first who reads it.
func (c *claim) owner() *app {
	if c.first != nil {
		return c.first.owner()
	}
	if len(c.writers) > 0 {
		return c.writers[0]
	}
	for _, reader := range c.readers {
		if !reader.job {
			return reader
		}
	}
	return c.readers[0]
}

// spec looks at what a claim asks for. a4s makes a directory on the node, however large.
func (c *claim) spec(on subject, path string, object *corev1.PersistentVolumeClaim, i *importer) {
	if c.looked {
		return
	}
	c.looked = true
	object = object.DeepCopy()
	take(&object.TypeMeta)
	take(&object.Status)
	take(&object.Spec.AccessModes)
	take(&object.Spec.StorageClassName)
	if object.Annotations[boundAnnotation] == "yes" {
		// The volume was found for the claim, and nobody has asked for this one.
		take(&object.Spec.VolumeName)
	}
	if mode := take(&object.Spec.VolumeMode); mode != nil && *mode != corev1.PersistentVolumeFilesystem {
		on.refuse(joinPath(path, "spec.volumeMode"), "%s", why["volumeDevices"])
	}
	delete(object.Spec.Resources.Requests, corev1.ResourceStorage)
	delete(object.Spec.Resources.Limits, corev1.ResourceStorage)
	i.metadata(&object.ObjectMeta)
	leftovers(object, path, on)
}

// findClaims finds out who writes to a claim before any app is converted, because that
// decides whose volume it is.
func (i *importer) findClaims() {
	for _, a := range i.apps {
		claimed := make(map[string]string)
		only := make(map[string]bool)
		for _, volume := range a.pod.Volumes {
			if source := volume.PersistentVolumeClaim; source != nil {
				claimed[volume.Name], only[volume.Name] = source.ClaimName, source.ReadOnly
			}
		}
		for name, claimName := range a.templates {
			claimed[name] = claimName
		}
		for _, name := range sortedKeys(claimed) {
			used, writes := false, false
			for _, container := range append(slices.Clone(a.pod.InitContainers), a.pod.Containers...) {
				for _, mount := range container.VolumeMounts {
					if mount.Name == name {
						used, writes = true, writes || !mount.ReadOnly && !only[name]
					}
				}
			}
			held := i.claim(a.namespace(), claimed[name])
			switch {
			case writes:
				held.writers = append(held.writers, a)
			case used:
				held.readers = append(held.readers, a)
			}
		}
	}
	for _, key := range sortedKeys(i.claims) {
		held := i.claims[key]
		if held.object != nil {
			held.spec(i.report.on(held.object.String()), "", held.object.typed.(*corev1.PersistentVolumeClaim), i)
		}
		if len(held.writers)+len(held.readers) == 0 {
			continue
		}
		if held.first != nil {
			for _, second := range held.writers {
				second.on.refuse("", "it writes to claim %s, and so does %s; a volume of a4s has one writer. Mount it with readOnly: true where it is only read",
					held.name, held.owner().object)
			}
			continue
		}
		for _, second := range held.writers[min(1, len(held.writers)):] {
			second.on.refuse("", "it writes to claim %s, and so does %s; a volume of a4s has one writer. Mount it with readOnly: true where it is only read, "+
				"or put both into one app", held.name, held.writers[0].object)
		}
		name := held.volumeName()
		// Of two namespaces the first one keeps it, which only the controller knows. Refused here, a claim
		// of one could hold up the app of the other.
		if other := i.volumes[name]; other != "" && (i.options.Cluster == nil || namespaceOf(other) == namespaceOf(key)) {
			held.owner().on.refuse("", "claims %s and %s would both be volume %q, and a4s has one list of names", other, key, name)
		}
		i.volumes[name] = key
		held.owner().on.change("", "volume %q begins empty on its node; the data of claim %s does not come along", name, held.name)
	}
}

// podVolumes is what the containers of one app can mount.
type podVolumes struct {
	importer *importer
	app      *app
	byName   map[string]*podVolume
	security podSecurity
	refs     []control.VolumeRef
	configs  []control.Config
	scratch  []control.ScratchVolume
	hosts    []control.HostPath
	// taken says which container has a scratch directory.
	taken map[string]string
	at    string
}

type podVolume struct {
	path    string
	mounted bool
	// claim, config, secret, empty and host are the kinds there are; one of them is set.
	claim    string
	readOnly bool
	config   *corev1.ConfigMapVolumeSource
	secret   *corev1.SecretVolumeSource
	empty    *corev1.EmptyDirVolumeSource
	host     *corev1.HostPathVolumeSource
	// projected is a volume that is put together from several.
	projected *corev1.ProjectedVolumeSource
}

// unread refuses what nobody asks a source of a volume for, whether it is mounted or not.
func (v *podVolume) unread(on subject) {
	items := func(items []corev1.KeyToPath) {
		for index := range items {
			take(&items[index].Key)
			take(&items[index].Path)
			take(&items[index].Mode)
		}
	}
	if v.config != nil {
		rest := v.config.DeepCopy()
		take(&rest.Name)
		take(&rest.DefaultMode)
		take(&rest.Optional)
		items(rest.Items)
		leftovers(rest, v.path+".configMap", on)
	}
	if v.secret != nil {
		rest := v.secret.DeepCopy()
		take(&rest.SecretName)
		take(&rest.DefaultMode)
		take(&rest.Optional)
		items(rest.Items)
		leftovers(rest, v.path+".secret", on)
	}
	if v.projected != nil {
		rest := v.projected.DeepCopy()
		take(&rest.DefaultMode)
		for index := range rest.Sources {
			source := &rest.Sources[index]
			if source.ConfigMap != nil {
				take(&source.ConfigMap.Name)
				take(&source.ConfigMap.Optional)
				items(source.ConfigMap.Items)
			}
			if source.Secret != nil {
				take(&source.Secret.Name)
				take(&source.Secret.Optional)
				items(source.Secret.Items)
			}
			if token := source.ServiceAccountToken; token != nil {
				// How long one lasts is up to a4s-kube, and whom it is for to the API.
				take(&token.Path)
				take(&token.ExpirationSeconds)
			}
			if told := source.DownwardAPI; told != nil {
				for at := range told.Items {
					take(&told.Items[at].Path)
					take(&told.Items[at].FieldRef)
					take(&told.Items[at].Mode)
				}
			}
		}
		leftovers(rest, v.path+".projected", on)
	}
	if v.empty != nil {
		rest := v.empty.DeepCopy()
		take(&rest.Medium)
		take(&rest.SizeLimit)
		leftovers(rest, v.path+".emptyDir", on)
	}
	if v.host != nil {
		rest := v.host.DeepCopy()
		take(&rest.Path)
		take(&rest.Type)
		leftovers(rest, v.path+".hostPath", on)
	}
}

func (i *importer) podVolumes(a *app, volumes []corev1.Volume, security podSecurity) *podVolumes {
	v := &podVolumes{
		importer: i, app: a, byName: make(map[string]*podVolume), security: security,
		taken: make(map[string]string), at: a.path + ".volumes",
	}
	for index := range volumes {
		volume := volumes[index]
		made := &podVolume{path: fmt.Sprintf("%s[%d]", v.at, index)}
		v.byName[take(&volume.Name)] = made
		known := true
		switch {
		case volume.PersistentVolumeClaim != nil:
			source := take(&volume.PersistentVolumeClaim)
			made.claim, made.readOnly = source.ClaimName, source.ReadOnly
		case volume.ConfigMap != nil:
			made.config = take(&volume.ConfigMap)
		case volume.Secret != nil:
			made.secret = take(&volume.Secret)
		case volume.EmptyDir != nil:
			made.empty = take(&volume.EmptyDir)
		case volume.HostPath != nil:
			made.host = take(&volume.HostPath)
		case volume.Projected != nil:
			made.projected = take(&volume.Projected)
		default:
			known = false
		}
		if !known {
			a.on.refuse(made.path, "a4s mounts claims, ConfigMaps, Secrets, projected volumes of these, emptyDir and hostPath, and nothing else")
			continue
		}
		leftovers(&volume, made.path, a.on)
		made.unread(a.on)
	}
	for name, claimName := range a.templates {
		v.byName[name] = &podVolume{path: templatesPath, claim: claimName}
	}
	return v
}

// declare puts what was mounted into the workload.
func (v *podVolumes) declare(w *control.WorkloadSpec) {
	for _, name := range sortedKeys(v.byName) {
		if volume := v.byName[name]; !volume.mounted && volume.path != "" {
			v.app.on.change(volume.path, "no container mounts it, so it is left out")
		}
	}
	w.Volumes, w.Configs, w.Scratch, w.HostPaths = v.refs, v.configs, v.scratch, v.hosts
}

const templatesPath = "spec.volumeClaimTemplates"

const shmPath = "/dev/shm"

func (v *podVolumes) mounts(a *app, container string, mounts []corev1.VolumeMount, made *control.WorkloadContainer) []control.ContainerMount {
	var converted []control.ContainerMount
	for index, mount := range mounts {
		where := fmt.Sprintf("%s.volumeMounts[%d]", container, index)
		name, target, readOnly, part := take(&mount.Name), cleanPath(take(&mount.MountPath)), take(&mount.ReadOnly), take(&mount.SubPath)
		if spread := take(&mount.MountPropagation); spread != nil && *spread != corev1.MountPropagationNone {
			a.on.refuse(where+".mountPropagation", "mounts of the host do not show in a container later")
		}
		if recursive := take(&mount.RecursiveReadOnly); recursive != nil && *recursive != corev1.RecursiveReadOnlyDisabled {
			a.on.change(where+".recursiveReadOnly", "what is mounted below it is not looked at")
		}
		leftovers(&mount, where, a.on)
		volume := v.byName[name]
		if volume != nil {
			volume.mounted = true
		}
		switch {
		case volume == nil:
			a.on.refuse(where+".name", "there is no volume %q", name)
		case volume.claim != "":
			converted = append(converted, v.durable(a, where, volume, target, readOnly, part))
		case part == "" && (volume.projected != nil || v.importer.options.Cluster != nil && (volume.config != nil || volume.secret != nil)):
			converted = append(converted, v.directory(a, volume, target)...)
		case volume.projected != nil:
			files := v.directory(a, volume, target)
			if len(files) == 0 {
				continue
			}
			at := slices.IndexFunc(files[0].Files, func(file control.MountedFile) bool { return file.Name == path.Clean(part) })
			if at < 0 {
				a.on.refuse(where+".subPath", "there is no file %q in the volume", part)
				continue
			}
			file := files[0].Files[at]
			converted = append(converted, control.ContainerMount{Config: file.Config, Secret: file.Secret, Key: file.Key, Path: target, Executable: file.Executable})
		case volume.config != nil:
			converted = append(converted, v.config(a, where, volume, target, part)...)
		case volume.secret != nil:
			converted = append(converted, v.secret(a, where, volume, target, part)...)
		case volume.empty != nil && target == shmPath && volume.empty.Medium == corev1.StorageMediumMemory && part == "":
			if limit := volume.empty.SizeLimit; limit != nil {
				made.ShmMB = megabytes(*limit)
			} else if v.importer.options.Cluster != nil {
				made.ShmMB = defaultScratchMB
			} else {
				a.on.refuse(volume.path+".emptyDir.sizeLimit", "it is required: it counts toward the memory limit")
			}
		case volume.empty != nil:
			converted = append(converted, v.empty(a, where, name, volume, target, part, made.Name, readOnly)...)
		case volume.host != nil:
			converted = append(converted, v.host(a, where, name, volume, target, readOnly, part))
		}
	}
	return converted
}

func (v *podVolumes) durable(a *app, where string, volume *podVolume, target string, readOnly bool, part string) control.ContainerMount {
	held := v.importer.claim(a.namespace(), volume.claim)
	if held.object != nil {
		v.importer.uses(a, held.object)
	}
	name, owner := held.volumeName(), held.owner()
	mount := control.ContainerMount{Volume: name, Path: target, ReadOnly: readOnly || volume.readOnly || owner != a, SubPath: cleanPath(part)}
	if slices.ContainsFunc(v.refs, func(ref control.VolumeRef) bool { return ref.Name == name }) {
		return mount
	}
	ref := control.VolumeRef{Name: name}
	if owner == a && volume.path == templatesPath {
		ref.Each = a.each
	}
	if owner != a {
		ref.Shared, ref.ReadOnly = true, true
	} else {
		ref.ReadOnly = len(held.writers) == 0
		readers := slices.Concat(held.writers, held.readers)
		for _, other := range held.others {
			readers = append(readers, other.readers...)
		}
		for _, reader := range readers {
			if reader != a && !slices.Contains(ref.Readers, reader.goal.Workload.Name) {
				ref.Readers = append(ref.Readers, reader.goal.Workload.Name)
			}
		}
		slices.Sort(ref.Readers)
		if group := v.security.volumes; group != nil {
			// kubelet gives the volume to the group and lets it write, and new files
			// belong to it as well.
			ref.Owner = &control.VolumeOwner{GID: int(*group), Mode: "2770"}
			if user := v.security.user; user != nil {
				ref.Owner.UID = int(*user)
			}
		}
	}
	v.refs = append(v.refs, ref)
	return mount
}

// file is one entry of a ConfigMap or a Secret, and where in the volume it is.
type file struct {
	key, path string
}

// files lists what a volume shows of its entries, in a fixed order.
func files(keys []string, items []corev1.KeyToPath) []file {
	var listed []file
	if len(items) == 0 {
		for _, key := range keys {
			listed = append(listed, file{key, key})
		}
		return listed
	}
	for _, item := range items {
		listed = append(listed, file{item.Key, item.Path})
	}
	return listed
}

// place decides which files a mount shows and where. With a subPath it is one of them,
// and otherwise all of them in a directory.
func place(a *app, where, target, part string, listed []file) []file {
	if part == "" {
		if len(listed) > 0 {
			a.on.change(where+".mountPath", "the files are put into %s one by one, so what the image has there stays; Kubernetes hides that", target)
		}
		placed := make([]file, 0, len(listed))
		for _, each := range listed {
			placed = append(placed, file{each.key, path.Join(target, each.path)})
		}
		return placed
	}
	for _, each := range listed {
		if each.path == path.Clean(part) {
			return []file{{each.key, target}}
		}
	}
	a.on.refuse(where+".subPath", "there is no file %q in the volume", part)
	return nil
}

// runs reports whether one entry of a ConfigMap or a Secret is a file that can be started.
func runs(standard *int32, items []corev1.KeyToPath, key string) bool {
	mode := standard
	for _, item := range items {
		if item.Key == key && item.Mode != nil {
			mode = item.Mode
		}
	}
	return mode != nil && *mode&0o111 != 0
}

func (a *app) modes(where string, standard *int32, items []corev1.KeyToPath) {
	modes := []*int32{standard}
	for _, item := range items {
		modes = append(modes, item.Mode)
	}
	for _, mode := range modes {
		if mode == nil {
			continue
		}
		if *mode&0o044 != 0o044 {
			a.on.change(where, "every user of the container can read the file (0444), and some programs refuse a key like that")
		}
	}
}

// directory is a volume of files as Kubernetes shows it: a directory with these and no others.
func (v *podVolumes) directory(a *app, volume *podVolume, target string) []control.ContainerMount {
	var sources []corev1.VolumeProjection
	standard := (*int32)(nil)
	switch {
	case volume.projected != nil:
		sources, standard = volume.projected.Sources, volume.projected.DefaultMode
	case volume.config != nil:
		standard = volume.config.DefaultMode
		sources = []corev1.VolumeProjection{{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: volume.config.LocalObjectReference, Items: volume.config.Items, Optional: volume.config.Optional}}}
	default:
		standard = volume.secret.DefaultMode
		sources = []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: volume.secret.SecretName}, Items: volume.secret.Items, Optional: volume.secret.Optional}}}
	}
	mount := control.ContainerMount{Path: target}
	add := func(file control.MountedFile) {
		// Of two sources with the same file the later one counts.
		mount.Files = slices.DeleteFunc(mount.Files, func(other control.MountedFile) bool { return other.Name == file.Name })
		mount.Files = append(mount.Files, file)
	}
	for index, source := range sources {
		where := volume.path
		if volume.projected != nil {
			where = fmt.Sprintf("%s.projected.sources[%d]", volume.path, index)
		}
		if from := source.ServiceAccountToken; from != nil {
			if v.ofAccount(a, where+".serviceAccountToken") {
				add(control.MountedFile{Name: path.Clean(from.Path), Secret: AccountSecret, Key: AccountToken})
			}
			continue
		}
		if from := source.DownwardAPI; from != nil {
			for at, each := range from.Items {
				if each.FieldRef == nil || each.FieldRef.FieldPath != "metadata.namespace" {
					a.on.refuse(fmt.Sprintf("%s.downwardAPI.items[%d]", where, at), "a file can hold the namespace, and nothing else about the pod")
					continue
				}
				if v.ofAccount(a, where+".downwardAPI") {
					add(control.MountedFile{Name: path.Clean(each.Path), Secret: AccountSecret, Key: AccountNamespace})
				}
			}
			continue
		}
		if from := source.ConfigMap; from != nil && from.Name == rootAuthority && v.importer.options.Cluster != nil {
			for _, each := range files([]string{AccountAuthority}, from.Items) {
				if each.key == AccountAuthority && v.ofAccount(a, where+".configMap") {
					add(control.MountedFile{Name: path.Clean(each.path), Secret: AccountSecret, Key: AccountAuthority})
				}
			}
			continue
		}
		if from := source.ConfigMap; from != nil {
			data, found := v.importer.configMap(a, where+".configMap", from.Name, from.Optional)
			if !found {
				continue
			}
			a.modes(where+".configMap", standard, from.Items)
			for _, each := range files(sortedKeys(data), from.Items) {
				content, there := data[each.key]
				if !there {
					a.on.refuse(where+".configMap.items", "ConfigMap %s has no entry %q", from.Name, each.key)
					continue
				}
				add(control.MountedFile{Name: path.Clean(each.path), Config: v.held(a, from.Name, each.key, content, runs(standard, from.Items, each.key))})
			}
		}
		if from := source.Secret; from != nil {
			keys, known := v.importer.secretKeys(a, from.Name)
			if !known && len(from.Items) == 0 {
				if from.Optional != nil && *from.Optional {
					continue
				}
				a.waiting = true
				a.on.refuse(where+".secret", "the entries of Secret %s are not known, and each becomes a file; give the Secret as well "+
					"(its values are not read), or name the files under items", from.Name)
				continue
			}
			a.modes(where+".secret", standard, from.Items)
			for _, each := range files(keys, from.Items) {
				if known && !slices.Contains(keys, each.key) {
					a.on.refuse(where+".secret.items", "Secret %s has no entry %q", from.Name, each.key)
					continue
				}
				v.importer.secret(a, from.Name)
				add(control.MountedFile{Name: path.Clean(each.path), Secret: from.Name, Key: each.key, Executable: runs(standard, from.Items, each.key)})
			}
		}
	}
	if len(mount.Files) == 0 {
		if v.importer.options.Cluster == nil {
			a.on.change(volume.path, "it has no files, so it is not mounted")
			return nil
		}
		// The directory is there in Kubernetes. What belongs into it may come later, and is often
		// made by the app itself.
		for name, own := range v.byName {
			if own != volume {
				continue
			}
			return v.onDisk(name, target, "", true)
		}
	}
	return []control.ContainerMount{mount}
}

// rootAuthority is the ConfigMap that Kubernetes puts into every namespace, with the certificate that
// its API is recognized by.
const rootAuthority = "kube-root-ca.crt"

// ofAccount reports whether a pod can be given what belongs to its service account.
func (v *podVolumes) ofAccount(a *app, where string) bool {
	if a.account == "" {
		a.on.refuse(where, "only a pod with a service account of its own has access to the API")
		return false
	}
	a.usesToken = true
	return true
}

// held returns the name of the config that has one entry of a ConfigMap.
func (v *podVolumes) held(a *app, configMap, key, content string, runs bool) string {
	object := v.importer.find("ConfigMap", a.namespace(), configMap)
	name := v.configName(object, key)
	if _, known := a.configs[name]; !known {
		a.configs[name] = configKey{object, key}
		v.configs = append(v.configs, control.Config{Name: name, Content: content})
	}
	if runs {
		at := slices.IndexFunc(v.configs, func(config control.Config) bool { return config.Name == name })
		v.configs[at].Executable = true
	}
	return name
}

func (v *podVolumes) config(a *app, where string, volume *podVolume, target, part string) []control.ContainerMount {
	source := volume.config
	data, found := v.importer.configMap(a, volume.path+".configMap", source.Name, source.Optional)
	if !found {
		return nil
	}
	a.modes(volume.path+".configMap.defaultMode", source.DefaultMode, source.Items)
	var mounts []control.ContainerMount
	for _, each := range place(a, where, target, part, files(sortedKeys(data), source.Items)) {
		content, there := data[each.key]
		if !there {
			a.on.refuse(volume.path+".configMap.items", "ConfigMap %s has no entry %q", source.Name, each.key)
			continue
		}
		name := v.held(a, source.Name, each.key, content, runs(source.DefaultMode, source.Items, each.key))
		mounts = append(mounts, control.ContainerMount{Config: name, Path: each.path})
	}
	return mounts
}

var notInName = regexp.MustCompile(`[^a-z0-9]+`)

// configName makes one name of a ConfigMap and one of its entries. One that was made from a
// goal has the names of that goal.
func (v *podVolumes) configName(object *Object, key string) string {
	slug := func(text string) string {
		return strings.Trim(notInName.ReplaceAllString(strings.ToLower(text), "-"), "-")
	}
	name := slug(object.Name + "-" + key)
	if object.typed.(*corev1.ConfigMap).Labels[managedByLabel] == managedBy && slug(key) == key {
		name = key
	}
	origin := configKey{object, key}
	if taken, there := v.app.configs[name]; len(name) > 63 || there && taken != origin {
		digest := sha256.Sum256([]byte(object.Name + "/" + key))
		name = strings.Trim(name[:min(len(name), 54)], "-") + "-" + hex.EncodeToString(digest[:4])
	}
	return name
}

func (v *podVolumes) secret(a *app, where string, volume *podVolume, target, part string) []control.ContainerMount {
	source := volume.secret
	keys, known := v.importer.secretKeys(a, source.SecretName)
	if !known && len(source.Items) == 0 {
		a.on.refuse(volume.path+".secret", "the entries of Secret %s are not known, and each becomes a file; give the Secret as well "+
			"(its values are not read), or name the files under items", source.SecretName)
		return nil
	}
	if source.Optional != nil && *source.Optional {
		a.on.change(volume.path+".secret.optional", "a container does not start without its secrets")
	}
	a.modes(volume.path+".secret.defaultMode", source.DefaultMode, source.Items)
	var mounts []control.ContainerMount
	for _, each := range place(a, where, target, part, files(keys, source.Items)) {
		if known && !slices.Contains(keys, each.key) {
			a.on.refuse(volume.path+".secret.items", "Secret %s has no entry %q", source.SecretName, each.key)
			continue
		}
		v.importer.secret(a, source.SecretName)
		mounts = append(mounts, control.ContainerMount{
			Secret: source.SecretName, Key: each.key, Path: each.path, Executable: runs(source.DefaultMode, source.Items, each.key),
		})
	}
	return mounts
}

const defaultScratchMB = 64

func namespaceOf(key string) string {
	namespace, _, _ := strings.Cut(key, "/")
	return namespace
}

// onDisk is scratch that all containers of a pod see, as an emptyDir is.
func (v *podVolumes) onDisk(name, target, part string, readOnly bool) []control.ContainerMount {
	at := slices.IndexFunc(v.scratch, func(scratch control.ScratchVolume) bool { return scratch.Name == name })
	if at < 0 {
		v.scratch = append(v.scratch, control.ScratchVolume{Name: name, OnDisk: true})
	} else {
		v.scratch[at].OnDisk, v.scratch[at].SizeMB = true, 0
	}
	return []control.ContainerMount{{Scratch: name, Path: target, SubPath: cleanPath(part), ReadOnly: readOnly}}
}

func (v *podVolumes) empty(a *app, where, name string, volume *podVolume, target, part, container string, readOnly bool) []control.ContainerMount {
	path := volume.path + ".emptyDir"
	switch volume.empty.Medium {
	case corev1.StorageMediumMemory:
	case corev1.StorageMediumDefault:
		if volume.empty.SizeLimit != nil {
			a.on.change(path+".sizeLimit", "it is on the disk of the node, where nobody holds it to a size")
		}
		return v.onDisk(name, target, part, readOnly)
	default:
		a.on.refuse(path+".medium", "a4s keeps it in memory")
	}
	if other := v.taken[name]; other != "" || part != "" {
		if v.importer.options.Cluster != nil {
			a.on.change(path+".medium", "in memory it would belong to one container and be mounted as a whole, so it is on the disk")
			return v.onDisk(name, target, part, readOnly)
		}
		if part != "" {
			a.on.refuse(where+".subPath", "in memory it is mounted as a whole; leave out the medium, or use a volume for each directory")
		} else {
			a.on.refuse(where, "%s has this emptyDir already, and in memory it belongs to one container and is empty whenever that starts; leave out the medium for what is shared", other)
		}
		return nil
	}
	v.taken[name] = container
	size := v.importer.options.ScratchMB
	if limit := volume.empty.SizeLimit; limit != nil {
		size = megabytes(*limit)
	}
	if goal, there := v.importer.options.known[a.object.scope()]; there && size == 0 {
		for _, scratch := range goal.Workload.Scratch {
			if scratch.Name == name {
				size = scratch.SizeMB
			}
		}
	}
	if size == 0 && v.importer.options.Cluster != nil {
		size = defaultScratchMB
		a.on.change(path+".sizeLimit", "it names none, and it takes from the memory limit, so it is %d MiB", size)
	}
	if size == 0 {
		a.on.refuse(path+".sizeLimit", "it is required, because it takes from the memory limit (for all that name none: --scratch-size 64Mi)")
	}
	v.scratch = append(v.scratch, control.ScratchVolume{Name: name, SizeMB: size})
	return []control.ContainerMount{{Scratch: name, Path: target}}
}

func (v *podVolumes) host(a *app, where, name string, volume *podVolume, target string, readOnly bool, part string) control.ContainerMount {
	path := volume.path + ".hostPath"
	if part != "" {
		a.on.refuse(where+".subPath", "name the directory of the node that is meant")
	}
	if kind := volume.host.Type; kind != nil {
		switch *kind {
		case corev1.HostPathUnset, corev1.HostPathDirectory, corev1.HostPathFile, corev1.HostPathSocket:
		default:
			a.on.refuse(path+".type", "a4s makes nothing on the node; the path has to be there")
		}
	}
	a.on.change(path, "a directory of the node needs a grant in the workload policy (host_paths)")
	at := slices.IndexFunc(v.hosts, func(host control.HostPath) bool { return host.Name == name })
	if at < 0 {
		v.hosts = append(v.hosts, control.HostPath{Name: name, Path: cleanPath(volume.host.Path)})
		at = len(v.hosts) - 1
	}
	v.hosts[at].Write = v.hosts[at].Write || !readOnly
	return control.ContainerMount{HostPath: name, Path: target, ReadOnly: readOnly}
}
