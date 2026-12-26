package kube

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/arcbjorn/a4s/control"
)

// Apps call each other by name, and the names are other ones: Service "store" of namespace
// "shop" is shop-store.a4s.internal in a4s, and there is no port in between that would turn 80
// into 8080. So names in variables, arguments and configs are translated along.
//
// That is only done where a host stands for sure: after "//" or "@", with a port that the
// Service has, or with its namespace. A word that merely looks like the name of a Service is
// reported and left alone.

// calledAs is how one app is reached under Kubernetes.
type calledAs struct {
	service, namespace string
	// ports leads from the port of the container to the one of the Service.
	ports map[int]int
}

// word is a run of characters that a host name is made of, with a port after it if there is
// one. An underscore belongs to it, so that "my_store" is not taken for "store".
var word = regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_.-]*(:[0-9]{1,5}\b)?`)

// eachHost offers every word of a text to a function, which returns what is to stand there.
func eachHost(text string, translate func(host, port, before string) (string, bool)) string {
	var out strings.Builder
	at := 0
	for _, found := range word.FindAllStringIndex(text, -1) {
		host, port, _ := strings.Cut(text[found[0]:found[1]], ":")
		// A dot at the end closes a sentence, or a name that is complete.
		bare := strings.TrimRight(host, ".-")
		if bare != host && port != "" {
			continue
		}
		replacement, changed := translate(bare, port, text[:found[0]])
		if !changed {
			continue
		}
		out.WriteString(text[at:found[0]])
		out.WriteString(replacement)
		out.WriteString(host[len(bare):])
		at = found[1]
	}
	out.WriteString(text[at:])
	return out.String()
}

// serviceAt finds the Service that a host name means for the pods of a namespace, and whether it
// was named together with its namespace.
func (i *importer) serviceAt(host, namespace string) (service *Object, whole bool) {
	parts := strings.Split(strings.TrimSuffix(strings.TrimSuffix(host, ".cluster.local"), ".svc"), ".")
	switch len(parts) {
	case 1:
		if strings.Contains(host, ".") {
			return nil, false
		}
		return i.find("Service", namespace, parts[0]), false
	case 2:
		return i.find("Service", parts[1], parts[0]), true
	}
	return nil, false
}

// implied is the port that a URL has when it names none.
func implied(before string) int {
	switch {
	case strings.HasSuffix(before, "https://"), strings.HasSuffix(before, "wss://"):
		return 443
	case strings.HasSuffix(before, "http://"), strings.HasSuffix(before, "ws://"):
		return 80
	}
	return 0
}

// translateNames replaces the names of Services in everything that an app is given as text.
func (i *importer) translateNames(a *app) {
	translate := func(where, text string) string {
		return eachHost(text, func(host, port, before string) (string, bool) {
			object, whole := i.serviceAt(host, a.namespace())
			if object == nil {
				return "", false
			}
			target := i.behind(object)
			if target == nil {
				return "", false
			}
			number, _ := strconv.Atoi(port)
			if number == 0 {
				number = implied(before)
			}
			inside, known := 0, false
			for _, each := range object.typed.(*corev1.Service).Spec.Ports {
				if int(each.Port) == number {
					if to, found := target.targetPort(each); found {
						inside, known = int(to), true
					}
				}
			}
			sure := strings.HasSuffix(before, "//") || strings.HasSuffix(before, "@") || port != "" && known ||
				whole && (strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local"))
			alone := before == "" && len(text) == len(host)
			if !sure && !(whole && alone) {
				if alone {
					a.on.change(where, "if %q means the Service, it is %s in a4s", host, target.address())
				}
				return "", false
			}
			name := control.ServiceName(target.goal.Workload.Name)
			switch {
			case known && (port != "" || inside != number):
				name += ":" + strconv.Itoa(inside)
			case port != "":
				name += ":" + port
				a.on.change(where, "Service %s has no port %s", object.Name, port)
			}
			a.on.change(where, "Service %s is called %s in a4s, and that was put in its place", object.Name, name)
			return name, true
		})
	}
	eachText(a.workload(), translate)
}

// eachText hands over every text of a workload in the long form that a program reads.
func eachText(w *control.WorkloadSpec, change func(where, text string) string) {
	container := func(c *control.WorkloadContainer) {
		for index := range c.Env {
			if c.Env[index].Secret == nil && c.Env[index].From == "" {
				c.Env[index].Value = change(fmt.Sprintf("env %s of %s", c.Env[index].Name, c.Name), c.Env[index].Value)
			}
		}
		for index := range c.Command {
			c.Command[index] = change("command of "+c.Name, c.Command[index])
		}
		for index := range c.Args {
			c.Args[index] = change("arguments of "+c.Name, c.Args[index])
		}
	}
	for index := range w.Init {
		container(&w.Init[index].WorkloadContainer)
	}
	for index := range w.Containers {
		container(&w.Containers[index])
	}
	for index := range w.Configs {
		w.Configs[index].Content = change("config "+w.Configs[index].Name, w.Configs[index].Content)
	}
}

// names returns how the apps are called in Kubernetes that were made from these objects.
func (i *importer) names() map[string]calledAs {
	called := make(map[string]calledAs)
	for _, a := range i.apps {
		for _, source := range a.sources {
			service, is := source.typed.(*corev1.Service)
			if !is {
				continue
			}
			if _, there := called[a.goal.Workload.Name]; there {
				continue
			}
			one := calledAs{service: source.Name, namespace: source.Namespace, ports: make(map[int]int)}
			for _, port := range slices.Backward(service.Spec.Ports) {
				if to, known := a.targetPort(port); known {
					one.ports[int(to)] = int(port.Port)
				}
			}
			called[a.goal.Workload.Name] = one
		}
	}
	return called
}

// translateNames is the way back: the names of a4s become those of Services.
func (e *exporter) translateNames(on subject, goal *control.Goal) {
	suffix := "." + control.ServiceDomain
	eachText(&goal.Workload, func(where, text string) string {
		return eachHost(text, func(host, port, before string) (string, bool) {
			workload, is := strings.CutSuffix(host, suffix)
			if !is {
				return "", false
			}
			other, known := e.byWorkload[workload]
			if !known {
				on.change(where, "it names %s, which is not converted here and has another name in Kubernetes", host)
				return "", false
			}
			called, named := e.called[workload]
			if !named {
				called = calledAs{service: workload, namespace: e.namespace(other)}
			}
			name := called.service
			if called.namespace != "" {
				name += "." + called.namespace + ".svc"
			}
			if number, err := strconv.Atoi(port); err == nil {
				if outside, moved := called.ports[number]; moved {
					number = outside
				}
				name += ":" + strconv.Itoa(number)
			}
			return name, true
		})
	})
}
