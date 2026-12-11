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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ApplicationKind enumerates the workload kinds an OrchestrationProfile can reference.
type ApplicationKind string

const (
	ApplicationKindDeployment  ApplicationKind = "Deployment"
	ApplicationKindStatefulSet ApplicationKind = "StatefulSet"
	ApplicationKindReplicaSet  ApplicationKind = "ReplicaSet"
	ApplicationKindJob         ApplicationKind = "Job"
)

// Application Reference
type ApplicationReference struct {
	APIVersion string `json:"apiVersion"`
	// +kubebuilder:validation:Enum=Deployment;StatefulSet;ReplicaSet;Job
	Kind      ApplicationKind `json:"kind"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
}

// Placement Awareness
type Awareness struct {
	CPU    bool `json:"cpu,omitempty"`
	Memory bool `json:"memory,omitempty"`
	GPU    bool `json:"gpu,omitempty"`
	Energy bool `json:"energy,omitempty"`
}

// PlacementStrategy enumerates the supported placement strategies.
type PlacementStrategy string

const (
	PlacementStrategyBalanced PlacementStrategy = "Balanced"
	PlacementStrategyPacked   PlacementStrategy = "Packed"
	PlacementStrategySpread   PlacementStrategy = "Spread"
)

// Placement Spec
type PlacementSpec struct {
	// +kubebuilder:validation:Enum=Balanced;Packed;Spread
	Strategy  PlacementStrategy `json:"strategy"`
	Awareness Awareness         `json:"awareness,omitempty"`
}

// TriggerCondition names a rebalancing trigger, as status, history and the decision request show it.
// +kubebuilder:validation:Enum=CPUThreshold;MemoryThreshold;EnergyThreshold;NodeFailure;PeriodicReview
type TriggerCondition string

const (
	TriggerConditionCPUThreshold    TriggerCondition = "CPUThreshold"
	TriggerConditionMemoryThreshold TriggerCondition = "MemoryThreshold"
	TriggerConditionEnergyThreshold TriggerCondition = "EnergyThreshold"
	TriggerConditionNodeFailure     TriggerCondition = "NodeFailure"
	TriggerConditionPeriodicReview  TriggerCondition = "PeriodicReview"
)

// TriggerConditions switches each rebalancing trigger on or off; a field left out is off.
type TriggerConditions struct {
	// cpuThreshold reviews the app when a node running its pods is over the CPU pressure threshold.
	// +optional
	CPUThreshold bool `json:"cpuThreshold,omitempty"`

	// memoryThreshold reviews the app when a node running its pods is over the memory pressure threshold.
	// +optional
	MemoryThreshold bool `json:"memoryThreshold,omitempty"`

	// energyThreshold reviews the app while its EAO holds it, and retries a held pod once energy is there.
	// Needs placement.awareness.energy.
	// +optional
	EnergyThreshold bool `json:"energyThreshold,omitempty"`

	// nodeFailure reviews the app when a node running its pods is not Ready, so its pods move off it.
	// +optional
	NodeFailure bool `json:"nodeFailure,omitempty"`

	// periodicReview reviews the app on every periodic tick, even when nothing else fired.
	// +optional
	PeriodicReview bool `json:"periodicReview,omitempty"`
}

// Enabled lists the triggers switched on, by name; it is the one place a field maps to its TriggerCondition.
func (t TriggerConditions) Enabled() []TriggerCondition {
	fields := []struct {
		on        bool
		condition TriggerCondition
	}{
		{t.CPUThreshold, TriggerConditionCPUThreshold},
		{t.MemoryThreshold, TriggerConditionMemoryThreshold},
		{t.EnergyThreshold, TriggerConditionEnergyThreshold},
		{t.NodeFailure, TriggerConditionNodeFailure},
		{t.PeriodicReview, TriggerConditionPeriodicReview},
	}
	var enabled []TriggerCondition
	for _, f := range fields {
		if f.on {
			enabled = append(enabled, f.condition)
		}
	}
	return enabled
}

// Rebalancing Spec
type RebalancingSpec struct {
	Enabled bool `json:"enabled"`

	// triggerConditions switches each trigger on with true; every supported trigger is a field here.
	// +optional
	TriggerConditions TriggerConditions `json:"triggerConditions,omitempty"`

	CooldownSeconds int  `json:"cooldownSeconds,omitempty"`
	DryRun          bool `json:"dryRun,omitempty"`

	// escalationThreshold is how many consecutive Failed/Deferred decision
	// cycles this workload may have before the rebalance loop escalates and
	// pauses itself. <= 0 uses DefaultEscalationThreshold.
	EscalationThreshold int32 `json:"escalationThreshold,omitempty"`

	// replicasExternallyManaged means something outside this operator owns the replica count; it is never changed.
	// +optional
	ReplicasExternallyManaged bool `json:"replicasExternallyManaged,omitempty"`

	// resourcesExternallyManaged means something outside this operator owns container CPU/memory; they are never changed.
	// +optional
	ResourcesExternallyManaged bool `json:"resourcesExternallyManaged,omitempty"`
}

// OrchestrationProfileSpec defines the desired state of OrchestrationProfile
type OrchestrationProfileSpec struct {
	// applicationRef references the application for which this orchestration profile is defined.
	// Immutable: the profile's status describes this one application for its whole life.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="applicationRef is immutable; create a new OrchestrationProfile for a different application"
	ApplicationRef ApplicationReference `json:"applicationRef"`

	// placement defines the placement strategy and awareness for the application.
	// +required
	Placement PlacementSpec `json:"placement"`

	// rebalancing defines the rebalancing strategy for the application.
	// +optional
	Rebalancing RebalancingSpec `json:"rebalancing,omitempty"`
}

// Pod Status
type PodStatus struct {
	Id        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	NodeName  string `json:"nodeName,omitempty"`
	Status    string `json:"status,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// Placement Status
type PlacementStatus struct {
	Strategy     string      `json:"strategy,omitempty"`
	ObservedPods int         `json:"observedPods,omitempty"`
	ReadyPods    int         `json:"readyPods,omitempty"`
	PendingPods  int         `json:"pendingPods,omitempty"`
	FailedPods   int         `json:"failedPods,omitempty"`
	PodStatuses  []PodStatus `json:"podStatuses,omitempty"`
}

// RebalancingStateType enumerates the states of the rebalance decision
// lifecycle state machine (see the rebalance engine design).
type RebalancingStateType string

const (
	RebalancingStateWatching   RebalancingStateType = "Watching"
	RebalancingStateTriggered  RebalancingStateType = "Triggered"
	RebalancingStateEvaluating RebalancingStateType = "Evaluating"
	RebalancingStateDecided    RebalancingStateType = "Decided"
	RebalancingStateEnacting   RebalancingStateType = "Enacting"
)

// RebalanceOutcome is how a decision cycle ended. Not a CRD enum: only the operator writes it.
type RebalanceOutcome string

const (
	RebalanceOutcomeEnacted   RebalanceOutcome = "Enacted"
	RebalanceOutcomeNoOp      RebalanceOutcome = "NoOp"
	RebalanceOutcomeRejected  RebalanceOutcome = "Rejected"
	RebalanceOutcomeDeferred  RebalanceOutcome = "Deferred"
	RebalanceOutcomeFailed    RebalanceOutcome = "Failed"
	RebalanceOutcomeEscalated RebalanceOutcome = "Escalated"
)

type RebalanceAction string

const (
	RebalanceActionMove            RebalanceAction = "Move"
	RebalanceActionNoOp            RebalanceAction = "NoOp"
	RebalanceActionReject          RebalanceAction = "Reject"
	RebalanceActionDefer           RebalanceAction = "Defer"
	RebalanceActionAdjustReplicas  RebalanceAction = "AdjustReplicas"
	RebalanceActionAdjustResources RebalanceAction = "AdjustResources"
	RebalanceActionEscalate        RebalanceAction = "Escalate"
)

// Rebalancing Status
type RebalancingStatus struct {
	// state is the current position of this workload's decision lifecycle
	// state machine. Empty when no rebalance cycle has ever been triggered.
	// +kubebuilder:validation:Enum=Watching;Triggered;Evaluating;Decided;Enacting
	// +optional
	State RebalancingStateType `json:"state,omitempty"`

	// reason explains why the current state was entered.
	// +optional
	Reason string `json:"reason,omitempty"`

	// decisionId correlates the current cycle with engine logs and Kubernetes Events.
	// +optional
	DecisionID string `json:"decisionId,omitempty"`

	// action is the AI-returned action being processed for the current cycle
	// (e.g. "Move", "NoOp"). Empty before the AI has responded.
	// +optional
	Action RebalanceAction `json:"action,omitempty"`

	// trigger is the trigger condition that started the current cycle.
	// +optional
	Trigger TriggerCondition `json:"trigger,omitempty"`

	// details carries free-form, state-specific context for the current cycle
	// (e.g. target node, improvement score, dry-run marker).
	// +optional
	Details string `json:"details,omitempty"`

	// startedAt is when the current cycle entered Triggered.
	// +optional
	StartedAt metav1.Time `json:"startedAt,omitempty"`

	// lastTransitionAt is when state last changed.
	// +optional
	LastTransitionAt metav1.Time `json:"lastTransitionAt,omitempty"`

	// cooldownUntil blocks new Triggered transitions for this workload until
	// this time has passed.
	// +optional
	CooldownUntil metav1.Time `json:"cooldownUntil,omitempty"`

	// consecutiveFailures counts terminal Failed/Deferred outcomes in a row,
	// reset by any other outcome. Crossing escalationThreshold sets escalated.
	// +optional
	ConsecutiveFailures int32 `json:"consecutiveFailures,omitempty"`

	// escalated, when true, pauses the rebalance loop for this workload
	// entirely until cleared — set when consecutiveFailures crosses
	// escalationThreshold, or when the AI itself returns action "Escalate".
	// Never cleared automatically; see escalatedReason for why it was set.
	// +optional
	Escalated bool `json:"escalated,omitempty"`

	// escalatedReason explains why escalated was set. Only meaningful while
	// escalated is true.
	// +optional
	EscalatedReason string `json:"escalatedReason,omitempty"`

	// history holds recent terminal decisions, newest first, within the history window and size cap.
	// Repeats are merged so they can't push out real actions.
	// +optional
	History []HistoryEntry `json:"history,omitempty"`
}

// HistoryEntry is one terminal decision, or a run of identical ones (count > 1).
type HistoryEntry struct {
	// action has no enum: the AI may return new actions.
	Action  RebalanceAction  `json:"action"`
	Outcome RebalanceOutcome `json:"outcome"`

	// trigger is the condition that started the cycle, so each trigger can read its own tries.
	// +optional
	Trigger TriggerCondition `json:"trigger,omitempty"`

	// reason is a short CamelCase code for where the cycle ended; not an enum, so new codes need no CRD change.
	Reason string `json:"reason"`

	// message is the human-readable detail, truncated to a configured length.
	// +optional
	Message string `json:"message,omitempty"`

	// decidedBy is who answered (e.g. mock, rules, model); empty when no agent was asked.
	// +optional
	DecidedBy string `json:"decidedBy,omitempty"`

	// count is how many identical decisions in a row this entry stands for; unset means 1.
	// +optional
	Count int32 `json:"count,omitempty"`

	// firstAt is when the first of the merged decisions ended; at is the latest.
	// +optional
	FirstAt metav1.Time `json:"firstAt,omitempty"`
	At      metav1.Time `json:"at"`

	// Move facts. newPodName/newPodNode are set whenever a replacement pod appeared.
	// +optional
	PodName string `json:"podName,omitempty"`
	// +optional
	SourceNode string `json:"sourceNode,omitempty"`
	// +optional
	TargetNode string `json:"targetNode,omitempty"`
	// +optional
	NewPodName string `json:"newPodName,omitempty"`
	// +optional
	NewPodNode string `json:"newPodNode,omitempty"`

	// AdjustReplicas facts.
	// +optional
	FromReplicas int32 `json:"fromReplicas,omitempty"`
	// +optional
	ToReplicas int32 `json:"toReplicas,omitempty"`

	// AdjustResources facts.
	// +optional
	Container string `json:"container,omitempty"`
	// +optional
	FromCPU string `json:"fromCpu,omitempty"`
	// +optional
	ToCPU string `json:"toCpu,omitempty"`
	// +optional
	FromMemory string `json:"fromMemory,omitempty"`
	// +optional
	ToMemory string `json:"toMemory,omitempty"`
}

// ProfileStatus enumerates the OrchestrationProfile's overall status values.
// +kubebuilder:validation:Enum=NoPods;Partial;Active;Pending;Degraded;Error
type ProfileStatus string

const (
	ProfileStatusNoPods   ProfileStatus = "NoPods"
	ProfileStatusPartial  ProfileStatus = "Partial"
	ProfileStatusActive   ProfileStatus = "Active"
	ProfileStatusPending  ProfileStatus = "Pending"
	ProfileStatusDegraded ProfileStatus = "Degraded"
	ProfileStatusError    ProfileStatus = "Error"
)

// OrchestrationProfileStatus defines the observed state of OrchestrationProfile.
type OrchestrationProfileStatus struct {
	// status indicates the status of the orchestration profile.
	Status ProfileStatus `json:"status,omitempty"`

	// reason provides additional details when the status is not "Active" (e.g., error messages).
	Reason string `json:"reason,omitempty"`

	// placementStatus provides details about the current placement of the application.
	// +optional
	PlacementStatus PlacementStatus `json:"placementStatus,omitempty"`

	// rebalancingStatus provides details about the current rebalancing state of the application.
	// +optional
	RebalancingStatus RebalancingStatus `json:"rebalancingStatus,omitempty"`
	LastUpdatedTime   metav1.Time       `json:"lastUpdatedTime,omitempty"`

	// observedGeneration is the .metadata.generation last processed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// conditions represent the latest available observations of the profile's state.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// ConditionReady reports the profile's overall readiness, mirroring Status.
const ConditionReady = "Ready"

// ConditionRebalancingEscalated mirrors RebalancingStatus.Escalated.
const ConditionRebalancingEscalated = "RebalancingEscalated"

// ConditionUndeclaredAutoscaler is True while an autoscaler the profile doesn't declare targets the app; information only.
const ConditionUndeclaredAutoscaler = "UndeclaredAutoscaler"

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=op

// OrchestrationProfile is the Schema for the orchestrationprofiles API
type OrchestrationProfile struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of OrchestrationProfile
	// +required
	Spec OrchestrationProfileSpec `json:"spec"`

	// status defines the observed state of OrchestrationProfile
	// +optional
	Status OrchestrationProfileStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// OrchestrationProfileList contains a list of OrchestrationProfile
type OrchestrationProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []OrchestrationProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &OrchestrationProfile{}, &OrchestrationProfileList{})
		return nil
	})
}
