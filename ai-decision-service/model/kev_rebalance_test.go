package model

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/rebalance"
	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// containerUsing builds a container that requests 100m cpu and 64Mi memory, averaged cpu over the recent window,
// and peaked at cpuPeak and memoryPeak over the long term.
func containerUsing(cpu, cpuPeak, memoryPeak string) placement.ContainerInfo {
	return placement.ContainerInfo{
		Name: "app",
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		UsedRecentAverage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
		UsedLongTermPeak: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse(cpuPeak), corev1.ResourceMemory: resource.MustParse(memoryPeak),
		},
	}
}

func TestShareOfRequest(t *testing.T) {
	app, sidecar, noAverage := containerUsing("40m", "90m", "32Mi"), containerUsing("60m", "50m", "32Mi"),
		containerUsing("60m", "50m", "32Mi")
	noAverage.UsedRecentAverage = nil
	gpu := corev1.ResourceName("nvidia.com/gpu")
	withGPU := containerUsing("40m", "90m", "32Mi")
	withGPU.Requests[gpu], withGPU.UsedLongTermPeak[gpu] = resource.MustParse("2"), resource.MustParse("1")
	cases := []struct {
		name       string
		containers []placement.ContainerInfo
		values     func(placement.ContainerInfo) corev1.ResourceList
		want       map[corev1.ResourceName]string
	}{
		{"the recent average of one container", []placement.ContainerInfo{app}, recentAverage,
			map[corev1.ResourceName]string{corev1.ResourceCPU: "40%"}},
		{"two containers are summed", []placement.ContainerInfo{app, sidecar}, recentAverage,
			map[corev1.ResourceName]string{corev1.ResourceCPU: "50%"}},
		{"a container without the use: left out, not guessed", []placement.ContainerInfo{app, noAverage}, recentAverage,
			map[corev1.ResourceName]string{}},
		{"the long-term peak, with a GPU like any resource", []placement.ContainerInfo{withGPU}, longTermPeak,
			map[corev1.ResourceName]string{corev1.ResourceCPU: "90%", corev1.ResourceMemory: "50%", gpu: "50%"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := map[corev1.ResourceName]string{}
			for name, share := range shareOfRequest(placement.PodPlacement{Containers: c.containers}, c.values) {
				got[name] = percent(share)
			}
			if !maps.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestKevPodQuestions(t *testing.T) {
	live, limit, average := 0.95, 0.90, int64(3680) // the trigger saw 95%; the node averaged 92% of its 4000m
	c := containerUsing("50m", "90m", "32Mi")
	c.OOMKilledLongTerm = true
	gpu := corev1.ResourceName("nvidia.com/gpu") // an answer can't size a GPU, so its request isn't asked about
	c.Requests[gpu], c.UsedLongTermPeak[gpu] = resource.MustParse("1"), resource.MustParse("1")
	pod := placement.PodPlacement{PodName: "web-1", NodeName: "sample-worker", Containers: []placement.ContainerInfo{c}}
	node := nodeStat("sample-worker", 4000, 200, 8<<30, 1<<30, 1, true)
	nodeCPU := node.Resources["cpu"]
	nodeCPU.UsedRecentAverage = &average
	node.Resources["cpu"] = nodeCPU
	req := placement.DecisionRequest{NodeStats: []placement.NodeStat{node}, RebalanceContext: &placement.RebalanceContext{
		CurrentPlacements: []placement.PodPlacement{pod},
		Workload: &placement.RebalanceWorkload{
			Replicas: 2, MinReplicas: 1, MaxReplicas: 5, ImprovementThreshold: 20,
		},
		Trigger: &placement.RebalanceTrigger{
			Type: "CPUThreshold", Node: "sample-worker", Value: &live, Threshold: &limit,
		},
		RecentWindow:   &metav1.Duration{Duration: 10 * time.Minute},
		LongTermWindow: metav1.Duration{Duration: 24 * time.Hour},
	}}
	cfg := rebalance.DefaultConfig()

	wantState := map[string]any{ // the numbers live in the questions, so none leaks into another
		"pod":    "web-1",
		"app":    map[string]int32{"replicas": 2, "min": 1, "max": 5},
		"energy": "unknown",
	}
	if got := kevPodState(req, pod); !reflect.DeepEqual(got, wantState) {
		t.Errorf("state:\ngot  %v\nwant %v", got, wantState)
	}

	all := kevAllowed{morePods: true, fewerPods: true, moreResources: true, move: true}
	move := yesNo("The best other node is sample-worker2; moving this pod there gains 25 points.",
		"Should this pod move to the best other node?",
		"moving gains at least 20 points",
		"moving gains less than 20 points")
	want := map[string]kevQuestion{
		kevAskBusy + "cpu": yesNo("Over the last 10m, this pod averaged 50% of its cpu request.",
			"Is this pod's cpu use too high?",
			"it averaged more than 80% of its cpu request",
			"it averaged less than 80% of its cpu request"),
		kevAskRequestShort + "cpu": yesNo("Over the last 24h, this pod's cpu use peaked at 90% of its request.",
			"Is this pod's cpu request too small?",
			"its cpu use peaked above 80% of its request",
			"its cpu use peaked below 80% of its request"),
		kevAskRequestShort + "memory": yesNo("Over the last 24h, this pod's memory use peaked at 50% of its request. "+
			"In that time it was killed for running out of memory.",
			"Is this pod's memory request too small?",
			"its memory use peaked above 80% of its request, or it was killed for running out of memory",
			"its memory use peaked below 80% of its request and it was never killed for running out of memory"),
		kevAskCanLoseOne: yesNo( // 2 pods to 1: twice the average
			"With one pod less, this pod would average 100% of its cpu request.",
			"Can the app give up one pod?",
			"with one pod less, it would average less than 60% of each request",
			"with one pod less, it would average 60% or more of a request"),
		kevAskNodeBusy: yesNo("Over the last 10m, this pod's node averaged 92% of its cpu.",
			"Is this pod's node too busy?",
			"its node averaged at least 90% of its cpu",
			"its node averaged less than 90% of its cpu"),
		kevAskMove: move,
	}
	if got := kevPodQuestions(req, pod, all, "sample-worker2", 25.4, cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("all fixes allowed:\ngot  %v\nwant %v", got, want)
	}
	if got := kevPodQuestions(req, pod, kevAllowed{}, "sample-worker2", 25.4, cfg); len(got) != 0 {
		t.Errorf("no fix allowed: got %v, want no questions", got)
	}

	// An idle pod: Kev doubts "0%", so the share is written as "at most 1%".
	idle := pod
	idle.Containers = []placement.ContainerInfo{containerUsing("0", "0", "32Mi")}
	wantIdle := "With one pod less, this pod would average at most 1% of its cpu request. Can the app give up one pod?"
	got := kevPodQuestions(req, idle, kevAllowed{fewerPods: true}, "", 0, cfg)[kevAskCanLoseOne].Instructions
	if got != wantIdle {
		t.Errorf("idle pod:\ngot  %q\nwant %q", got, wantIdle)
	}

	// No usage history (no Prometheus): no averages or peaks, so only the node questions, on the live reading.
	req.RebalanceContext.RecentWindow = nil
	pod.Containers[0].UsedRecentAverage, pod.Containers[0].UsedLongTermPeak = nil, nil
	want = map[string]kevQuestion{
		kevAskNodeBusy: yesNo("This pod's node uses 95% of its cpu.", "Is this pod's node too busy?",
			"its node uses at least 90% of its cpu",
			"its node uses less than 90% of its cpu"),
		kevAskMove: move,
	}
	if got := kevPodQuestions(req, pod, all, "sample-worker2", 25.4, cfg); !reflect.DeepEqual(got, want) {
		t.Errorf("no usage history:\ngot  %v\nwant %v", got, want)
	}
}

func TestKevVotes(t *testing.T) {
	pod := func(name, node string) placement.PodPlacement {
		return placement.PodPlacement{PodName: name, NodeName: node,
			Containers: []placement.ContainerInfo{containerUsing("180m", "180m", "60Mi")}}
	}
	web1, web2, unscheduled := pod("web-1", "n1"), pod("web-2", "n2"), pod("web-3", "")
	review := func(p placement.PodPlacement, yes map[string]float64, gain float64, staysUnder bool) kevPodReview {
		return kevPodReview{pod: p, yes: yes, target: "n3", gain: gain, staysUnder: staysUnder}
	}
	yes := func(question string) map[string]float64 { return map[string]float64{question: 0.9} }
	both := func(question string) []kevPodReview {
		return []kevPodReview{review(web1, yes(question), 30, true), review(web2, yes(question), 30, true)}
	}
	const (
		scale       = orchestrationv1alpha1.RebalanceActionAdjustReplicas
		resize      = orchestrationv1alpha1.RebalanceActionAdjustResources
		move        = orchestrationv1alpha1.RebalanceActionMove
		busyCPU     = kevAskBusy + "cpu"
		shortCPU    = kevAskRequestShort + "cpu"
		shortMemory = kevAskRequestShort + "memory"
	)

	cases := []struct {
		name    string
		pods    []placement.PodPlacement
		max     int32
		reviews []kevPodReview
		want    *placement.RebalanceDecisionResponse // the first candidate, without its reason; nil means none
	}{
		{"busy on both pods: the HPA count, 2 pods at 180% of 80% is 5", []placement.PodPlacement{web1, web2}, 10,
			both(busyCPU), &placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 5, Improvement: 100}},
		{"the HPA count is capped at maxReplicas", []placement.PodPlacement{web1, web2}, 4,
			both(busyCPU), &placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 4, Improvement: 100}},
		{"a pod is unscheduled: no more pods, and no resize in their place", []placement.PodPlacement{web1, web2,
			unscheduled}, 10, both(busyCPU), nil},
		{"request short on both pods: a bigger cpu request", []placement.PodPlacement{web1, web2}, 10,
			both(shortCPU), &placement.RebalanceDecisionResponse{
				Action: resize, ContainerName: "app", TargetCPU: "150m", Improvement: 100}},
		{"request short on both pods: a bigger memory request", []placement.PodPlacement{web1, web2}, 10,
			both(shortMemory), &placement.RebalanceDecisionResponse{
				Action: resize, ContainerName: "app", TargetMemory: "96Mi", Improvement: 100}},
		{"half the pods busy is not a majority", []placement.PodPlacement{web1, web2}, 10,
			[]kevPodReview{review(web1, yes(busyCPU), 30, true), review(web2, map[string]float64{busyCPU: 0.1}, 30, true)},
			nil},
		{"only the pods asked vote: the one asked said yes", []placement.PodPlacement{web1, web2}, 10,
			[]kevPodReview{review(web1, yes(busyCPU), 30, true), review(web2, nil, 30, true)},
			&placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 5, Improvement: 100}},
		{"every pod can lose one: one pod fewer", []placement.PodPlacement{web1, web2}, 10,
			both(kevAskCanLoseOne), &placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 1, Improvement: 100}},
		{"a busy node: the move clears the threshold", []placement.PodPlacement{web1, web2}, 10,
			[]kevPodReview{review(web1, yes(kevAskNodeBusy), 5, true)},
			&placement.RebalanceDecisionResponse{Action: move, PodName: "web-1", TargetNode: "n3", Improvement: 20}},
		{"a busy node, but the target would get busy too: no move", []placement.PodPlacement{web1, web2}, 10,
			[]kevPodReview{review(web1, yes(kevAskNodeBusy), 5, false)}, nil},
		{"balance moves: the surest first, with code's gain", []placement.PodPlacement{web1, web2}, 10,
			[]kevPodReview{review(web1, map[string]float64{kevAskMove: 0.75}, 25, true),
				review(web2, map[string]float64{kevAskMove: 0.9}, 30, true)},
			&placement.RebalanceDecisionResponse{Action: move, PodName: "web-2", TargetNode: "n3", Improvement: 30}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := placement.DecisionRequest{RebalanceContext: &placement.RebalanceContext{
				CurrentPlacements: c.pods,
				Workload: &placement.RebalanceWorkload{
					Replicas: 2, MinReplicas: 1, MaxReplicas: c.max, ImprovementThreshold: 20,
				},
			}}
			got := kevVotes(req, c.reviews, rebalance.DefaultConfig())
			if c.want == nil {
				if len(got) != 0 {
					t.Errorf("got %v, want no candidates", got)
				}
				return
			}
			if len(got) == 0 {
				t.Fatalf("got no candidates, want %+v", *c.want)
			}
			first := got[0]
			first.Reason = ""
			if first != *c.want {
				t.Errorf("first candidate: got %+v, want %+v", first, *c.want)
			}
		})
	}
}

