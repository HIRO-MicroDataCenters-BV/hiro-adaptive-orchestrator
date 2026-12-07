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
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/datasource"
)

var testEAOGVK = schema.GroupVersionKind{Group: "eas.hiro.io", Version: "v1", Kind: "EnergyAwareOrchestration"}

const testProfileIndexField = ".spec.applicationRef.namespacedName"

const testDecisionID = "decision-1"

func testAppRef() orchestrationv1alpha1.ApplicationReference {
	return orchestrationv1alpha1.ApplicationReference{
		Kind: "Deployment", Name: "app-a", Namespace: "default",
	}
}

func testRebalanceProfile(energyAware bool) *orchestrationv1alpha1.OrchestrationProfile {
	return &orchestrationv1alpha1.OrchestrationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "profile-a"},
		Spec: orchestrationv1alpha1.OrchestrationProfileSpec{
			ApplicationRef: testAppRef(),
			Placement: orchestrationv1alpha1.PlacementSpec{
				Strategy:  "Balanced",
				Awareness: orchestrationv1alpha1.Awareness{Energy: energyAware},
			},
			Rebalancing: orchestrationv1alpha1.RebalancingSpec{Enabled: true},
		},
	}
}

func testAppDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "app-a", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "app-a"}},
		},
	}
}

func testAppPod(name, nodeName string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default",
			Labels: map[string]string{"app": "app-a"},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func testNode(name string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

// newTestBuilder builds a DecisionContextBuilder wired to a fake client
// seeded with the given objects, registering the EAO GVK the same way the
// real manager does via RESTMapper-backed scheme registration.
func newTestBuilder(t *testing.T, objs ...client.Object) *DecisionContextBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding corev1 scheme: %v", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding appsv1 scheme: %v", err)
	}
	if err := orchestrationv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("adding orchestration scheme: %v", err)
	}
	scheme.AddKnownTypeWithName(testEAOGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: testEAOGVK.Group, Version: testEAOGVK.Version, Kind: testEAOGVK.Kind + "List"},
		&unstructured.UnstructuredList{},
	)

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithIndex(&orchestrationv1alpha1.OrchestrationProfile{}, testProfileIndexField,
			func(obj client.Object) []string {
				p := obj.(*orchestrationv1alpha1.OrchestrationProfile) //nolint:forcetypeassert
				ref := p.Spec.ApplicationRef
				if ref.Name == "" || ref.Namespace == "" {
					return nil
				}
				return []string{ref.Namespace + "/" + ref.Name}
			},
		).
		WithIndex(&corev1.Pod{}, PodNodeNameIndex, PodNodeNameIndexFunc).
		Build()

	return NewDecisionContextBuilder(c, testProfileIndexField, NewEAOSettings(testEAOGVK), nil, nil,
		time.Hour, 10*time.Minute)
}

