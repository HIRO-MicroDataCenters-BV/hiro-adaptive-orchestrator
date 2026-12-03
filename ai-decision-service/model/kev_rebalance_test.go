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

// containerUsing builds a container that requests 100m cpu and 64Mi memory, and uses cpu and 30Mi.
func containerUsing(cpu string) placement.ContainerInfo {
	return placement.ContainerInfo{
		Name: "app",
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
		},
		UsedNow: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("30Mi"),
		},
	}
}

func TestPodUse(t *testing.T) {
	spike, recent := containerUsing("180m"), corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("40m")}
	window := &metav1.Duration{Duration: 10 * time.Minute}
	cases := []struct {
		name    string
		window  *metav1.Duration
		recent  corev1.ResourceList
		wantCPU string
	}{
		{"a spike counts by its recent average", window, recent, "40%"},
		{"no average yet: cpu is unknown, not the spike", window, nil, "unknown"},
		{"no usage history: live use", nil, nil, "180%"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spike.UsedRecentAverage = c.recent
			req := placement.DecisionRequest{RebalanceContext: &placement.RebalanceContext{RecentWindow: c.window}}
			use := podUse(req, placement.PodPlacement{Containers: []placement.ContainerInfo{spike}})
			cpu, known := use["cpu"]
			if got := percent(cpu, known); got != c.wantCPU || percent(use["memory"], true) != "47%" {
				t.Errorf("got cpu %s of %v, want %s and memory 47%% (live)", got, use, c.wantCPU)
			}
		})
	}
}

func TestKevPodQuestions(t *testing.T) {
	value, limit := 0.92, 0.90
	pod := placement.PodPlacement{PodName: "web-1", NodeName: "sample-worker",
		Containers: []placement.ContainerInfo{containerUsing("50m")}}
	req := placement.DecisionRequest{RebalanceContext: &placement.RebalanceContext{
		CurrentPlacements: []placement.PodPlacement{pod},
		Workload: &placement.RebalanceWorkload{
			Replicas: 2, MinReplicas: 1, MaxReplicas: 5, ImprovementThreshold: 20,
		},
		Trigger: &placement.RebalanceTrigger{
			Type: "CPUThreshold", Node: "sample-worker", Value: &value, Threshold: &limit,
		},
	}}

	wantState := map[string]any{
		"pod":                               "web-1",
		"this pod's use of its own request": map[string]string{"cpu": "50%", "memory": "47%"}, // 50m of 100m, 30Mi of 64Mi
		"app":                               map[string]int32{"replicas": 2, "min": 1, "max": 5},
		"energy":                            "unknown",
	}
	if got := kevPodState(req, pod); !reflect.DeepEqual(got, wantState) {
		t.Errorf("state:\ngot  %v\nwant %v", got, wantState)
	}

	all := kevAllowed{morePods: true, fewerPods: true, moreResources: true, move: true}
	want := map[string]kevQuestion{
		kevAskCPUShort: yesNo("", "Is this pod short of CPU?",
			"this pod uses more than 80% of its cpu request",
			"this pod uses less than 80% of its cpu request"),
		kevAskMemoryShort: yesNo("", "Is this pod short of memory?",
			"this pod uses more than 80% of its memory request",
			"this pod uses less than 80% of its memory request"),
		kevAskCanLoseOne: yesNo( // 2 pods to 1: twice the use
			"With one pod less, this pod would use 100% of its cpu request and 94% of its memory request.",
			"Can the app give up one pod?",
			"with one pod less, this pod would use less than 80% of its cpu and memory request",
			"with one pod less, this pod would use more than 80% of its cpu or memory request"),
		kevAskNodeBusy: yesNo("This pod's node uses 92% of its cpu.", "Is this pod's node too busy?",
			"its node uses at least 90% of its cpu",
			"its node uses less than 90% of its cpu"),
		kevAskMove: yesNo("The best other node is sample-worker2; moving this pod there gains 25 points.",
			"Should this pod move to the best other node?",
			"moving gains at least 20 points",
			"moving gains less than 20 points"),
	}
	if got := kevPodQuestions(req, pod, all, "sample-worker2", 25.4); !reflect.DeepEqual(got, want) {
		t.Errorf("all fixes allowed:\ngot  %v\nwant %v", got, want)
	}
	if got := kevPodQuestions(req, pod, kevAllowed{}, "sample-worker2", 25.4); len(got) != 0 {
		t.Errorf("no fix allowed: got %v, want no questions", got)
	}
}

