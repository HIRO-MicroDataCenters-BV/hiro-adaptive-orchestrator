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
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/observability/metrics"
	placementserver "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/internal/placement-server"
)

// actionDispatcher carries a successful AI response the rest of the way to a
// terminal transition (directly, or via Decided/Enacting for actions that
// need to do something first). Registered per orchestrationv1alpha1.RebalanceAction
// in actionDispatchers rather than switched on inline in dispatchDecision, so
// a future action is a new map entry, not a change to dispatchDecision itself.
type actionDispatcher func(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
)

// actionDispatchers is the action -> dispatcher registry consulted by
// dispatchDecision. An action with no entry here is handled defensively —
// see dispatchDecision.
var actionDispatchers = map[orchestrationv1alpha1.RebalanceAction]actionDispatcher{
	orchestrationv1alpha1.RebalanceActionNoOp:            dispatchNoOp,
	orchestrationv1alpha1.RebalanceActionReject:          dispatchReject,
	orchestrationv1alpha1.RebalanceActionDefer:           dispatchDefer,
	orchestrationv1alpha1.RebalanceActionMove:            dispatchMove,
	orchestrationv1alpha1.RebalanceActionAdjustReplicas:  dispatchScale,
	orchestrationv1alpha1.RebalanceActionAdjustResources: dispatchResource,
	orchestrationv1alpha1.RebalanceActionEscalate:        dispatchEscalate,
}

// dispatchDecision applies actionDispatchers to a successful AI response. An
// action with no registered dispatcher — genuinely unrecognized, not one of
// the values above — is treated as a processing error rather than guessed
// at: Watching + Outcome Failed, same as enact's default case for an
// unknown bypass action.
func (r *Reconciler) dispatchDecision(
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
) {
	logger := logf.FromContext(ctx)
	cooldown := time.Duration(profile.Spec.Rebalancing.CooldownSeconds) * time.Second

	dispatch, ok := actionDispatchers[resp.Action]
	if !ok {
		reason := fmt.Sprintf("no dispatcher for action %q: %s", resp.Action, resp.Reason)
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Outcome: OutcomeFailed, Cooldown: cooldown, Reason: ReasonUnknownAction}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Failed, no dispatcher) failed", "profile", profile.Name)
		}
		return
	}
	dispatch(r, ctx, key, profile, resp, cooldown)
}

// dispatchNoOp exits Evaluating straight to Watching — NoOp needs no
// enactor, so it skips Decided/Enacting entirely (both are valid direct
// exits from Evaluating in validTransitions).
func dispatchNoOp(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeNoOp, Cooldown: cooldown, Reason: ReasonNoChange}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (NoOp) failed", "profile", profile.Name)
	}
}

// dispatchReject mirrors dispatchNoOp — the AI actively chose not to act
// (as opposed to NoOp's "nothing needs to change"), so this just records
// that as outcome Rejected instead of falling through to the generic
// no-dispatcher Failed path, which would misreport a deliberate decision as
// a processing error.
func dispatchReject(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown, Reason: ReasonRejectedByAI}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (Rejected) failed", "profile", profile.Name)
	}
}

// dispatchDefer mirrors dispatchNoOp — the AI chose to defer rather than
// act now (as opposed to Reject's "not a good idea at all"), so this
// records that as outcome Deferred instead of falling through to the
// generic no-dispatcher Failed path.
func dispatchDefer(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeDeferred, Cooldown: cooldown, Reason: ReasonDeferredByAI}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (Deferred) failed", "profile", profile.Name)
	}
}

// dispatchEscalate mirrors dispatchNoOp — the AI itself decided this needs a
// human rather than a repeated-failure count crossing the threshold on its
// own (see StateWriter.Transition's escalation promotion). Either path ends
// up recorded the same way: outcome Escalated, which Transition also uses to
// set the persistent, non-self-clearing Escalated flag that pauses this
// profile's rebalance loop until a human clears it (see Reconciler.Reconcile).
func dispatchEscalate(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeEscalated, Cooldown: cooldown, Reason: ReasonEscalatedByAI}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (Escalated) failed", "profile", profile.Name)
	}
}