func TestBuildRebalanceContext_AssemblesPlacementsAndCandidateNodes(t *testing.T) {
	profile := testRebalanceProfile(false)
	b := newTestBuilder(t,
		testAppDeployment(),
		testAppPod("app-a-1", "node-a", corev1.PodRunning),
		testAppPod("app-a-2", "node-b", corev1.PodRunning),
		testNode("node-a", true),
		testNode("node-b", true),
		testNode("node-c", false), // NotReady — must be excluded
	)

	state := RebalanceState{
		History: []orchestrationv1alpha1.HistoryEntry{{
			Action:  orchestrationv1alpha1.RebalanceActionNoOp,
			Outcome: orchestrationv1alpha1.RebalanceOutcomeNoOp,
			Reason:  "NoChange",
			Count:   3,
			At:      metav1.Now(),
		}},
		ConsecutiveFailures: 1,
		EscalationThreshold: 3,
	}

	req, err := b.BuildRebalanceContext(context.Background(), profile, testDecisionID, "CPUThreshold: node-a at 92%",
		RebalanceFacts{State: state})
	if err != nil {
		t.Fatalf("BuildRebalanceContext: %v", err)
	}

	if req.RequestID != testDecisionID {
		t.Errorf("RequestID = %q, want %s", req.RequestID, testDecisionID)
	}
	if req.Pod != nil {
		t.Errorf("Pod = %+v, want nil for a rebalance request", req.Pod)
	}
	if len(req.NodeStats) != 2 {
		t.Fatalf("NodeStats len = %d, want 2 (NotReady node excluded)", len(req.NodeStats))
	}

	if req.AOProfile == nil || req.AOProfile.ProfileName != profile.Name {
		t.Fatalf("AOProfile = %+v, want ProfileName %q", req.AOProfile, profile.Name)
	}
	if !req.AOProfile.Rebalancing.Enabled {
		t.Error("AOProfile.Rebalancing.Enabled = false, want true")
	}

	if req.EAOProfile != nil {
		t.Errorf("EAOProfile = %+v, want nil when energy awareness is disabled", req.EAOProfile)
	}

	if req.RebalanceContext == nil {
		t.Fatal("RebalanceContext is nil")
	}
	rc := req.RebalanceContext
	if rc.DecisionID != testDecisionID || rc.Reason != "CPUThreshold: node-a at 92%" {
		t.Errorf("RebalanceContext = %+v, unexpected DecisionID/Reason", rc)
	}
	if len(rc.CurrentPlacements) != 2 {
		t.Fatalf("CurrentPlacements len = %d, want 2", len(rc.CurrentPlacements))
	}
	byName := map[string]PodPlacement{}
	for _, p := range rc.CurrentPlacements {
		byName[p.PodName] = p
	}
	if byName["app-a-1"].NodeName != "node-a" || byName["app-a-2"].NodeName != "node-b" {
		t.Errorf("CurrentPlacements = %+v, want app-a-1 on node-a and app-a-2 on node-b", rc.CurrentPlacements)
	}

	if len(rc.History) != 1 || rc.ConsecutiveFailures != 1 || rc.EscalationThreshold != 3 {
		t.Errorf("RebalanceState = %+v, want the facts' state passed through unchanged", rc.RebalanceState)
	}

	// The state is inlined: its fields must sit directly in rebalanceContext on the wire.
	raw, err := json.Marshal(rc)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{"history", "historyWindow", "consecutiveFailures", "escalationThreshold"} {
		if _, ok := wire[key]; !ok {
			t.Errorf("rebalanceContext JSON has no top-level %q: %s", key, raw)
		}
	}
}

// fakeMetrics seeds metrics under their real resource names ("nodes", "pods");
// NewSimpleClientset's own pluralisation files them where List never looks.
func fakeMetrics(t *testing.T, objs ...runtime.Object) *metricsfake.Clientset {
	t.Helper()
	c := metricsfake.NewSimpleClientset() //nolint:staticcheck // NewClientset isn't generated for this package
	for _, obj := range objs {
		gvr, ns := metricsv1beta1.SchemeGroupVersion.WithResource("nodes"), ""
		if pm, ok := obj.(*metricsv1beta1.PodMetrics); ok {
			gvr, ns = metricsv1beta1.SchemeGroupVersion.WithResource("pods"), pm.Namespace
		}
		if err := c.Tracker().Create(gvr, obj, ns); err != nil {
			t.Fatalf("seeding metrics: %v", err)
		}
	}
	return c
}

