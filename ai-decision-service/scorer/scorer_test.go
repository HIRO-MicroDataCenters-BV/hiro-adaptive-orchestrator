package scorer

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// near compares floats with a small tolerance, since float math isn't exact.
func near(a, b float64) bool { return math.Abs(a-b) < 0.001 }

// node builds a candidate with cpu/memory allocatable and requested, and the app's pod count.
func node(name, zone string, cpuAlloc, cpuReq, memAlloc, memReq int64, appPods int, candidate bool) placement.NodeStat {
	var labels map[string]string
	if zone != "" {
		labels = map[string]string{DefaultZoneLabel: zone}
	} else {
		labels = nil
	}
	return placement.NodeStat{
		Name:   name,
		Labels: labels,
		Resources: map[string]placement.NodeResource{
			"cpu": {
				Allocatable: cpuAlloc,
				Requested:   &cpuReq,
			},
			"memory": {
				Allocatable: memAlloc,
				Requested:   &memReq,
			},
		},
		AppPods:   &appPods,
		Candidate: candidate,
	}
}

// withUsed sets the node's live cpu and memory usage.
func withUsed(n placement.NodeStat, cpuUsed, memUsed int64) placement.NodeStat {
	cpu, mem := n.Resources["cpu"], n.Resources["memory"]
	cpu.UsedNow, mem.UsedNow = &cpuUsed, &memUsed
	n.Resources["cpu"], n.Resources["memory"] = cpu, mem
	return n
}

// withRecentAverage sets the node's recent average cpu usage.
func withRecentAverage(n placement.NodeStat, cpuAverage int64) placement.NodeStat {
	cpu := n.Resources["cpu"]
	cpu.UsedRecentAverage = &cpuAverage
	n.Resources["cpu"] = cpu
	return n
}

// withOneGPU adds one GPU to the node; a nil requested means unknown.
func withOneGPU(n placement.NodeStat, requested *int64) placement.NodeStat {
	n.Resources[gpu] = placement.NodeResource{Allocatable: 1, Requested: requested}
	return n
}

// podAsking is a pod with one container that requests these resources.
func podAsking(requests corev1.ResourceList) *corev1.Pod {
	pod := &corev1.Pod{}
	pod.Spec.Containers = []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: requests}}}
	return pod
}

const gpu = "example.com/gpu" // any extended resource; the scorer names none

func TestFits(t *testing.T) {
	none, one := int64(0), int64(1)
	cases := []struct {
		name string
		node placement.NodeStat
		pod  map[string]int64
		want bool
	}{
		{name: "a pod without GPUs fits a node without GPUs",
			node: node("a", "", 1000, 0, 1000, 0, 0, true), pod: map[string]int64{"cpu": 100}, want: true},
		{name: "a GPU pod doesn't fit a node without GPUs",
			node: node("a", "", 1000, 0, 1000, 0, 0, true), pod: map[string]int64{"cpu": 100, gpu: 1}},
		{name: "a GPU pod fits a free GPU",
			node: withOneGPU(node("a", "", 1000, 0, 1000, 0, 0, true), &none), pod: map[string]int64{gpu: 1},
			want: true},
		{name: "a GPU pod doesn't fit a taken GPU",
			node: withOneGPU(node("a", "", 1000, 0, 1000, 0, 0, true), &one), pod: map[string]int64{gpu: 1}},
		{name: "an unknown requested can't be judged, so it fits",
			node: withOneGPU(node("a", "", 1000, 0, 1000, 0, 0, true), nil), pod: map[string]int64{gpu: 1},
			want: true},
		{name: "a zero request is ignored",
			node: node("a", "", 1000, 0, 1000, 0, 0, true), pod: map[string]int64{gpu: 0}, want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Fits(c.node, c.pod); got != c.want {
				t.Errorf("Fits() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestPodRequestsCountsEveryResource(t *testing.T) {
	pod := podAsking(corev1.ResourceList{"cpu": resource.MustParse("500m"), gpu: resource.MustParse("2")})
	pod.Spec.Containers = append(pod.Spec.Containers, pod.Spec.Containers[0])
	got := PodRequests(pod)
	if got["cpu"] != 1000 || got[gpu] != 4 {
		t.Errorf("PodRequests() = %v, want cpu 1000 and %s 4", got, gpu)
	}
}

func TestFormulas(t *testing.T) {
	// Test cases for the formula function can be added here.
	cfg := DefaultConfig()
	util1 := map[string]float64{"cpu": 0.5, "memory": 0.7}
	cases := []struct {
		name string
		got  float64
		want float64
	}{
		{name: "packed average", got: packedScore(util1), want: 60},
		{name: "balanced", got: balancedScore(util1, cfg), want: 26},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !near(c.got, c.want) {
				t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
			}
		})
	}
}

func TestAllowed(t *testing.T) {
	cfg := DefaultConfig() // PackedMaxUtil 0.85
	cases := []struct {
		name     string
		util     map[string]float64
		strategy string
		want     bool
	}{
		{name: "exactly full fits", util: map[string]float64{"cpu": 1.0, "memory": 0.5}, strategy: "Balanced", want: true},
		{name: "balanced does not fit", util: map[string]float64{"cpu": 1.2, "memory": 0.5}, strategy: "Balanced"},
		{name: "spread does not fit", util: map[string]float64{"cpu": 0.5, "memory": 1.1}, strategy: "Spread"},
		{name: "over the packed limit is fine for balanced",
			util: map[string]float64{"cpu": 0.9, "memory": 0.5}, strategy: "Balanced", want: true},
		{name: "packed at the limit", util: map[string]float64{"cpu": 0.85, "memory": 0.5}, strategy: "Packed", want: true},
		{name: "packed above the limit", util: map[string]float64{"cpu": 0.9, "memory": 0.5}, strategy: "Packed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Allowed(c.util, c.strategy, cfg); got != c.want {
				t.Errorf("Allowed(%v, %s) = %v, want %v", c.util, c.strategy, got, c.want)
			}
		})
	}
}