// dispatchMove applies the improvement-threshold guardrail, and for an
// accepted recommendation drives Decided -> Enacting -> the Move enactor ->
// Watching. A recommendation below threshold, or missing the fields Move
// needs, exits straight to Watching without ever reaching Decided — only an
// accepted, well-formed Move goes through the enactor.
func dispatchMove(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	metrics.RebalanceImprovementScore.WithLabelValues(string(resp.Action)).Observe(resp.Improvement)

	threshold := r.ImprovementThreshold
	if threshold <= 0 {
		threshold = DefaultImprovementThreshold
	}
	if resp.Improvement < threshold {
		reason := fmt.Sprintf("improvement %.2f below threshold %.2f: %s", resp.Improvement, threshold, resp.Reason)
		metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailThreshold).Inc()
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
				Reason: ReasonBelowThreshold, Change: proposedMove(resp)}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Rejected) failed", "profile", profile.Name)
		}
		return
	}

	if resp.PodName == "" || resp.TargetNode == "" {
		reason := fmt.Sprintf("Move response missing podName/targetNode: %s", resp.Reason)
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonMalformedResponse}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Failed, malformed Move) failed", "profile", profile.Name)
		}
		return
	}

	// Last safety net: never pin a replacement pod to a node it can't run on.
	if why := r.unusableTarget(ctx, resp.TargetNode); why != "" {
		reason := fmt.Sprintf("target node %s %s: %s", resp.TargetNode, why, resp.Reason)
		metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailTarget).Inc()
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
				Reason: ReasonUnusableTarget, Change: proposedMove(resp)}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Rejected, unusable target) failed", "profile", profile.Name)
		}
		return
	}

	if r.rejectIfEnergyHeld(ctx, key, profile, resp, cooldown, proposedMove(resp)) {
		return
	}

	details := fmt.Sprintf("podName=%s targetNode=%s improvement=%.2f", resp.PodName, resp.TargetNode, resp.Improvement)
	decided, err := r.Writer.Transition(ctx, key, StateDecided, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Details: details})
	if err != nil {
		logger.Error(err, "rebalance: dispatch transition to Decided failed", "profile", profile.Name)
		return
	}

	if profile.Spec.Rebalancing.DryRun {
		dispatchMoveDryRun(r, ctx, key, profile, resp, cooldown)
		return
	}

	// Cluster-wide throttle: an accepted Move sits in Decided — visible in
	// status, not yet disruptive — until a rate-limit token is available.
	// This is a single limiter shared by every profile (see MoveRateLimiter's
	// doc comment), so it bounds the fleet's total eviction rate regardless
	// of how many individually-cooled-down profiles want to act at once.
	rateWaitTimeout := r.MoveRateWaitTimeout
	if rateWaitTimeout <= 0 {
		rateWaitTimeout = DefaultMoveRateWaitTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, rateWaitTimeout)
	err = r.MoveRateLimiter.Wait(waitCtx)
	cancel()
	if err != nil {
		// Deliberately NOT applying cooldown here, unlike every other Failed
		// exit in this file: the profile didn't lose on its merits, it lost a
		// scheduling race against other profiles' Moves. cooldownSeconds can
		// be minutes; the limiter's own budget refills in seconds, so the
		// normal cooldown would leave a still-valid Move idle long after
		// capacity actually freed up. Safe to skip: the very next reconcile
		// this status write triggers calls Wait() again, and Wait() itself
		// blocks (up to MoveRateWaitTimeout) before failing — that blocking
		// IS the pacing, so there's no risk of the sub-second self-triggering
		// loop a missing cooldown caused elsewhere (see DefaultMinPendingPodAge's
		// doc comment in triggers.go). MoveRateWaitTimeout defaults generously
		// (see its doc comment) specifically so this path is rarely taken at
		// all — most waits succeed within the original call, without ever
		// needing a second AI consultation.
		reason := fmt.Sprintf("cluster-wide move rate limit: %v", err)
		metrics.RebalanceRateLimitExhaustedTotal.WithLabelValues(string(resp.Action)).Inc()
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed,
				Reason: ReasonRateLimited, Change: proposedMove(resp)}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, rate limit) failed", "profile", profile.Name)
		}
		return
	}

	if _, err := r.Writer.Transition(ctx, key, StateEnacting,
		fmt.Sprintf("enacting move of %s to %s", resp.PodName, resp.TargetNode),
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Enacting failed", "profile", profile.Name)
		return
	}

	result, err := moveEnactor(ctx, r.Client, r.DecisionStore, r.Evaluator.eaoSettings, profile,
		resp.PodName, resp.TargetNode, resp.Reason, decided.DecisionID, r.MoveActionTimeout)
	if err != nil {
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, err.Error(),
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonEnactFailed, Change: proposedMove(resp)}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, move enactor error) failed", "profile", profile.Name)
		}
		return
	}

	if _, err := r.Writer.Transition(ctx, key, StateWatching, result.reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: result.outcome, Cooldown: cooldown,
			Reason: result.cause, Change: result.change}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching failed",
			"profile", profile.Name, "outcome", result.outcome)
	}
}