func TestBuildRebalanceContext_LiveUsageFromMetricsServer(t *testing.T) {
	nodeA, nodeB := sizedNode("node-a", nil), sizedNode("node-b", nil)
	pod := withRequests(testAppPod("app-a-1", "node-a", corev1.PodRunning), "uid-1", "500m", "256Mi")
	b := newTestBuilder(t, testAppDeployment(), nodeA, nodeB, pod)
	b.liveUsage = datasource.MetricsServer{Client: fakeMetrics(t,
		&metricsv1beta1.NodeMetrics{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
			Usage: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1500m"), corev1.ResourceMemory: resource.MustParse("2Gi"),
			},
		},
		&metricsv1beta1.PodMetrics{
			ObjectMeta: metav1.ObjectMeta{Name: "app-a-1", Namespace: "default"},
			Containers: []metricsv1beta1.ContainerMetrics{{Name: "app", Usage: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("420m"), corev1.ResourceMemory: resource.MustParse("200Mi"),
			}}},
		},
	)}

	req, err := b.BuildRebalanceContext(context.Background(), testRebalanceProfile(false), testDecisionID, "",
		RebalanceFacts{})
	if err != nil {
		t.Fatalf("BuildRebalanceContext: %v", err)
	}

	stats := map[string]NodeStat{}
	for _, s := range req.NodeStats {
		stats[s.Name] = s
	}
	a := stats["node-a"].Resources
	if a["cpu"].UsedNow == nil || *a["cpu"].UsedNow != 1500 || a["memory"].UsedNow == nil || *a["memory"].UsedNow != 2<<30 {
		t.Errorf("node-a used = cpu %v memory %v, want 1500m and 2Gi", a["cpu"].UsedNow, a["memory"].UsedNow)
	}
	if a[testGPU].UsedNow != nil {
		t.Errorf("node-a GPU used = %d, want null (metrics-server doesn't measure it)", *a[testGPU].UsedNow)
	}
	if nb := stats["node-b"].Resources; nb["cpu"].UsedNow != nil {
		t.Errorf("node-b cpu used = %d, want null (no metrics for it)", *nb["cpu"].UsedNow)
	}

	c := req.RebalanceContext.CurrentPlacements[0].Containers[0]
	if c.UsedNow.Cpu().String() != "420m" || c.UsedNow.Memory().String() != "200Mi" {
		t.Errorf("container used = %v, want 420m and 200Mi", c.UsedNow)
	}
	if c.Requests.Cpu().String() != "500m" || c.Requests.Memory().String() != "256Mi" {
		t.Errorf("container requests = %v, want 500m and 256Mi", c.Requests)
	}
	if w := req.RebalanceContext.RecentWindow; w != nil || a["cpu"].UsedRecentAverage != nil {
		t.Errorf("recentWindow = %v, node-a usedRecentAverage = %v, want neither without a usage history",
			w, a["cpu"].UsedRecentAverage)
	}
}

func TestBuildCurrentPlacements_AddsHistoryAndRecentOOMKills(t *testing.T) {
	now := time.Now()
	ended := func(reason string, ago time.Duration) *corev1.ContainerStateTerminated {
		return &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(now.Add(-ago))}
	}
	pod := func(name string, current, last *corev1.ContainerStateTerminated) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:                 "app",
				State:                corev1.ContainerState{Terminated: current},
				LastTerminationState: corev1.ContainerState{Terminated: last},
			}}},
		}
	}
	pods := []corev1.Pod{
		pod("oom-then-restarted", nil, ended("OOMKilled", time.Minute)),
		pod("oom-not-restarted-yet", ended("OOMKilled", time.Minute), nil),
		pod("oom-before-the-window", nil, ended("OOMKilled", 2*time.Hour)),
		pod("other-exit", nil, ended("Error", time.Minute)),
		pod("never-ended", nil, nil),
	}
	throttledShare, throttledSeconds := 0.25, 2.5
	history := map[string]map[string]datasource.ContainerHistory{"oom-then-restarted": {"app": {
		UsedLongTermPeak: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("4m"), corev1.ResourceMemory: resource.MustParse("14Mi"),
		},
		CPUThrottledLongTermShare:   &throttledShare,
		CPUThrottledLongTermSeconds: &throttledSeconds,
	}}}

	got := buildCurrentPlacements(pods, nil, history, now.Add(-time.Hour))

	wantOOM := []bool{true, true, false, false, false}
	for i, p := range got {
		if c := p.Containers[0]; c.OOMKilledLongTerm != wantOOM[i] {
			t.Errorf("%s: oomKilled = %v, want %v", p.PodName, c.OOMKilledLongTerm, wantOOM[i])
		}
	}
	if c := got[0].Containers[0]; c.Name != "app" || c.UsedLongTermPeak.Cpu().String() != "4m" ||
		c.UsedLongTermPeak.Memory().String() != "14Mi" || c.CPUThrottledLongTermShare != &throttledShare ||
		c.CPUThrottledLongTermSeconds != &throttledSeconds {
		t.Errorf("history didn't land on its own container: %+v", c)
	}
	if c := got[1].Containers[0]; len(c.UsedLongTermPeak) != 0 || c.CPUThrottledLongTermShare != nil ||
		c.CPUThrottledLongTermSeconds != nil {
		t.Errorf("another pod's history leaked in: %+v", c)
	}
}

