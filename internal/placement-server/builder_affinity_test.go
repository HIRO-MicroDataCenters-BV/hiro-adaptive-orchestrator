/*
Copyright 2026 HIRO Adaptive Orchestrator.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package placementserver

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

const gpuMemoryLabel = "example.com/gpu.memory"

func TestFilterMatchingAffinity(t *testing.T) {
	big, small, plain := testNode("big", true), testNode("small", true), testNode("plain", true)
	big.Labels = map[string]string{gpuMemoryLabel: "81559", "pool": "gpu"}
	small.Labels = map[string]string{gpuMemoryLabel: "15360", "pool": "gpu"}
	nodes := []*corev1.Node{big, small, plain}

	selecting := *testAppPod("app-a-1", "big", corev1.PodRunning)
	selecting.Spec.NodeSelector = map[string]string{"pool": "gpu"}
	needsBigGPU := *testAppPod("app-a-1", "big", corev1.PodRunning)
	needsBigGPU.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: gpuMemoryLabel, Operator: corev1.NodeSelectorOpGt, Values: []string{"40000"}},
			},
		}}},
	}}

	cases := []struct {
		name string
		pods []corev1.Pod
		want []string
	}{
		{"no rules keeps every node", []corev1.Pod{*testAppPod("app-a-1", "big", corev1.PodRunning)},
			[]string{"big", "small", "plain"}},
		{"no pods keeps every node", nil, []string{"big", "small", "plain"}},
		{"nodeSelector keeps the matching nodes", []corev1.Pod{selecting}, []string{"big", "small"}},
		{"required nodeAffinity drops a GPU too small", []corev1.Pod{needsBigGPU}, []string{"big"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			names := make([]string, 0, len(nodes))
			for _, n := range filterMatchingAffinity(nodes, tc.pods) {
				names = append(names, n.Name)
			}
			if !slices.Equal(names, tc.want) {
				t.Errorf("kept %v, want %v", names, tc.want)
			}
		})
	}
}