// rolloutCause codes the outcome of a scale/resize wait: done, energy gate closed, or timed out.
func rolloutCause(outcome orchestrationv1alpha1.RebalanceOutcome, done HistoryReason) HistoryReason {
	switch outcome {
	case OutcomeEnacted:
		return done
	case OutcomeDeferred:
		return ReasonEnergyGateClosed
	default:
		return ReasonTimeout
	}
}

// proposedMove is the Move the AI proposed, for history entries of Moves that never ran.
func proposedMove(resp *placementserver.RebalanceDecisionResponse) orchestrationv1alpha1.HistoryEntry {
	return orchestrationv1alpha1.HistoryEntry{PodName: resp.PodName, TargetNode: resp.TargetNode}
}

// unusableTarget says why a Move can't land on nodeName (missing, NotReady, cordoned), or "" if it can.
func (r *Reconciler) unusableTarget(ctx context.Context, nodeName string) string {
	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return "does not exist"
		}
		return fmt.Sprintf("could not be read (%v)", err)
	}
	if node.Spec.Unschedulable {
		return "is cordoned"
	}
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
			return ""
		}
	}
	return "is not Ready"
}

// dispatchMoveDryRun completes a Move that already cleared every guardrail
// but is running with spec.rebalancing.dryRun: true: Decided -> Enacting ->
// Watching, without calling moveEnactor or waiting on the cluster-wide rate
// limiter — nothing is actually evicted, so nothing should compete for real
// eviction capacity, and there's no real outcome to poll for.
func dispatchMoveDryRun(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)

	// Dry-run observes the score too, so running in dry-run still produces
	// improvement data to judge the AI by.
	metrics.RebalanceImprovementScore.WithLabelValues(string(resp.Action)).Observe(resp.Improvement)

	if _, err := r.Writer.Transition(ctx, key, StateEnacting,
		fmt.Sprintf("dry-run: would enact move of %s to %s", resp.PodName, resp.TargetNode),
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Enacting (dry-run) failed", "profile", profile.Name)
		return
	}

	details := fmt.Sprintf("[dry-run] would move %s to %s (improvement=%.2f): %s",
		resp.PodName, resp.TargetNode, resp.Improvement, resp.Reason)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, "dry-run: no side effects applied",
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeEnacted, Details: details, Cooldown: cooldown,
			SkipHistory: true}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (dry-run Enacted) failed", "profile", profile.Name)
	}
}

// deferExternallyManaged ends the cycle Deferred because the profile marks dimension as externally managed.
func (r *Reconciler) deferExternallyManaged(
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
	dimension string,
) {
	reason := fmt.Sprintf("%s are externally managed (spec.rebalancing): not changing them", dimension)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeDeferred, Cooldown: cooldown,
			Reason: ReasonExternallyManaged}); err != nil {
		logf.FromContext(ctx).Error(err, "rebalance: dispatch transition to Watching (Deferred, autoscaler-managed) failed",
			"profile", profile.Name, "dimension", dimension)
	}
}

