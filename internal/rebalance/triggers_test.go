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

package rebalance

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	placementserver "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/placement-server"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/datasource"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
)

var testEAOGVK = schema.GroupVersionKind{Group: "eas.hiro.io", Version: "v1", Kind: "EnergyAwareOrchestration"}

func testAppRef() orchestrationv1alpha1.ApplicationReference {
	return orchestrationv1alpha1.ApplicationReference{
		Kind: "Deployment", Name: "app-a", Namespace: "default",
	}
}

func testProfileWithConditions(conditions ...orchestrationv1alpha1.TriggerCondition) *orchestrationv1alpha1.OrchestrationProfile {
	var switchedOn orchestrationv1alpha1.TriggerConditions
	for _, c := range conditions {
		switch c {
		case TriggerCPUThreshold:
			switchedOn.CPUThreshold = true
		case TriggerMemoryThreshold:
			switchedOn.MemoryThreshold = true
		case TriggerEnergyThreshold:
			switchedOn.EnergyThreshold = true
		case TriggerNodeFailure:
			switchedOn.NodeFailure = true
		case TriggerPeriodicReview:
			switchedOn.PeriodicReview = true
		default:
			panic("testProfileWithConditions: no field for trigger " + string(c))
		}
	}
	return &orchestrationv1alpha1.OrchestrationProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "profile-a"},
		Spec: orchestrationv1alpha1.OrchestrationProfileSpec{
			ApplicationRef: testAppRef(),
			Placement:      orchestrationv1alpha1.PlacementSpec{Strategy: "Balanced"},
			Rebalancing: orchestrationv1alpha1.RebalancingSpec{
				Enabled:           true,
				TriggerConditions: switchedOn,
			},
		},
	}
}

// testDeployment creates a Deployment matching testAppRef with a selector
// that testPod's labels satisfy.
func testDeployment() *appsv1.Deployment {
	labels := map[string]string{"app": "app-a"}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "app-a", Namespace: "default"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
		},
	}
}

func testPod(name, nodeName string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default",
			Labels: map[string]string{"app": "app-a"},
		},
		Spec:   corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// unschedulablePod is a Pending pod kube-scheduler turned away with this message.
func unschedulablePod(name, message string) *corev1.Pod {
	pod := testPod(name, "", corev1.PodPending)
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: message,
	}}
	return pod
}

// energyHeldPod is a pod the energy gate turned away.
func energyHeldPod(name string) *corev1.Pod {
	return unschedulablePod(name, "0/3 nodes are available: 3 HIROScore: "+placement.EnergyGateReasonPrefix+"no energy.")
}

func testEAO(action, reason string, sufficient *bool) *unstructured.Unstructured {
	eao := &unstructured.Unstructured{}
	eao.SetGroupVersionKind(testEAOGVK)
	eao.SetName("eao-a")
	eao.SetNamespace("default")
	_ = unstructured.SetNestedMap(eao.Object, map[string]any{
		"name": "app-a", "namespace": "default", "kind": "Deployment",
	}, "spec", "applicationRef")
	decision := map[string]any{"action": action, "reason": reason}
	_ = unstructured.SetNestedMap(eao.Object, decision, "status", "decision")
	if sufficient != nil {
		_ = unstructured.SetNestedField(eao.Object, *sufficient, "status", "energyMetrics", "sufficient")
	}
	return eao
}

// heldEAO is a Scheduled EAO with no energy now whose slot starts at slotStart: a Hold while it's ahead.
func heldEAO(reason string, slotStart time.Time) *unstructured.Unstructured {
	eao := testEAO("Scheduled", reason, new(false))
	_ = unstructured.SetNestedField(eao.Object, slotStart.UTC().Format(time.RFC3339),
		"status", "decision", "scheduledSlot", "slotStart")
	return eao
}

