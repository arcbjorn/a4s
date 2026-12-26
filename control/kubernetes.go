package control

import (
	"encoding/json"
	"fmt"
	"strings"
)

// A goal that was written for Kubernetes first.
//
// `a4s convert` makes goals from Kubernetes objects and the other way round. The two do
// not say the same things: a goal has no place for a label, and an object none for an
// approval. What the goal cannot say is kept here, so that the way back leads to the
// objects it came from and not to something that looks like them.
//
// Nothing here decides anything. No agent, no check of the kernel and no node reads it.
// It is bounded and looked through all the same, because it is written into history with
// the rest of the goal and cannot be taken out of there again.

// KubernetesForm is what a goal keeps of the Kubernetes objects it stands for.
type KubernetesForm struct {
	// Namespace is the one that its objects are in, or go to. a4s has no namespaces: the
	// names of its workloads and volumes are one list, and this keeps the two apart that
	// only differ in it.
	Namespace string `json:"namespace,omitempty"`
	// Objects are the ones the goal was made from, without what a server adds to them.
	// A goal that was written by hand has none.
	Objects []json.RawMessage `json:"objects,omitempty"`
	// Live says that the goal follows an object in a Kubernetes API in front of a4s, and is
	// submitted and taken away with it. Whoever keeps the two together touches no other goal.
	Live bool `json:"live,omitempty"`
}

const (
	maxKubernetesObjects = 64
	// maxKubernetesBytes is what Kubernetes allows for the annotations of one object,
	// which is where a goal goes on its way there. A request to the server holds one MiB.
	maxKubernetesBytes = 256 << 10
)

func (k *KubernetesForm) validate() error {
	if k == nil {
		return nil
	}
	if k.Namespace != "" && !namePattern.MatchString(k.Namespace) {
		return fmt.Errorf("kubernetes namespace %q must be lowercase DNS-style text", k.Namespace)
	}
	if len(k.Objects) > maxKubernetesObjects {
		return fmt.Errorf("kubernetes holds more than %d objects", maxKubernetesObjects)
	}
	size := 0
	for i, raw := range k.Objects {
		if size += len(raw); size > maxKubernetesBytes {
			return fmt.Errorf("the kubernetes objects hold over %d bytes together", maxKubernetesBytes)
		}
		var object map[string]any
		if err := json.Unmarshal(raw, &object); err != nil || object == nil {
			return fmt.Errorf("kubernetes object %d is not a JSON object", i+1)
		}
		kind, _ := object["kind"].(string)
		version, _ := object["apiVersion"].(string)
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		if kind == "" || version == "" || name == "" {
			return fmt.Errorf("kubernetes object %d needs an apiVersion, a kind, and a name", i+1)
		}
		if _, data := object["data"]; kind == "Secret" && data {
			return fmt.Errorf("kubernetes Secret %q holds data, and goals are kept in plain text", name)
		}
		if _, data := object["stringData"]; kind == "Secret" && data {
			return fmt.Errorf("kubernetes Secret %q holds data, and goals are kept in plain text", name)
		}
		if err := plainObject(object); err != nil {
			return fmt.Errorf("kubernetes %s %q %w", kind, name, err)
		}
	}
	return nil
}

// plainObject refuses what validateLaunch refuses in a goal itself, wherever it is. The
// errors never repeat a value.
func plainObject(value any) error {
	switch value := value.(type) {
	case string:
		return plainText(value)
	case []any:
		for _, each := range value {
			if err := plainObject(each); err != nil {
				return err
			}
		}
	case map[string]any:
		name, _ := value["name"].(string)
		if text, _ := value["value"].(string); text != "" && namesCredential(name) {
			return fmt.Errorf("sets %q, which looks like a credential, and goals are kept in plain text", strings.TrimSpace(name))
		}
		for _, key := range sortedNames(value) {
			if err := plainObject(value[key]); err != nil {
				return err
			}
		}
	}
	return nil
}