// rejectIfEnergyHeld ends the cycle if the action would remove running pods whose replacements the gate would hold.
func (r *Reconciler) rejectIfEnergyHeld(
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
	change orchestrationv1alpha1.HistoryEntry,
) bool {
	hold := energyGateHold(ctx, r.Client, r.Evaluator.eaoSettings, profile)
	if hold == "" {
		return false
	}
	reason := fmt.Sprintf("%s: %s", hold, resp.Reason)
	metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailEnergy).Inc()
	// Rejected, not Deferred: a long hold is normal and must not build up to an escalation.
	if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
			Reason: ReasonEnergyGateClosed, Change: change}); err != nil {
		logf.FromContext(ctx).Error(err, "rebalance: dispatch transition to Watching (Rejected, energy gate closed) failed",
			"profile", profile.Name)
	}
	return true
}

// dispatchScale applies the same improvement-threshold guardrail as Move,
// then defers entirely if the profile marks replicas externally managed,
// then a replica-bounds guardrail (an existing
// HorizontalPodAutoscaler on the workload wins over the package/env
// defaults), and for an accepted recommendation drives Decided -> Enacting ->
// scaleEnactor -> Watching. Unlike Move, AdjustReplicas isn't gated by any
// cluster-wide rate limiter or DecisionStore — scaling a Deployment/
// StatefulSet's replica count doesn't disrupt a specific running pod the way
// an eviction does.
func dispatchScale(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	metrics.RebalanceImprovementScore.WithLabelValues(string(resp.Action)).Observe(resp.Improvement)
	change := orchestrationv1alpha1.HistoryEntry{
		FromReplicas: workloadReplicas(ctx, r.Client, profile.Spec.ApplicationRef),
		ToReplicas:   resp.TargetReplicas,
	}

	threshold := r.ImprovementThreshold
	if threshold <= 0 {
		threshold = DefaultImprovementThreshold
	}
	if resp.Improvement < threshold {
		reason := fmt.Sprintf("improvement %.2f below threshold %.2f: %s", resp.Improvement, threshold, resp.Reason)
		metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailThreshold).Inc()
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
				Reason: ReasonBelowThreshold, Change: change}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Rejected) failed", "profile", profile.Name)
		}
		return
	}

	if resp.TargetReplicas <= 0 {
		reason := fmt.Sprintf("AdjustReplicas response missing/invalid targetReplicas: %s", resp.Reason)
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonMalformedResponse}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Failed, malformed AdjustReplicas) failed", "profile", profile.Name)
		}
		return
	}

	if profile.Spec.Rebalancing.ReplicasExternallyManaged {
		r.deferExternallyManaged(ctx, key, profile, resp, cooldown, "replicas")
		return
	}

	bounds := resolveReplicaBounds(ctx, r.Client, profile, r.MinReplicas, r.MaxReplicas)

	if resp.TargetReplicas < bounds.Min || resp.TargetReplicas > bounds.Max {
		reason := fmt.Sprintf("targetReplicas %d outside [%d, %d] (%s): %s",
			resp.TargetReplicas, bounds.Min, bounds.Max, bounds.Source, resp.Reason)
		metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailBounds).Inc()
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
				Reason: ReasonOutOfBounds, Change: change}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Rejected, out of bounds) failed", "profile", profile.Name)
		}
		return
	}

	details := fmt.Sprintf("targetReplicas=%d improvement=%.2f bounds=[%d,%d] (%s)",
		resp.TargetReplicas, resp.Improvement, bounds.Min, bounds.Max, bounds.Source)
	if _, err := r.Writer.Transition(ctx, key, StateDecided, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Details: details}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Decided failed", "profile", profile.Name)
		return
	}

	if profile.Spec.Rebalancing.DryRun {
		dispatchScaleDryRun(r, ctx, key, profile, resp, cooldown)
		return
	}

	if _, err := r.Writer.Transition(ctx, key, StateEnacting,
		fmt.Sprintf("enacting scale to %d replicas", resp.TargetReplicas),
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Enacting failed", "profile", profile.Name)
		return
	}

	result, err := scaleEnactor(ctx, r.Client, r.Evaluator.eaoSettings, profile,
		resp.TargetReplicas, resp.Reason, r.ScaleActionTimeout)
	if err != nil {
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, err.Error(),
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonEnactFailed, Change: change}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, scale enactor error) failed", "profile", profile.Name)
		}
		return
	}

	if _, err := r.Writer.Transition(ctx, key, StateWatching, result.reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: result.outcome, Cooldown: cooldown,
			Reason: rolloutCause(result.outcome, ReasonScaled), Change: change}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching failed",
			"profile", profile.Name, "outcome", result.outcome)
	}
}

