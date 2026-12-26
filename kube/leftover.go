package kube

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// take reads a field and empties it, which is how it is marked as read.
func take[T any](field *T) T {
	value := *field
	var empty T
	*field = empty
	return value
}

// why says for well-known fields what a4s does instead, or why it does nothing. The key is
// the end of a path. Every other field that is left over is refused as well.
var why = map[string]string{
	"hostNetwork":                   "an app in a4s has a network of its own, and a route or a name leads to it",
	"hostPID":                       "an app in a4s does not see the processes of its node",
	"hostIPC":                       "an app in a4s does not share memory with its node",
	"hostPort":                      "the gateway of the node leads to an app, by a route",
	"hostIP":                        "the gateway of the node leads to an app, by a route",
	"shareProcessNamespace":         "the containers of an app do not see each other's processes",
	"ephemeralContainers":           "nobody gets into a running container",
	"stdin":                         "nobody gets into a running container",
	"tty":                           "nobody gets into a running container",
	"privileged":                    "no workload is privileged; add_capabilities and host_paths can be granted one by one",
	"runtimeClassName":              "every container is run by runc",
	"hostAliases":                   "/etc/hosts is written by the node",
	"readinessGates":                "readiness is measured, and nobody else can set it",
	"schedulingGates":               "an app is placed when its goal is accepted",
	"resourceClaims":                "devices cannot be given to a container",
	"volumeDevices":                 "a volume is a directory and no device",
	"volumeName":                    "the data would have to come from that volume, and a volume of a4s begins empty",
	"dataSource":                    "the data would have to come from there, and a volume of a4s begins empty",
	"dataSourceRef":                 "the data would have to come from there, and a volume of a4s begins empty",
	"seLinuxOptions":                "a4s sets no SELinux labels",
	"windowsOptions":                "a4s runs Linux containers",
	"sysctls":                       "kernel settings belong to the node",
	"postStart":                     "a4s runs no commands in a container",
	"subPathExpr":                   "a4s does not put variables into paths",
	"finalizers":                    "somebody else has a part in deleting it",
	"deletionTimestamp":             "it is being deleted",
	"ownerReferences":               "something else makes this object and would bring it back; convert that instead",
	"podFailurePolicy":              "every run that fails counts the same",
	"successPolicy":                 "a run is over when its container has ended well",
	"grpc":                          "a4s asks by http or tcp",
	"httpHeaders":                   "a4s asks without headers of its own",
	"externalIPs":                   "a route leads to an app from outside",
	"loadBalancerIP":                "a route leads to an app from outside",
	"healthCheckNodePort":           "a route leads to an app from outside",
	"defaultBackend":                "a route names its host",
	"terminationGracePeriodSeconds": "a container has the time that its workload has",
}

// leftovers refuses every field that nobody has read. The value is a copy of the object,
// emptied by whoever converted a part of it.
func leftovers(value any, path string, on subject) {
	walkLeft(reflect.ValueOf(value), path, func(path string) {
		last := path[strings.LastIndex(path, ".")+1:]
		if at := strings.IndexByte(last, '['); at >= 0 {
			last = last[:at]
		}
		if reason := why[last]; reason != "" {
			on.refuse(path, "%s", reason)
			return
		}
		on.refuse(path, "a4s has nothing that does this")
	})
}

func walkLeft(value reflect.Value, path string, found func(string)) {
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() {
			return
		}
		if value.Elem().Kind() == reflect.Struct && !isLeaf(value.Elem()) {
			walkLeft(value.Elem(), path, found)
			return
		}
		// A pointer to a plain value is there to tell "false" from nothing.
		found(path)
	case reflect.Struct:
		if isLeaf(value) {
			if !value.IsZero() {
				found(path)
			}
			return
		}
		for i := range value.NumField() {
			field := value.Type().Field(i)
			if !field.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			switch {
			case name == "-":
				continue
			case name == "" && field.Anonymous:
				walkLeft(value.Field(i), path, found)
			default:
				walkLeft(value.Field(i), joinPath(path, name), found)
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range value.Len() {
			before := 0
			walkLeft(value.Index(i), fmt.Sprintf("%s[%d]", path, i), func(path string) { before++; found(path) })
			if before == 0 && value.Index(i).Kind() != reflect.Struct {
				// An empty string in a list is still an entry of it.
				found(fmt.Sprintf("%s[%d]", path, i))
			}
		}
	case reflect.Map:
		keys := make([]string, 0, value.Len())
		for _, key := range value.MapKeys() {
			keys = append(keys, fmt.Sprint(key.Interface()))
		}
		slices.Sort(keys)
		for _, key := range keys {
			found(fmt.Sprintf("%s[%s]", path, key))
		}
	case reflect.Interface:
		if !value.IsNil() {
			found(path)
		}
	default:
		if !value.IsZero() {
			found(path)
		}
	}
}

// isLeaf reports whether a struct is one value to whoever writes a manifest.
func isLeaf(value reflect.Value) bool {
	switch value.Interface().(type) {
	case resource.Quantity, metav1.Time, metav1.MicroTime, intstr.IntOrString:
		return true
	}
	return false
}

func joinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func sortedKeys[V any](values map[string]V) []string { return slices.Sorted(maps.Keys(values)) }
