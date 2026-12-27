package kube

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/arcbjorn/a4s/control"
)

func TestGPUsInBothDirections(t *testing.T) {
	limits := func(more string) string {
		return "resources: {requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 500m, memory: 128Mi" + more + "}}"
	}
	workload, goal, _ := oneGoal(t, deploymentYAML(limits(`, nvidia.com/gpu: 2`), ""), Options{})
	if got := workload.Containers[0].GPU; got == nil || *got != (control.GPURequest{Count: 2, Kind: "nvidia.com/gpu"}) {
		t.Fatalf("the goal asks for %+v", got)
	}
	back, findings := ToObjects([]control.Goal{goal}, nil, Options{})
	fine(t, findings)
	if got := podOf(back[0].typed).Containers[0].Resources.Limits[corev1.ResourceName("nvidia.com/gpu")]; got.Value() != 2 {
		t.Errorf("the manifest asks for %s", got.String())
	}

	if workload, _, _ := oneGoal(t, deploymentYAML(limits(`, nvidia.com/gpu: 0`), ""), Options{}); workload.Containers[0].GPU != nil {
		t.Error("none is a request for some")
	}
	if _, findings := goalsFrom(t, deploymentYAML(limits(`, nvidia.com/gpu: 1, amd.com/gpu: 1`), ""), Options{}); !says(findings, Refused, "GPUs of one kind") {
		t.Errorf("two kinds: %v", findings)
	}
	goal.Workload.Containers[0].GPU = &control.GPURequest{Count: 1, MemoryMB: 8000, Shared: true}
	if _, findings = ToObjects([]control.Goal{goal}, nil, Options{}); !says(findings, Refused, "whose it is") || !says(findings, Changed, "one container alone") {
		t.Errorf("a share of any: %v", findings)
	}
}