func TestKevAskPod(t *testing.T) {
	questions := map[string]kevQuestion{
		kevAskBusy + "cpu": yesNo("", "Is this pod's cpu use too high?", "yes", "no"),
		kevAskMove:         yesNo("", "Should this pod move to the best other node?", "yes", "no"),
	}
	cases := []struct {
		name  string
		reply string
		want  map[string]float64 // nil means an error is wanted
	}{
		{"every question answered", `{"answers":{"busy cpu":{"noul":0.93},"move":{"noul":0.2}}}`,
			map[string]float64{kevAskBusy + "cpu": 0.93, kevAskMove: 0.2}},
		{"an answer missing", `{"answers":{"busy cpu":{"noul":0.93}}}`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeKev(t, http.StatusOK, c.reply, 0)
			got, err := kevTestDecider(srv.URL, kevTestTimeout).
				kevAskPod(context.Background(), "test-decision", map[string]any{"pod": "web-1"}, questions)
			if c.want == nil {
				if err == nil || !strings.Contains(err.Error(), "test-decision") {
					t.Errorf("got error %v, want one naming the request", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !maps.Equal(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestKevDecideRebalance(t *testing.T) {
	const (
		busy = `{"answers":{"busy cpu":{"noul":0.9},"request short cpu":{"noul":0.1},` +
			`"request short memory":{"noul":0.1},"can lose one":{"noul":0.1},"move":{"noul":0.1}}}`
		allNo = `{"answers":{"busy cpu":{"noul":0.1},"request short cpu":{"noul":0.1},` +
			`"request short memory":{"noul":0.1},"can lose one":{"noul":0.1},"move":{"noul":0.1}}}`
		kevDown = "" // the fake Kev is closed, so any call fails
	)
	node := func(name, ready string) placement.NodeStat {
		n := nodeStat(name, 4000, 200, 8<<30, 1<<30, 1, true)
		n.Conditions = map[string]string{"Ready": ready}
		return n
	}
	pod := func(name, node string) placement.PodPlacement {
		return placement.PodPlacement{PodName: name, NodeName: node, Phase: "Running",
			Containers: []placement.ContainerInfo{containerUsing("180m", "180m", "30Mi")}}
	}
	const (
		scale = orchestrationv1alpha1.RebalanceActionAdjustReplicas
		noOp  = orchestrationv1alpha1.RebalanceActionNoOp
	)

	cases := []struct {
		name        string
		firstReady  string // web-1's node's Ready condition
		secondReady string // web-2's node's Ready condition
		unscheduled bool   // both pods wait for a node, so there's nothing to ask about
		reply       string
		want        *placement.RebalanceDecisionResponse // only the fields compared; nil means an error is wanted
		wantErr     error                                // the known error wanted; nil with want nil means Kev's own
	}{
		{"busy on every pod: the HPA count, 2 pods at 180% of 80% is 5", "True", "True", false, busy,
			&placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 5}, nil},
		{"every answer no: no change", "True", "True", false, allNo, &placement.RebalanceDecisionResponse{Action: noOp}, nil},
		{"a pod on a down node: the rules decide, Kev isn't asked", "False", "True", false, kevDown, nil, ErrNothingToAsk},
		{"a pod on a down node and no healthy node: still the rules, Kev isn't asked", "False", "False", false, kevDown,
			nil, ErrNothingToAsk},
		{"no pod scheduled: nothing to ask, the rules decide", "True", "True", true, kevDown, nil, ErrNothingToAsk},
		{"Kev down: an error, so the server falls back", "True", "True", false, kevDown, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeKev(t, http.StatusOK, c.reply, 0)
			if c.reply == kevDown {
				srv.Close()
			}
			web1Node, web2Node := "sample-worker", "sample-worker2"
			if c.unscheduled {
				web1Node, web2Node = "", ""
			}
			req := placement.DecisionRequest{
				RequestID: "test-decision",
				NodeStats: []placement.NodeStat{node("sample-worker", c.firstReady), node("sample-worker2", c.secondReady)},
				RebalanceContext: &placement.RebalanceContext{
					CurrentPlacements: []placement.PodPlacement{pod("web-1", web1Node), pod("web-2", web2Node)},
					Workload: &placement.RebalanceWorkload{
						Replicas: 2, MinReplicas: 1, MaxReplicas: 10, ImprovementThreshold: 20,
					},
					RecentWindow: &metav1.Duration{Duration: 10 * time.Minute},
				},
			}
			assessment := rebalance.Assess(req, time.Now(), rebalance.DefaultConfig())

			got, err := kevTestDecider(srv.URL, kevTestTimeout).DecideRebalance(context.Background(), req, assessment)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Errorf("got error %v, want %v", err, c.wantErr)
				}
				return
			}
			if c.want == nil {
				if err == nil || !strings.Contains(err.Error(), "test-decision") {
					t.Errorf("got error %v, want one naming the request", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			compared := placement.RebalanceDecisionResponse{Action: got.Action, PodName: got.PodName,
				TargetNode: got.TargetNode, TargetReplicas: got.TargetReplicas}
			if compared != *c.want {
				t.Errorf("got %+v, want %+v", got, *c.want)
			}
		})
	}
}
