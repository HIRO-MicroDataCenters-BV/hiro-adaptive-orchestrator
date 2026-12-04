package rebalance

import (
	"testing"
	"time"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/scorer"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// tenPercent is 10% of a sized node, which has 1000 of each resource.
var tenPercent = corev1.ResourceList{
	corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("100"),
}

func TestMoveGain(t *testing.T) {
	pod := func(used corev1.ResourceList) placement.PodPlacement {
		p := running("web-1", "n1")
		p.Containers = []placement.ContainerInfo{{Name: "app", Requests: tenPercent, UsedNow: used}}
		return p
	}
	burst := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("700m")}
	// burstingAlone is n1 with only this pod's request on it, but 80% CPU used, 70 points of it the pod's own burst.
	burstingAlone := sized("n1", 10)
	cpu, used := burstingAlone.Resources["cpu"], int64(800)
	cpu.UsedNow = &used
	burstingAlone.Resources["cpu"] = cpu
	// spikingNow is n1 at 90% CPU right now, but 10% on average over the recent window.
	spikingNow := sized("n1", 10)
	cpu, now, average := spikingNow.Resources["cpu"], int64(900), int64(100)
	cpu.UsedNow, cpu.UsedRecentAverage = &now, &average
	spikingNow.Resources["cpu"] = cpu

	ownBusy, ownCalm := sized("n1", 70), sized("n1", 30)
	otherCalm, otherHalf, otherBusy := sized("n2", 20), sized("n2", 40), sized("n2", 70)
	otherDown, otherUnknown := stat("n2", "False", false), stat("n2", "True", true)

	cases := []struct {
		name       string
		own, other placement.NodeStat
		podUsed    corev1.ResourceList // nil when unknown
		wantOK     bool
		wantTarget string
		wantGain   bool // a gain above 0
	}{
		{"own node busier: moving gains", ownBusy, otherCalm, nil, true, "n2", true},
		{"already on the best node: no gain", ownCalm, otherBusy, nil, true, "n2", false},
		{"the pod's own use comes off its node", burstingAlone, otherHalf, burst, true, "n2", false},
		{"a spike now on its node, calm on average: no gain", spikingNow, otherHalf, nil, true, "n2", false},
		{"the only other node is down", ownBusy, otherDown, nil, false, "", false},
		{"the only other node's usage is unknown", ownBusy, otherUnknown, nil, false, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := request([]placement.NodeStat{c.own, c.other}, pod(c.podUsed))
			target, gain, ok := Assess(req, time.Now(), DefaultConfig()).MoveGain("web-1", scorer.DefaultConfig())
			if ok != c.wantOK || target != c.wantTarget || (gain > 0) != c.wantGain {
				t.Errorf("got %q gain %.1f ok %v, want %q gain>0 %v ok %v", target, gain, ok, c.wantTarget, c.wantGain, c.wantOK)
			}
		})
	}
}

func TestStaysUnder(t *testing.T) {
	pod := running("web-1", "n1")
	pod.Containers = []placement.ContainerInfo{{Name: "app", Requests: tenPercent}}
	cases := []struct {
		name   string
		target placement.NodeStat
		want   bool
	}{
		{"room left: 50% + 10% stays under 90%", sized("n2", 50), true},
		{"no room: 85% + 10% goes over 90%", sized("n2", 85), false},
		{"usage unknown", stat("n2", "True", true), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(request([]placement.NodeStat{sized("n1", 70), c.target}, pod), time.Now(), DefaultConfig())
			if got := a.StaysUnder("web-1", "n2", "cpu", 0.9); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}