// newTestTriggerEvaluator builds a TriggerEvaluator wired to a fake client
// seeded with the given objects and a fake metrics clientset with no
// NodeMetrics registered (CPU/Memory checks soft-fail to "no match" unless
// a test constructs its own pressure evaluator).
func newTestTriggerEvaluator(t *testing.T, objs ...client.Object) *TriggerEvaluator {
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
	// Register the EAO GVK (and its List kind) so the fake client can serve
	// unstructured List calls for it — in a real cluster this is whatever
	// CRD is installed; here there's no CRD, so the scheme has to know it.
	scheme.AddKnownTypeWithName(testEAOGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(
		schema.GroupVersionKind{Group: testEAOGVK.Group, Version: testEAOGVK.Version, Kind: testEAOGVK.Kind + "List"},
		&unstructured.UnstructuredList{},
	)

	builder := fake.NewClientBuilder().WithScheme(scheme)
	if len(objs) > 0 {
		builder = builder.WithObjects(objs...)
	}
	c := builder.Build()

	liveUsage := datasource.MetricsServer{Client: metricsfake.NewSimpleClientset()} //nolint:staticcheck // see pressure_test.go
	pressure := NewNodePressureEvaluator(c, liveUsage, 0.90)
	return NewTriggerEvaluator(c, placementserver.NewEAOSettings(testEAOGVK), pressure, DefaultMinPendingPodAge)
}

func TestTriggerEvaluator_EnergyHold(t *testing.T) {
	profile := testEnergyTriggerProfile()
	eao := heldEAO("optional: scheduled for a later slot", time.Now().Add(time.Hour))
	evaluator := newTestTriggerEvaluator(t, testDeployment(), eao)

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerEnergyThreshold {
		t.Fatalf("matched=%v condition=%q, want true/%q", matched, result.Condition, TriggerEnergyThreshold)
	}
	if !strings.Contains(result.Reason, "optional: scheduled for a later slot; held until ") {
		t.Errorf("reason = %q, want the EAO's reason and when the hold ends", result.Reason)
	}
	if result.BypassAction != "" {
		t.Errorf("BypassAction = %q, want empty — a hold is a genuine problem signal, needs AI", result.BypassAction)
	}
}

func TestTriggerEvaluator_EnergyDelayed(t *testing.T) {
	profile := testEnergyTriggerProfile()
	eao := testEAO("Delayed", "waiting for cheaper slot", nil)
	evaluator := newTestTriggerEvaluator(t, testDeployment(), eao)

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerEnergyThreshold {
		t.Fatalf("matched=%v condition=%q, want true/%q", matched, result.Condition, TriggerEnergyThreshold)
	}
	if result.BypassAction != "" {
		t.Errorf("BypassAction = %q, want empty — Delayed is a genuine problem signal, needs AI", result.BypassAction)
	}
}

func TestTriggerEvaluator_EnergyVerdicts(t *testing.T) {
	pending := func() *corev1.Pod { return energyHeldPod("app-a-pending") }
	cases := []struct {
		name        string
		eao         *unstructured.Unstructured
		holdActions []string // nil keeps the default mapping
		wantMatch   bool
		wantBypass  string
	}{
		{name: "slot ahead: the pending pod is not retried early",
			eao: heldEAO("", time.Now().Add(time.Hour)), wantMatch: true},
		{name: "slot started: the pending pod is retried",
			eao: heldEAO("", time.Now().Add(-time.Minute)), wantMatch: true, wantBypass: ActionRetryPendingSchedule},
		{name: "Waiting is an EAO failure, not an energy signal",
			eao: testEAO("Waiting", "eao failed", new(false))},
		{name: "DeployImmediately runs even when sufficient is false",
			eao: testEAO("DeployImmediately", "", new(false)), wantMatch: true, wantBypass: ActionRetryPendingSchedule},
		{name: "a renamed hold action is a setting change",
			eao: testEAO("Paused", "", nil), holdActions: []string{"Paused"}, wantMatch: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			evaluator := newTestTriggerEvaluator(t, testDeployment(), tc.eao, pending())
			if tc.holdActions != nil {
				evaluator.eaoSettings.VerdictConfig.HoldActions = tc.holdActions
			}
			matched, result, err := evaluator.Evaluate(context.Background(), testEnergyTriggerProfile())
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if matched != tc.wantMatch || result.BypassAction != tc.wantBypass {
				t.Errorf("matched=%v bypass=%q, want %v/%q", matched, result.BypassAction, tc.wantMatch, tc.wantBypass)
			}
		})
	}
}