// partialHistory answers only the cpu values, with an error for the rest, and records what it was asked.
type partialHistory struct {
	pods                         []string
	longTermWindow, recentWindow time.Duration
	podsByNode                   map[string][]types.NamespacedName
}

func (h *partialHistory) NodesUsedRecentAverage(_ context.Context, podsByNode map[string][]types.NamespacedName,
	_ time.Duration) (map[string]corev1.ResourceList, error) {
	h.podsByNode = podsByNode
	return map[string]corev1.ResourceList{"node-a": {corev1.ResourceCPU: resource.MustParse("250m")}}, nil
}

func (h *partialHistory) ContainersHistory(_ context.Context, _ string, pods []string,
	longTermWindow, recentWindow time.Duration) (map[string]map[string]datasource.ContainerHistory, error) {
	h.pods, h.longTermWindow, h.recentWindow = pods, longTermWindow, recentWindow
	return map[string]map[string]datasource.ContainerHistory{"app-a-1": {"app": {
		UsedRecentAverage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("40m")},
		UsedLongTermPeak:  corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("90m")},
	}}}, errors.New("memory peak query: boom")
}

func TestBuildRebalanceContext_KeepsPartialHistory(t *testing.T) {
	pod := withRequests(testAppPod("app-a-1", "node-a", corev1.PodRunning), "uid-1", "100m", "64Mi")
	b := newTestBuilder(t, testAppDeployment(), sizedNode("node-a", nil), pod)
	history := &partialHistory{}
	b.usageHistory = history

	req, err := b.BuildRebalanceContext(context.Background(), testRebalanceProfile(false), testDecisionID, "",
		RebalanceFacts{})
	if err != nil {
		t.Fatalf("BuildRebalanceContext: %v", err)
	}
	if !slices.Equal(history.pods, []string{"app-a-1"}) || history.longTermWindow != time.Hour ||
		history.recentWindow != 10*time.Minute {
		t.Errorf("asked for pods %v over %v and %v, want [app-a-1] over 1h and 10m",
			history.pods, history.longTermWindow, history.recentWindow)
	}
	if w := req.RebalanceContext.RecentWindow; w == nil || w.Duration != 10*time.Minute {
		t.Errorf("recentWindow = %v, want 10m", w)
	}
	c := req.RebalanceContext.CurrentPlacements[0].Containers[0]
	if len(c.UsedLongTermPeak) != 1 || c.UsedLongTermPeak.Cpu().String() != "90m" || c.UsedRecentAverage.Cpu().String() != "40m" {
		t.Errorf("container peak = %v recent = %v, want only the cpu ones, 90m and 40m", c.UsedLongTermPeak, c.UsedRecentAverage)
	}
	if want := []types.NamespacedName{{Namespace: "default", Name: "app-a-1"}}; !slices.Equal(history.podsByNode["node-a"], want) {
		t.Errorf("node-a pods asked for = %v, want %v", history.podsByNode["node-a"], want)
	}
	node := req.NodeStats[0].Resources
	if avg := node["cpu"].UsedRecentAverage; avg == nil || *avg != 250 ||
		node["memory"].UsedRecentAverage != nil || node[testGPU].UsedRecentAverage != nil {
		t.Errorf("node-a usedRecentAverage = cpu %v, want 250, and none for memory or GPU (not averaged)", avg)
	}
}

// testDeploymentPod is owned via ReplicaSet by testAppDeployment, the path
// ResolveAppFromPod takes for a real Deployment-managed pod.
func testDeploymentPod() (*corev1.Pod, *appsv1.ReplicaSet) {
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "app-a-rs", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "app-a"}},
		},
	}
	pod := testAppPod("pod-x", "", corev1.PodPending)
	pod.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: rs.Name}}
	return pod, rs
}
