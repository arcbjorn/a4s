package kube

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/arcbjorn/a4s/control"
)

// environment is what a container finds in its environment, put together in the way that
// kubelet does: first the whole ConfigMaps and Secrets in their order, then the single
// variables, each of them in place of one that has its name already.
type environment struct {
	order  []string
	values map[string]control.ContainerEnv
	// services is what Kubernetes tells every pod about the Services around it.
	services map[string]string
}

func (e *environment) set(variable control.ContainerEnv) {
	if _, there := e.values[variable.Name]; !there {
		e.order = append(e.order, variable.Name)
	}
	e.values[variable.Name] = variable
}

func (e *environment) list() []control.ContainerEnv {
	var list []control.ContainerEnv
	for _, name := range e.order {
		list = append(list, e.values[name])
	}
	return list
}

// serviceVariable is what Kubernetes sets for every Service of a namespace.
var serviceVariable = regexp.MustCompile(`\$\([A-Z0-9_]+_(SERVICE_HOST|SERVICE_PORT[A-Z0-9_]*|PORT[A-Z0-9_]*)\)`)

// expand puts the variables into a text that a4s hands over as it is.
func (e *environment) expand(a *app, path, text string) string {
	expanded := expand(text, func(name string) (string, bool) {
		variable, known := e.values[name]
		if known && (variable.Secret != nil || variable.From != "" && variable.From != control.EnvFromNothing) {
			a.on.refuse(path, "$(%s) is a secret or not known before the copy exists, and would have to be written into the goal; let the program read the variable, or run it with a shell", name)
			return "$(" + name + ")", true
		}
		if value, told := e.services[name]; told && !known {
			return value, true
		}
		return variable.Value, known
	})
	// Kubernetes leaves a name that nobody knows as it is, and so does this for a cluster.
	if e.services == nil && serviceVariable.MatchString(expanded) {
		a.on.refuse(path, "a4s sets no variables for services; use the name of the app")
	}
	return expanded
}

func (e *environment) expandAll(a *app, path string, texts []string) []string {
	var expanded []string
	for index, text := range texts {
		expanded = append(expanded, e.expand(a, fmt.Sprintf("%s[%d]", path, index), text))
	}
	return expanded
}