// dispatchScaleDryRun mirrors dispatchMoveDryRun: Decided -> Enacting ->
// Watching(Enacted), without ever calling scaleEnactor — no Spec.Replicas
// patch, so nothing to poll for either.
func dispatchScaleDryRun(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)

	metrics.RebalanceImprovementScore.WithLabelValues(string(resp.Action)).Observe(resp.Improvement)

	if _, err := r.Writer.Transition(ctx, key, StateEnacting,
		fmt.Sprintf("dry-run: would enact scale to %d replicas", resp.TargetReplicas),
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Enacting (dry-run) failed", "profile", profile.Name)
		return
	}

	details := fmt.Sprintf("[dry-run] would scale to %d replicas (improvement=%.2f): %s",
		resp.TargetReplicas, resp.Improvement, resp.Reason)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, "dry-run: no side effects applied",
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeEnacted, Details: details, Cooldown: cooldown,
			SkipHistory: true}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (dry-run Enacted) failed", "profile", profile.Name)
	}
}

// dispatchResource applies the same improvement-threshold guardrail as
// Move/Scale, then a CPU/Memory bounds guardrail (env-var/default bounds —
// see resourceEnactor's doc comment on why no cluster object like an HPA is
// consulted here), and for an accepted recommendation drives
// Decided -> Enacting -> resourceEnactor -> Watching. Like AdjustReplicas, not
// gated by any cluster-wide rate limiter or DecisionStore.
func dispatchResource(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)
	metrics.RebalanceImprovementScore.WithLabelValues(string(resp.Action)).Observe(resp.Improvement)
	change := orchestrationv1alpha1.HistoryEntry{
		Container: resp.ContainerName, ToCPU: resp.TargetCPU, ToMemory: resp.TargetMemory,
	}

	threshold := r.ImprovementThreshold
	if threshold <= 0 {
		threshold = DefaultImprovementThreshold
	}
	if resp.Improvement < threshold {
		reason := fmt.Sprintf("improvement %.2f below threshold %.2f: %s", resp.Improvement, threshold, resp.Reason)
		metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailThreshold).Inc()
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
				Reason: ReasonBelowThreshold, Change: change}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Rejected) failed", "profile", profile.Name)
		}
		return
	}

	if resp.ContainerName == "" || (resp.TargetCPU == "" && resp.TargetMemory == "") {
		reason := fmt.Sprintf("AdjustResources response missing containerName and/or targetCpu/targetMemory: %s", resp.Reason)
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonMalformedResponse}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Failed, malformed AdjustResources) failed", "profile", profile.Name)
		}
		return
	}

	if profile.Spec.Rebalancing.ResourcesExternallyManaged {
		r.deferExternallyManaged(ctx, key, profile, resp, cooldown, "resources")
		return
	}

	targetCPU, targetMemory, err := parseTargetResources(resp.TargetCPU, resp.TargetMemory)
	if err != nil {
		reason := fmt.Sprintf("AdjustResources response has an invalid quantity: %v: %s", err, resp.Reason)
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonMalformedResponse, Change: change}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, unparsable AdjustResources) failed", "profile", profile.Name)
		}
		return
	}

	state, err := resolveResourceState(ctx, r.Client, profile, resp.ContainerName)
	if err != nil {
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, err.Error(),
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonEnactFailed, Change: change}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, resolving resource state) failed", "profile", profile.Name)
		}
		return
	}
	change.FromCPU, change.FromMemory = state.CPU, state.Memory
	if !state.Found {
		reason := fmt.Sprintf("container %q not found in workload template: %s", resp.ContainerName, resp.Reason)
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonMalformedResponse, Change: change}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, container not found) failed", "profile", profile.Name)
		}
		return
	}
	if !state.HasExistingLimits {
		reason := fmt.Sprintf("container %q has no existing CPU/Memory requests or limits — already scales elastically, deferring rather than imposing new constraints", resp.ContainerName)
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeDeferred, Cooldown: cooldown,
				Reason: ReasonUnsupported, Change: change}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Deferred, no existing resources) failed", "profile", profile.Name)
		}
		return
	}

	bounds := r.resourceBounds()
	if reason, ok := bounds.check(targetCPU, targetMemory); !ok {
		reason = fmt.Sprintf("%s: %s", reason, resp.Reason)
		metrics.RebalanceGuardrailRejectionsTotal.WithLabelValues(string(resp.Action), metrics.GuardrailBounds).Inc()
		if _, err := r.Writer.Transition(ctx, key, StateWatching, reason,
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeRejected, Cooldown: cooldown,
				Reason: ReasonOutOfBounds, Change: change}); err != nil {
			logger.Error(err, "rebalance: dispatch transition to Watching (Rejected, out of bounds) failed", "profile", profile.Name)
		}
		return
	}

	// The template patch below starts a rollout, whatever an in-place resize manages.
	if r.rejectIfEnergyHeld(ctx, key, profile, resp, cooldown, change) {
		return
	}

	details := fmt.Sprintf("container=%s targetCpu=%s targetMemory=%s improvement=%.2f",
		resp.ContainerName, resp.TargetCPU, resp.TargetMemory, resp.Improvement)
	if _, err := r.Writer.Transition(ctx, key, StateDecided, resp.Reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Details: details}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Decided failed", "profile", profile.Name)
		return
	}

	if profile.Spec.Rebalancing.DryRun {
		dispatchResourceDryRun(r, ctx, key, profile, resp, cooldown)
		return
	}

	if _, err := r.Writer.Transition(ctx, key, StateEnacting,
		fmt.Sprintf("enacting resource adjustment on container=%s cpu=%s memory=%s", resp.ContainerName, resp.TargetCPU, resp.TargetMemory),
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Enacting failed", "profile", profile.Name)
		return
	}

	result, err := resourceEnactor(ctx, r.Client, profile, resp.ContainerName, targetCPU, targetMemory, resp.Reason, r.ResourceActionTimeout)
	if err != nil {
		if _, tErr := r.Writer.Transition(ctx, key, StateWatching, err.Error(),
			TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeFailed, Cooldown: cooldown,
				Reason: ReasonEnactFailed, Change: change}); tErr != nil {
			logger.Error(tErr, "rebalance: dispatch transition to Watching (Failed, resource enactor error) failed", "profile", profile.Name)
		}
		return
	}

	if _, err := r.Writer.Transition(ctx, key, StateWatching, result.reason,
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: result.outcome, Cooldown: cooldown,
			Reason: rolloutCause(result.outcome, ReasonResized), Change: change}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching failed",
			"profile", profile.Name, "outcome", result.outcome)
	}
}

