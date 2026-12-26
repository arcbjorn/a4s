package kube

import (
	"encoding/json"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// A manifest can leave open which image a tag stands for, and who the process runs as. Both
// are decided when a pod starts, and Kubernetes reports what came out of it. So the pods of an
// app can be given as well. They are asked for these two things and are not converted.

// seen is what a running pod says about one container.
type seen struct {
	name, image string
	// imageID names the image with its digest.
	imageID string
	user    *corev1.LinuxContainerUser
}

// digest is the one of the image in its registry. Some runtimes report another one, of the
// image's configuration, and nothing can be pulled by that.
func (s *seen) digest() string {
	if s == nil {
		return ""
	}
	_, digest, _ := strings.Cut(s.imageID, "@")
	return digest
}

// controlled reports whether something else makes this pod.
func controlled(pod metav1.Object) bool { return metav1.GetControllerOfNoCopy(pod) != nil }

// ask looks for a container in the pods of an app. The image has to be the one of the manifest,
// because a pod may still be from before the last change. If two pods say different things, none
// of them is believed.
func (i *importer) ask(a *app, container, image string) *seen {
	var found *seen
	for _, object := range i.all("Pod") {
		pod := object.typed.(*corev1.Pod)
		if object.Namespace != a.namespace() || len(a.labels) == 0 || !labels.SelectorFromSet(a.labels).Matches(labels.Set(pod.Labels)) {
			continue
		}
		same := func(c corev1.Container) bool { return c.Name == container && c.Image == image }
		if !slices.ContainsFunc(pod.Spec.Containers, same) && !slices.ContainsFunc(pod.Spec.InitContainers, same) {
			continue
		}
		for _, status := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
			if status.Name != container || status.ImageID == "" {
				continue
			}
			one := &seen{name: container, image: image, imageID: status.ImageID}
			if status.User != nil {
				one.user = status.User.Linux
			}
			if found != nil && (found.digest() != one.digest() || !sameUser(found.user, one.user)) {
				return nil
			}
			found = one
		}
	}
	return found
}

func sameUser(a, b *corev1.LinuxContainerUser) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.UID == b.UID && a.GID == b.GID && slices.Equal(a.SupplementalGroups, b.SupplementalGroups)
}

// believe notes that something about a goal is known from a pod, so that it is kept with it.
func (a *app) believe(what *seen) {
	if !slices.ContainsFunc(a.believed, func(each *seen) bool { return each.name == what.name }) {
		a.believed = append(a.believed, what)
	}
}

// testimony is a pod that says what was believed and nothing else. It is kept with the goal,
// because its objects alone would not lead to it again. It has nothing of one particular pod
// in it, or a goal would change with every restart.
func (a *app) testimony() (*Object, error) {
	if len(a.believed) == 0 {
		return nil, nil
	}
	slices.SortFunc(a.believed, func(x, y *seen) int { return strings.Compare(x.name, y.name) })
	var containers, statuses []map[string]any
	for _, each := range a.believed {
		containers = append(containers, map[string]any{"name": each.name, "image": each.image})
		status := map[string]any{"name": each.name, "imageID": each.imageID}
		if each.user != nil {
			status["user"] = map[string]any{"linux": each.user}
		}
		statuses = append(statuses, status)
	}
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{
			"name": a.object.Name, "namespace": a.object.Namespace, "labels": a.labels,
			"ownerReferences": []map[string]any{{"apiVersion": a.object.APIVersion, "kind": a.object.Kind, "name": a.object.Name, "uid": "", "controller": true}},
		},
		"spec": map[string]any{"containers": containers}, "status": map[string]any{"containerStatuses": statuses},
	})
	if err != nil {
		return nil, err
	}
	return &Object{APIVersion: "v1", Kind: "Pod", Namespace: a.object.Namespace, Name: a.object.Name, Raw: raw}, nil
}