func TestUtilization(t *testing.T) {
	resources := []string{"cpu", "memory"}
	pod := map[string]int64{"cpu": 100, "memory": 0}
	cases := []struct {
		name    string
		node    placement.NodeStat
		wantCPU float64
	}{
		{name: "used above requested counts the usage",
			node: withUsed(node("a", "", 1000, 100, 1000, 100, 0, true), 900, 100), wantCPU: 1.0},
		{name: "used below requested keeps the reservation",
			node: withUsed(node("b", "", 1000, 400, 1000, 100, 0, true), 50, 300), wantCPU: 0.5},
		{name: "used unknown falls back to requested",
			node: node("c", "", 1000, 400, 1000, 100, 0, true), wantCPU: 0.5},
		{name: "a recent average counts instead of a spike now",
			node: withRecentAverage(withUsed(node("d", "", 1000, 100, 1000, 100, 0, true), 900, 100), 200), wantCPU: 0.3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			util, ok := Utilization(c.node, pod, resources)
			if !ok {
				t.Fatal("ok = false, want true")
			}
			if !near(util["cpu"], c.wantCPU) {
				t.Errorf("cpu util = %v, want %v", util["cpu"], c.wantCPU)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name    string
		change  func(c *Config) // breaks one field
		wantErr bool
	}{
		{"default is valid", func(c *Config) {}, false},
		{"packed limit 0", func(c *Config) { c.PackedMaxUtil = 0 }, true},
		{"packed limit above 1", func(c *Config) { c.PackedMaxUtil = 1.5 }, true},
		{"negative penalty", func(c *Config) { c.ImbalancePenalty = -1 }, true},
		{"all spread weights 0", func(c *Config) {
			c.SpreadZoneWeight, c.SpreadNodeWeight, c.SpreadBalancedWeight = 0, 0, 0
		}, true},
		{"empty zone label", func(c *Config) { c.ZoneLabel = "" }, true},
		{"unknown score above 100", func(c *Config) { c.UnknownScore = 150 }, true},
		{"no unit size labels", func(c *Config) { c.UnitSizeLabels = nil }, false},
		{"unit size label without a label", func(c *Config) { c.UnitSizeLabels = []string{gpu} }, true},
		{"unit size label without a resource", func(c *Config) { c.UnitSizeLabels = []string{"=" + gpu} }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := DefaultConfig()
			tc.change(&c)
			err := c.Validate()
			if (err != nil) != tc.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestScore(t *testing.T) {
	profile := func(strategy string) *placement.AOProfileContext {
		return &placement.AOProfileContext{Strategy: strategy}
	}
	cpuOnlyProfile := profile("Balanced")
	cpuOnlyProfile.Awareness.CPU = true
	// n1 is 20% full, n2 is 60% full (cpu and memory); the pod requests nothing.
	lowHighNodeStats := []placement.NodeStat{
		node("n1", "", 1000, 200, 1000, 200, 0, true),
		node("n2", "", 1000, 600, 1000, 600, 0, true),
	}
	// The Spread example: zone A has 2 app pods, zone B has 1.
	zonesNodeStats := []placement.NodeStat{
		node("n1", "A", 1000, 0, 1000, 0, 2, true),
		node("n2", "A", 1000, 0, 1000, 0, 0, true),
		node("n3", "B", 1000, 0, 1000, 0, 1, true),
	}
	unknownNodeStats := node("n1", "", 1000, 0, 1000, 0, 0, true)
	unknownNodeStats.Resources["cpu"] = placement.NodeResource{Allocatable: 1000} // Requested nil
	podFitNodeStats := []placement.NodeStat{
		node("n1", "", 1000, 800, 1000, 500, 0, true),
		node("n2", "", 1000, 0, 1000, 500, 0, true),
	}
	podFitPod := corev1.Pod{}
	podFitPod.Spec.Containers = []corev1.Container{
		{
			Name:  "c1",
			Image: "nginx",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"cpu": resource.MustParse("500m")},
			},
		},
	}

	// CPU-only: equal CPU, very different memory; memory is ignored, so both score the same.
	cpuOnlyNodeStats := []placement.NodeStat{
		node("n1", "", 1000, 200, 1000, 900, 0, true),
		node("n2", "", 1000, 200, 1000, 100, 0, true),
	}

	candidateNodeStats := []placement.NodeStat{
		node("n1", "", 1000, 600, 1000, 600, 0, false),
		node("n2", "", 1000, 200, 1000, 100, 0, true),
	}

	// A GPU pod: n1 has no GPU, n2 has one free GPU; both are 20% full on cpu and memory.
	freeGPU := int64(0)
	gpuNodeStats := []placement.NodeStat{
		node("n1", "", 1000, 200, 1000, 200, 0, true),
		withOneGPU(node("n2", "", 1000, 200, 1000, 200, 0, true), &freeGPU),
	}
	gpuPod := podAsking(corev1.ResourceList{gpu: resource.MustParse("1")})
	unknownWithoutGPU := node("n1", "", 1000, 0, 1000, 0, 0, true)
	unknownWithoutGPU.Resources["cpu"] = placement.NodeResource{Allocatable: 1000} // usage unknown

	cases := []struct {
		name       string
		req        placement.DecisionRequest
		wantReason string             // substring of the reason; empty skips the check
		wantScores map[string]float64 // node name → score; nil skips the check
	}{
		{
			name:       "packed picks fuller",
			req:        placement.DecisionRequest{AOProfile: profile("Packed"), NodeStats: lowHighNodeStats},
			wantReason: "Packed: n2 best",
		},
		{
			name:       "balanced picks emptier",
			req:        placement.DecisionRequest{AOProfile: profile("Balanced"), NodeStats: lowHighNodeStats},
			wantReason: "Balanced: n1 best",
		},
		{
			name:       "spread picks emptier zone",
			req:        placement.DecisionRequest{AOProfile: profile("Spread"), NodeStats: zonesNodeStats},
			wantReason: "Spread: n3 best",
		},
		{
			name:       "nil profile uses balanced",
			req:        placement.DecisionRequest{NodeStats: lowHighNodeStats},
			wantReason: "Balanced: n1 best",
		},
		{
			name:       "no nodes",
			req:        placement.DecisionRequest{AOProfile: profile("Packed")},
			wantReason: "no candidate nodes",
		},
		{
			name:       "pod fits on one node only",
			req:        placement.DecisionRequest{AOProfile: profile("Packed"), NodeStats: podFitNodeStats, Pod: &podFitPod},
			wantReason: "Packed: n2 best",
			wantScores: map[string]float64{"n1": 0, "n2": 50},
		},
		{
			name:       "unknown data gets the neutral score",
			req:        placement.DecisionRequest{NodeStats: []placement.NodeStat{unknownNodeStats}},
			wantScores: map[string]float64{"n1": DefaultUnknownScore},
		},
		{
			name:       "cpu-only awareness ignores memory",
			req:        placement.DecisionRequest{AOProfile: cpuOnlyProfile, NodeStats: cpuOnlyNodeStats},
			wantScores: map[string]float64{"n1": 80, "n2": 80},
		},
		{
			name:       "non-candidate node is ignored",
			req:        placement.DecisionRequest{AOProfile: profile("Packed"), NodeStats: candidateNodeStats},
			wantReason: "Packed: n2 best",
		},
		{
			name:       "a GPU pod scores 0 without a GPU, and taking the last GPU leaves Balanced to cpu and memory",
			req:        placement.DecisionRequest{AOProfile: profile("Balanced"), NodeStats: gpuNodeStats, Pod: gpuPod},
			wantScores: map[string]float64{"n1": 0, "n2": 80},
		},
		{
			name:       "packed allows a node whose last GPU the pod takes",
			req:        placement.DecisionRequest{AOProfile: profile("Packed"), NodeStats: gpuNodeStats, Pod: gpuPod},
			wantScores: map[string]float64{"n1": 0, "n2": 20},
		},
		{
			name: "a node without GPUs scores 0 for a GPU pod even when its usage is unknown",
			req: placement.DecisionRequest{AOProfile: profile("Balanced"),
				NodeStats: []placement.NodeStat{unknownWithoutGPU}, Pod: gpuPod},
			wantScores: map[string]float64{"n1": 0},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scores, reason := Score(c.req, DefaultConfig())
			if !strings.Contains(reason, c.wantReason) {
				t.Errorf("reason = %q, want it to contain %q", reason, c.wantReason)
			}
			for _, s := range scores {
				if want, ok := c.wantScores[s.NodeName]; ok && !near(s.Score, want) {
					t.Errorf("score of %s = %v, want %v", s.NodeName, s.Score, want)
				}
			}
		})
	}
}

func TestScorePrefersTheSmallestUnit(t *testing.T) {
	const gpuMemory = "example.com/gpu.memory"
	cfg := DefaultConfig()
	cfg.UnitSizeLabels = []string{gpu + "=" + gpuMemory}
	free, taken := int64(0), int64(1)
	// gpuNode is 20% full on cpu and memory, with one GPU of this memory ("" for no label).
	gpuNode := func(name, memory string, requested *int64) placement.NodeStat {
		n := withOneGPU(node(name, "", 1000, 200, 1000, 200, 0, true), requested)
		if memory != "" {
			n.Labels = map[string]string{gpuMemory: memory}
		}
		return n
	}
	gpuPod := podAsking(corev1.ResourceList{gpu: resource.MustParse("1")})
	cpuPod := podAsking(corev1.ResourceList{"cpu": resource.MustParse("0")})
	cases := []struct {
		name       string
		nodes      []placement.NodeStat
		pod        *corev1.Pod
		wantScores map[string]float64
	}{
		{name: "the smallest GPU that fits wins",
			nodes:      []placement.NodeStat{gpuNode("big", "81559", &free), gpuNode("small", "15360", &free)},
			pod:        gpuPod,
			wantScores: map[string]float64{"big": 80 * 15360.0 / 81559, "small": 80}},
		{name: "a taken small GPU leaves the big one its whole score",
			nodes:      []placement.NodeStat{gpuNode("big", "81559", &free), gpuNode("small", "15360", &taken)},
			pod:        gpuPod,
			wantScores: map[string]float64{"big": 80, "small": 0}},
		{name: "a node without the label keeps its score",
			nodes:      []placement.NodeStat{gpuNode("big", "", &free), gpuNode("small", "15360", &free)},
			pod:        gpuPod,
			wantScores: map[string]float64{"big": 80, "small": 80}},
		{name: "a label that isn't a quantity counts as no label",
			nodes:      []placement.NodeStat{gpuNode("big", "huge", &free), gpuNode("small", "15360", &free)},
			pod:        gpuPod,
			wantScores: map[string]float64{"big": 80, "small": 80}},
		{name: "a pod without GPUs is unchanged",
			nodes:      []placement.NodeStat{gpuNode("big", "81559", &free), gpuNode("small", "15360", &free)},
			pod:        cpuPod,
			wantScores: map[string]float64{"big": 80, "small": 80}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := placement.DecisionRequest{AOProfile: &placement.AOProfileContext{Strategy: "Balanced"},
				NodeStats: c.nodes, Pod: c.pod}
			scores, _ := Score(req, cfg)
			for _, s := range scores {
				if want := c.wantScores[s.NodeName]; !near(s.Score, want) {
					t.Errorf("score of %s = %v, want %v", s.NodeName, s.Score, want)
				}
			}
		})
	}
}

func BenchmarkScore(b *testing.B) {
	nodes := make([]placement.NodeStat, 0, 500)
	for i := range 500 {
		nodes = append(nodes, node(fmt.Sprintf("n%d", i), fmt.Sprintf("z%d", i%3), 4000, 1000, 8000, 2000, i%5, true))
	}
	req := placement.DecisionRequest{AOProfile: &placement.AOProfileContext{Strategy: "Spread"}, NodeStats: nodes}
	cfg := DefaultConfig()
	for b.Loop() {
		Score(req, cfg)
	}
}