func TestTriggerEvaluator_EnergyAwarenessOffNoMatch(t *testing.T) {
	cases := map[string]*unstructured.Unstructured{
		"hold":                  heldEAO("", time.Now().Add(time.Hour)),
		"run now with held pod": testEAO("DeployImmediately", "", new(true)),
	}
	for name, eao := range cases {
		t.Run(name, func(t *testing.T) {
			evaluator := newTestTriggerEvaluator(t, testDeployment(), eao, energyHeldPod("app-a-pending"))

			matched, _, err := evaluator.Evaluate(context.Background(), testProfileWithConditions(TriggerEnergyThreshold))
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if matched {
				t.Error("matched = true, want false — energy awareness is off")
			}
		})
	}
}

func TestTriggerEvaluator_EnergyWindowReachedWithPendingPod(t *testing.T) {
	profile := testEnergyTriggerProfile()
	eao := testEAO("DeployImmediately", "", new(true))
	pending := energyHeldPod("app-a-pending")
	evaluator := newTestTriggerEvaluator(t, testDeployment(), eao, pending)

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerEnergyThreshold {
		t.Fatalf("matched=%v condition=%q, want true/%q", matched, result.Condition, TriggerEnergyThreshold)
	}
	if result.Reason == "" {
		t.Error("expected non-empty reason")
	}
	if result.BypassAction != ActionRetryPendingSchedule {
		t.Errorf("BypassAction = %q, want %q — no AI consultation needed for a pending-pod retry",
			result.BypassAction, ActionRetryPendingSchedule)
	}
}

// A replacement must get a chance to schedule first: without the age floor, retries live-locked in a tight loop.
func TestTriggerEvaluator_FreshPendingPodNotYetRetryEligible(t *testing.T) {
	profile := testEnergyTriggerProfile()
	eao := testEAO("DeployImmediately", "", new(true))
	pending := energyHeldPod("app-a-pending")
	pending.CreationTimestamp = metav1.NewTime(time.Now())
	evaluator := newTestTriggerEvaluator(t, testDeployment(), eao, pending)

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if matched {
		t.Error("matched = true, want false — a pod younger than the minimum age should not retry yet")
	}
}

// TestTriggerEvaluator_ScheduledPendingPodNotRetryEligible covers a second
// live-observed regression: a pod that's Pending but already has a
// NodeName (scheduled, just hasn't started its container yet — ordinary
// startup latency, unrelated to the energy gate) must not match, or the
// bypass fires repeatedly and unproductively (cooldown-exempt) until the pod
// leaves Pending on its own.
func TestTriggerEvaluator_ScheduledPendingPodNotRetryEligible(t *testing.T) {
	profile := testEnergyTriggerProfile()
	eao := testEAO("DeployImmediately", "", new(true))
	pending := testPod("app-a-pending", "node-a", corev1.PodPending)
	evaluator := newTestTriggerEvaluator(t, testDeployment(), eao, pending)

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if matched {
		t.Error("matched = true, want false — a Pending pod that's already scheduled isn't retry-eligible")
	}
}

// A pod the gate didn't hold is left to kube-scheduler: deleting it would only loop, as its replacement stays stuck too.
func TestTriggerEvaluator_PodNotHeldByGateNotRetried(t *testing.T) {
	cases := map[string]*corev1.Pod{
		"stuck on resources":   unschedulablePod("app-a-pending", "0/3 nodes are available: 3 Insufficient cpu."),
		"not tried yet":        testPod("app-a-pending", "", corev1.PodPending),
		"mentions energy only": unschedulablePod("app-a-pending", "0/3 nodes are available: 3 low energy label."),
	}
	for name, pod := range cases {
		t.Run(name, func(t *testing.T) {
			eao := testEAO("DeployImmediately", "", new(true))
			evaluator := newTestTriggerEvaluator(t, testDeployment(), eao, pod)

			matched, _, err := evaluator.Evaluate(context.Background(), testEnergyTriggerProfile())
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if matched {
				t.Error("matched = true, want false — only a pod the gate held is retried")
			}
		})
	}
}

func TestTriggerEvaluator_EnergyOKNoPendingPod(t *testing.T) {
	profile := testEnergyTriggerProfile()
	eao := testEAO("DeployImmediately", "", new(true))
	running := testPod("app-a-1", "node-a", corev1.PodRunning)
	evaluator := newTestTriggerEvaluator(t, testDeployment(), eao, running)

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if matched {
		t.Error("matched = true, want false when energy is fine and nothing is pending")
	}
}

