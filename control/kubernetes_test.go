package control

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestKubernetesFormIsBounded(t *testing.T) {
	object := func(text string) KubernetesForm {
		return KubernetesForm{Objects: []json.RawMessage{json.RawMessage(text)}}
	}
	many := KubernetesForm{}
	for i := range maxKubernetesObjects + 1 {
		many.Objects = append(many.Objects, json.RawMessage(fmt.Sprintf(`{"apiVersion":"v1","kind":"Service","metadata":{"name":"s%d"}}`, i)))
	}
	for name, test := range map[string]struct {
		form KubernetesForm
		want string
	}{
		"namespace alone":     {KubernetesForm{Namespace: "shop"}, ""},
		"an object":           {object(`{"apiVersion":"v1","kind":"Service","metadata":{"name":"web"}}`), ""},
		"a secret's name":     {object(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"web"}}`), ""},
		"a variable":          {object(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web"},"spec":[{"name":"MODE","value":"live"}]}`), ""},
		"what it follows":     {KubernetesForm{Namespace: "shop", Object: "Deployment/web", Live: true}, ""},
		"follows nothing":     {KubernetesForm{Object: "web"}, "must be a kind and a name"},
		"bad namespace":       {KubernetesForm{Namespace: "Shop/x"}, "namespace"},
		"no object":           {object(`[1]`), "not a JSON object"},
		"null":                {object(`null`), "not a JSON object"},
		"no kind":             {object(`{"apiVersion":"v1","metadata":{"name":"web"}}`), "needs an apiVersion"},
		"no name":             {object(`{"apiVersion":"v1","kind":"Service","metadata":{}}`), "needs an apiVersion"},
		"values of a secret":  {object(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"web"},"data":{"a":"Yg=="}}`), "holds data"},
		"text of a secret":    {object(`{"apiVersion":"v1","kind":"Secret","metadata":{"name":"web"},"stringData":{"a":"b"}}`), "holds data"},
		"password in a url":   {object(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"web"},"data":{"a":["postgres://u:p@db/x"]}}`), "URL with a password"},
		"credential variable": {object(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web"},"spec":{"env":[{"name":"API_TOKEN","value":"abc"}]}}`), "looks like a credential"},
		"too large":           {object(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"` + strings.Repeat("x", maxKubernetesBytes) + `"}}`), "over"},
		"too many":            {many, "more than"},
	} {
		t.Run(name, func(t *testing.T) {
			scenario := kubernetesScenario()
			scenario.Goal.Kubernetes = &test.form
			err := scenario.NormalizeAndValidate()
			switch {
			case test.want == "" && err != nil:
				t.Errorf("it was refused: %v", err)
			case test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)):
				t.Errorf("the error is %v and does not say %q", err, test.want)
			case err != nil && strings.Contains(err.Error(), "abc"):
				t.Error("the error repeats a value")
			}
		})
	}
}

func kubernetesScenario() Scenario {
	return Scenario{
		Goal: Goal{APIVersion: APIVersion, ID: "web", Objective: "Serve.", Workload: WorkloadSpec{
			Name: "web", Image: "example.com/web@sha256:" + strings.Repeat("0", 64), Replicas: 1, Port: 80, Resources: Resources{CPUMillis: 1, MemoryMB: 1},
		}},
		World: World{Nodes: map[string]*Node{"main": {ID: "main", Capacity: Resources{CPUMillis: 1, MemoryMB: 1}}}},
	}
}

// Where a goal comes from is no part of what runs, so keeping it replaces no copy. A goal
// without it is written as it always was, or every history from before would be another one.
func TestKubernetesFormChangesNoCopy(t *testing.T) {
	goal := kubernetesScenario().Goal
	before, err := json.Marshal(goal)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(before), "kubernetes") {
		t.Errorf("a goal that has nothing to do with it mentions it: %s", before)
	}
	kept := goal.Clone()
	kept.Kubernetes = &KubernetesForm{Namespace: "shop", Objects: []json.RawMessage{json.RawMessage(`{ "kind": "A<b>&", "n": 10000000000000001 }`)}}
	if kept.Workload.Digest() != goal.Workload.Digest() || kept.Workload.Fingerprint() != goal.Workload.Fingerprint() {
		t.Error("the copies would be replaced")
	}
	// It goes through history like the rest of the goal.
	if again := kept.Clone(); !again.Equal(kept) || !again.Clone().Equal(again) {
		t.Error("it is another one after it was stored")
	}
	if kept.Succeeds(&goal).Generation != 2 && goal.Generation != 0 {
		t.Error("the change is no new version of the goal")
	}
}