func TestKevVotes(t *testing.T) {
	pod := func(name, node string) placement.PodPlacement {
		return placement.PodPlacement{PodName: name, NodeName: node,
			Containers: []placement.ContainerInfo{containerUsing("180m")}}
	}
	web1, web2, unscheduled := pod("web-1", "n1"), pod("web-2", "n2"), pod("web-3", "")
	review := func(p placement.PodPlacement, yes map[string]float64, gain float64, staysUnder bool) kevPodReview {
		return kevPodReview{pod: p, yes: yes, target: "n3", gain: gain, staysUnder: staysUnder}
	}
	yes := func(question string) map[string]float64 { return map[string]float64{question: 0.9} }
	both := func(question string) []kevPodReview {
		return []kevPodReview{review(web1, yes(question), 30, true), review(web2, yes(question), 30, true)}
	}
	all := kevAllowed{morePods: true, fewerPods: true, moreResources: true, move: true}
	const (
		scale  = orchestrationv1alpha1.RebalanceActionAdjustReplicas
		resize = orchestrationv1alpha1.RebalanceActionAdjustResources
		move   = orchestrationv1alpha1.RebalanceActionMove
	)

	cases := []struct {
		name    string
		pods    []placement.PodPlacement
		max     int32
		reviews []kevPodReview
		want    *placement.RebalanceDecisionResponse // the first candidate, without its reason; nil means none
	}{
		{"cpu short on both pods: the HPA count, 2 pods at 180% of 80% is 5", []placement.PodPlacement{web1, web2}, 10,
			both(kevAskCPUShort), &placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 5, Improvement: 100}},
		{"the HPA count is capped at maxReplicas", []placement.PodPlacement{web1, web2}, 4,
			both(kevAskCPUShort), &placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 4, Improvement: 100}},
		{"a pod is unscheduled: no more pods, more cpu instead", []placement.PodPlacement{web1, web2, unscheduled}, 10,
			both(kevAskCPUShort), &placement.RebalanceDecisionResponse{
				Action: resize, ContainerName: "app", TargetCPU: "150m", Improvement: 100}},
		{"memory short on both pods: more memory", []placement.PodPlacement{web1, web2}, 10,
			both(kevAskMemoryShort), &placement.RebalanceDecisionResponse{
				Action: resize, ContainerName: "app", TargetMemory: "96Mi", Improvement: 100}},
		{"half the pods short is not a majority", []placement.PodPlacement{web1, web2}, 10,
			[]kevPodReview{review(web1, yes(kevAskCPUShort), 30, true), review(web2, nil, 30, true)}, nil},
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
			got := kevVotes(req, c.reviews, all)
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
		kevAskCPUShort: yesNo("", "Is this pod short of CPU?", "yes", "no"),
		kevAskMove:     yesNo("", "Should this pod move to the best other node?", "yes", "no"),
	}
	cases := []struct {
		name  string
		reply string
		want  map[string]float64 // nil means an error is wanted
	}{
		{"every question answered", `{"answers":{"cpu short":{"noul":0.93},"move":{"noul":0.2}}}`,
			map[string]float64{kevAskCPUShort: 0.93, kevAskMove: 0.2}},
		{"an answer missing", `{"answers":{"cpu short":{"noul":0.93}}}`, nil},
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
		cpuShort = `{"answers":{"cpu short":{"noul":0.9},"memory short":{"noul":0.1},"can lose one":{"noul":0.1},` +
			`"node busy":{"noul":0.1},"move":{"noul":0.1}}}`
		allNo = `{"answers":{"cpu short":{"noul":0.1},"memory short":{"noul":0.1},"can lose one":{"noul":0.1},` +
			`"node busy":{"noul":0.1},"move":{"noul":0.1}}}`
		kevDown = "" // the fake Kev is closed, so any call fails
	)
	node := func(name, ready string) placement.NodeStat {
		n := nodeStat(name, 4000, 200, 8<<30, 1<<30, 1, true)
		n.Conditions = map[string]string{"Ready": ready}
		return n
	}
	pod := func(name, node string) placement.PodPlacement {
		return placement.PodPlacement{PodName: name, NodeName: node, Phase: "Running",
			Containers: []placement.ContainerInfo{containerUsing("180m")}}
	}
	const (
		scale = orchestrationv1alpha1.RebalanceActionAdjustReplicas
		noOp  = orchestrationv1alpha1.RebalanceActionNoOp
	)

	cases := []struct {
		name        string
		firstReady  string // web-1's node's Ready condition
		unscheduled bool   // both pods wait for a node, so there's nothing to ask about
		reply       string
		want        *placement.RebalanceDecisionResponse // only the fields compared; nil means an error is wanted
		wantErr     error                                // the known error wanted; nil with want nil means Kev's own
	}{
		{"cpu short on every pod: the HPA count, 2 pods at 180% of 80% is 5", "True", false, cpuShort,
			&placement.RebalanceDecisionResponse{Action: scale, TargetReplicas: 5}, nil},
		{"every answer no: no change", "True", false, allNo, &placement.RebalanceDecisionResponse{Action: noOp}, nil},
		{"a pod on a down node: the rules decide, Kev isn't asked", "False", false, kevDown, nil, ErrNothingToAsk},
		{"no pod scheduled: nothing to ask, the rules decide", "True", true, kevDown, nil, ErrNothingToAsk},
		{"Kev down: an error, so the server falls back", "True", false, kevDown, nil, nil},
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
				NodeStats: []placement.NodeStat{node("sample-worker", c.firstReady), node("sample-worker2", "True")},
				RebalanceContext: &placement.RebalanceContext{
					CurrentPlacements: []placement.PodPlacement{pod("web-1", web1Node), pod("web-2", web2Node)},
					Workload: &placement.RebalanceWorkload{
						Replicas: 2, MinReplicas: 1, MaxReplicas: 10, ImprovementThreshold: 20,
					},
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