func TestTriggerEvaluator_EAOUnavailableSoftFails(t *testing.T) {
	profile := testEnergyTriggerProfile()
	evaluator := newTestTriggerEvaluator(t, testDeployment()) // no EAO seeded

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate should soft-fail, not error: %v", err)
	}
	if matched {
		t.Error("matched = true, want false when no EAO exists for the app")
	}
}

func TestTriggerEvaluator_NodeFailure(t *testing.T) {
	profile := testProfileWithConditions(TriggerNodeFailure)
	pod := testPod("app-a-1", "node-a", corev1.PodRunning)
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
			},
		},
	}
	evaluator := newTestTriggerEvaluator(t, testDeployment(), pod, node)

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerNodeFailure {
		t.Fatalf("matched=%v condition=%q, want true/%q", matched, result.Condition, TriggerNodeFailure)
	}
	if result.Reason == "" {
		t.Error("expected non-empty reason")
	}
}

func TestTriggerEvaluator_NodeFailureIgnoresTerminatingPod(t *testing.T) {
	profile := testProfileWithConditions(TriggerNodeFailure)
	pod := testPod("app-a-1", "node-a", corev1.PodRunning)
	pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	pod.Finalizers = []string{"test/keep"} // the fake client needs one to hold a deleting object
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionUnknown},
			},
		},
	}
	evaluator := newTestTriggerEvaluator(t, testDeployment(), pod, node)

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if matched {
		t.Error("matched = true, want false: the only pod on the dead node is already being deleted")
	}
}

// notReadySince is a node that went NotReady at since.
func notReadySince(name string, since time.Time) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: metav1.NewTime(since),
		}}},
	}
}

func TestTriggerEvaluator_NodeHealthyNoMatch(t *testing.T) {
	profile := testProfileWithConditions(TriggerNodeFailure)
	pod := testPod("app-a-1", "node-a", corev1.PodRunning)
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
	}
	evaluator := newTestTriggerEvaluator(t, testDeployment(), pod, node)

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if matched {
		t.Error("matched = true, want false when node is Ready")
	}
}

func TestTriggerEvaluator_PeriodicReview(t *testing.T) {
	profile := testProfileWithConditions(TriggerPeriodicReview)
	evaluator := newTestTriggerEvaluator(t, testDeployment())

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerPeriodicReview {
		t.Fatalf("matched=%v condition=%q, want true/%q", matched, result.Condition, TriggerPeriodicReview)
	}
}

func TestTriggerEvaluator_NoConditionsDeclaredNoMatch(t *testing.T) {
	profile := testProfileWithConditions() // none declared
	evaluator := newTestTriggerEvaluator(t, testDeployment())

	matched, _, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if matched {
		t.Error("matched = true, want false when no trigger conditions are declared")
	}
}

func TestTriggerEvaluator_FirstMatchWins(t *testing.T) {
	// NodeFailure declared before PeriodicReview; NodeFailure doesn't match
	// (node healthy) so PeriodicReview (always true) should be the one returned.
	profile := testProfileWithConditions(TriggerNodeFailure, TriggerPeriodicReview)
	pod := testPod("app-a-1", "node-a", corev1.PodRunning)
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
		},
	}
	evaluator := newTestTriggerEvaluator(t, testDeployment(), pod, node)

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerPeriodicReview {
		t.Fatalf("matched=%v condition=%q, want true/%q (NodeFailure shouldn't match, PeriodicReview should)",
			matched, result.Condition, TriggerPeriodicReview)
	}
}

// PeriodicReview declared first must not hide a real problem: the triggers list decides the order, not the profile.
func TestTriggerEvaluator_PriorityBeatsDeclaredOrder(t *testing.T) {
	profile := testProfileWithConditions(TriggerPeriodicReview, TriggerNodeFailure)
	pod := testPod("app-a-1", "node-b", corev1.PodRunning)
	evaluator := newTestTriggerEvaluator(t, testDeployment(), pod, notReadySince("node-b", time.Now().Add(-time.Minute)))

	matched, result, err := evaluator.Evaluate(context.Background(), profile)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !matched || result.Condition != TriggerNodeFailure {
		t.Fatalf("matched=%v condition=%q, want true/%q despite PeriodicReview being declared first",
			matched, result.Condition, TriggerNodeFailure)
	}
}