func (i *importer) environment(a *app, path string, from []corev1.EnvFromSource, single []corev1.EnvVar, resources corev1.ResourceRequirements) *environment {
	env := &environment{values: make(map[string]control.ContainerEnv)}
	if i.options.Cluster != nil {
		env.services = i.serviceVariables(a.namespace()) // never nil
	}
	for index, source := range from {
		where := fmt.Sprintf("%s.envFrom[%d]", path, index)
		if (source.ConfigMapRef == nil) == (source.SecretRef == nil) {
			a.on.refuse(where, "it has to name one ConfigMap or one Secret")
			continue
		}
		switch {
		case source.ConfigMapRef != nil:
			data, found := i.configMap(a, where, source.ConfigMapRef.Name, source.ConfigMapRef.Optional)
			if !found {
				continue
			}
			for _, key := range sortedKeys(data) {
				env.set(control.ContainerEnv{Name: source.Prefix + key, Value: data[key]})
			}
		case source.SecretRef != nil:
			name := source.SecretRef.Name
			keys, known := i.secretKeys(a, name)
			if !known {
				a.on.refuse(where, "the entries of Secret %s are not known, and each becomes a variable of its own; give the Secret as well "+
					"(its values are not read), or one without data and with the annotation %s: KEY,KEY", name, KeysAnnotation)
				continue
			}
			for _, key := range keys {
				env.set(i.secretVariable(a, source.Prefix+key, name, key))
			}
		}
	}
	for index, variable := range single {
		where := fmt.Sprintf("%s.env[%d]", path, index)
		if variable.ValueFrom == nil {
			env.set(control.ContainerEnv{Name: variable.Name, Value: env.expand(a, where+".value", variable.Value)})
			continue
		}
		switch from := variable.ValueFrom; {
		case from.SecretKeyRef != nil:
			ref := from.SecretKeyRef
			if keys, known := i.secretKeys(a, ref.Name); known && !slices.Contains(keys, ref.Key) {
				a.on.refuse(where+".valueFrom.secretKeyRef", "Secret %s has no entry %q", ref.Name, ref.Key)
			}
			if ref.Optional != nil && *ref.Optional {
				a.on.change(where+".valueFrom.secretKeyRef.optional", "a container does not start without its secrets")
			}
			env.set(i.secretVariable(a, variable.Name, ref.Name, ref.Key))
		case from.ConfigMapKeyRef != nil:
			ref := from.ConfigMapKeyRef
			data, found := i.configMap(a, where+".valueFrom.configMapKeyRef", ref.Name, ref.Optional)
			if !found {
				continue
			}
			value, there := data[ref.Key]
			if !there {
				if ref.Optional == nil || !*ref.Optional {
					a.on.refuse(where+".valueFrom.configMapKeyRef", "ConfigMap %s has no entry %q", ref.Name, ref.Key)
				}
				continue
			}
			env.set(control.ContainerEnv{Name: variable.Name, Value: value})
		case from.FieldRef != nil:
			if told, known := a.itself(variable.Name, from.FieldRef.FieldPath); known {
				env.set(told)
				continue
			}
			a.on.refuse(where+".valueFrom.fieldRef", "a container is told its name, its namespace, its labels, its address and its node, and not %s", from.FieldRef.FieldPath)
		case from.ResourceFieldRef != nil:
			value, known := resourceValue(resources, from.ResourceFieldRef)
			if !known {
				a.on.refuse(where+".valueFrom.resourceFieldRef", "the container does not say how much it has of %s; write the value", from.ResourceFieldRef.Resource)
				continue
			}
			env.set(control.ContainerEnv{Name: variable.Name, Value: value})
		default:
			a.on.refuse(where+".valueFrom", "write the value")
		}
	}
	// What is empty is a variable in Kubernetes, and a goal has to say that it is meant.
	for _, name := range slices.Clone(env.order) {
		if variable := env.values[name]; variable.Secret == nil && variable.Value == "" && variable.From == "" {
			env.set(control.ContainerEnv{Name: name, From: control.EnvFromNothing})
		}
	}
	return env
}

// serviceVariables are the ones for the Services of a namespace, with names in the place of
// addresses. Only a manifest that refers to one gets it.
func (i *importer) serviceVariables(namespace string) map[string]string {
	told := make(map[string]string)
	for _, object := range i.all("Service") {
		if object.Namespace != namespace {
			continue
		}
		name := strings.ToUpper(strings.ReplaceAll(object.Name, "-", "_"))
		told[name+"_SERVICE_HOST"] = clusterName(object.Name, namespace)
		for index, port := range object.typed.(*corev1.Service).Spec.Ports {
			number := strconv.Itoa(int(port.Port))
			if index == 0 {
				told[name+"_SERVICE_PORT"] = number
			}
			if port.Name != "" {
				told[name+"_SERVICE_PORT_"+strings.ToUpper(strings.ReplaceAll(port.Name, "-", "_"))] = number
			}
		}
	}
	return told
}

// itself is what a container can be told about its own pod.
func (a *app) itself(name, field string) (control.ContainerEnv, bool) {
	if a.bare {
		if field == "metadata.name" {
			return control.ContainerEnv{Name: name, Value: a.object.Name}, true
		}
		if told, is := a.about(name, field); is {
			return told, true
		}
	}
	switch field {
	case "metadata.name":
		return control.ContainerEnv{Name: name, From: control.EnvFromCopy}, true
	case "status.podIP", "status.podIPs":
		return control.ContainerEnv{Name: name, From: control.EnvFromAddress}, true
	case "spec.nodeName":
		return control.ContainerEnv{Name: name, From: control.EnvFromNode}, true
	case "metadata.namespace":
		return control.ContainerEnv{Name: name, Value: a.namespace()}, true
	case "spec.serviceAccountName":
		return control.ContainerEnv{Name: name, Value: "default"}, true
	}
	if key, is := strings.CutPrefix(field, "metadata.labels['"); is {
		value, there := a.labels[strings.TrimSuffix(key, "']")]
		return control.ContainerEnv{Name: name, Value: value}, there
	}
	return control.ContainerEnv{}, false
}