// dispatchResourceDryRun mirrors dispatchScaleDryRun: Decided -> Enacting ->
// Watching(Enacted), without ever calling resourceEnactor — no template
// patch, so nothing to resize either.
func dispatchResourceDryRun(
	r *Reconciler,
	ctx context.Context,
	key types.NamespacedName,
	profile *orchestrationv1alpha1.OrchestrationProfile,
	resp *placementserver.RebalanceDecisionResponse,
	cooldown time.Duration,
) {
	logger := logf.FromContext(ctx)

	if _, err := r.Writer.Transition(ctx, key, StateEnacting,
		fmt.Sprintf("dry-run: would enact resource adjustment on container=%s cpu=%s memory=%s", resp.ContainerName, resp.TargetCPU, resp.TargetMemory),
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Enacting (dry-run) failed", "profile", profile.Name)
		return
	}

	details := fmt.Sprintf("[dry-run] would set container=%s cpu=%s memory=%s (improvement=%.2f): %s",
		resp.ContainerName, resp.TargetCPU, resp.TargetMemory, resp.Improvement, resp.Reason)
	if _, err := r.Writer.Transition(ctx, key, StateWatching, "dry-run: no side effects applied",
		TransitionOptions{DecidedBy: resp.DecidedBy, Action: resp.Action, Outcome: OutcomeEnacted, Details: details, Cooldown: cooldown,
			SkipHistory: true}); err != nil {
		logger.Error(err, "rebalance: dispatch transition to Watching (dry-run Enacted) failed", "profile", profile.Name)
	}
}