// resourceValue is what a container may use, in the unit that it asks for.
func resourceValue(resources corev1.ResourceRequirements, ref *corev1.ResourceFieldSelector) (string, bool) {
	kind, name, _ := strings.Cut(ref.Resource, ".")
	list := resources.Limits
	if kind == "requests" {
		list = resources.Requests
	}
	quantity, known := list[corev1.ResourceName(name)]
	if !known {
		return "", false
	}
	unit := ref.Divisor
	if unit.IsZero() {
		unit = resource.MustParse("1")
	}
	have, each := quantity.MilliValue(), unit.MilliValue()
	return strconv.FormatInt((have+each-1)/each, 10), true
}

func (i *importer) secretVariable(a *app, name, secret, key string) control.ContainerEnv {
	i.secret(a, secret)
	return control.ContainerEnv{Name: name, Secret: &control.SecretKey{Name: secret, Key: key}}
}

// secret makes sure that a workload names a secret that one of its containers uses.
func (i *importer) secret(a *app, name string) {
	w := a.workload()
	if slices.ContainsFunc(w.Secrets, func(ref control.SecretRef) bool { return ref.Name == name }) {
		return
	}
	version := i.options.Secrets[a.namespace()+"/"+name]
	if version == "" {
		version = i.options.Secrets[name]
	}
	if goal, there := i.options.known[a.object.scope()]; there && version == "" {
		for _, ref := range goal.Workload.Secrets {
			if ref.Name == name {
				version = ref.Version
			}
		}
	}
	if version == "" && i.options.Cluster != nil {
		version = PendingVersion
	}
	if version == "" {
		a.on.refuse("", "it uses Secret %s, and a goal names the version of a secret: seal it with a4s, and give what that prints (--secret %s=VERSION)", name, name)
	}
	w.Secrets = append(w.Secrets, control.SecretRef{Name: name, Version: version, Format: control.SecretMap})
}

// secretKeys returns the entries of a Secret, if it was given.
func (i *importer) secretKeys(a *app, name string) ([]string, bool) {
	object := i.find("Secret", a.namespace(), name)
	if object == nil {
		return nil, false
	}
	i.uses(a, object)
	return object.secretKeys, true
}

// configMap returns what a ConfigMap holds.
func (i *importer) configMap(a *app, path, name string, optional *bool) (map[string]string, bool) {
	object := i.find("ConfigMap", a.namespace(), name)
	if object == nil {
		if optional == nil || !*optional {
			a.waiting = true
			a.on.refuse(path, "ConfigMap %s is not among the objects", name)
		} else {
			a.on.change(path, "ConfigMap %s is not among the objects, so it is left out", name)
		}
		return nil, false
	}
	i.uses(a, object)
	config := object.typed.(*corev1.ConfigMap).DeepCopy()
	i.metadata(&config.ObjectMeta)
	take(&config.TypeMeta)
	take(&config.Immutable)
	data := take(&config.Data)
	if len(config.BinaryData) > 0 {
		i.report.on(object.String()).refuse("binaryData", "a config of a4s is text; put this into the image")
		take(&config.BinaryData)
	}
	leftovers(config, "", i.report.on(object.String()))
	return data, true
}

// address is how an app is called by others.
func (a *app) address() string {
	name := control.ServiceName(a.goal.Workload.Name)
	if port, found := firstPort(a.goal.Workload); found {
		return fmt.Sprintf("%s:%d", name, port)
	}
	return name
}

func firstPort(w control.WorkloadSpec) (int, bool) {
	if len(w.Containers) == 0 {
		return w.Port, w.Port != 0
	}
	return w.Containers[0].PortOf("")
}
