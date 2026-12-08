package model

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/rebalance"
	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Kev rebalance asks yes/no questions about each pod; code then counts the votes into one action.
// The wording is the trial's in experiments/try_pod_review.py (20 of 20 cases); each question carries its own
// numbers, since facts in the shared state leaked into other questions.

// The question names, also used when counting the votes; busy and request short are asked per resource.
const (
	kevAskBusy         = "busy "          // + resource: its recent average is high, so the app needs more pods
	kevAskRequestShort = "request short " // + resource: its long-term peak is high, so its request must grow
	kevAskCanLoseOne   = "can lose one"
	kevAskNodeBusy     = "node busy"
	kevAskMove         = "move"
)

// kevAllowed says which fixes the gates allow right now; each question is asked only when its fix is.
type kevAllowed struct{ morePods, fewerPods, moreResources, move bool }

// kevPodState is what every question about one pod shares: the pod, the app and energy.
func kevPodState(req placement.DecisionRequest, pod placement.PodPlacement) map[string]any {
	state := map[string]any{"pod": pod.PodName, "energy": "unknown"}
	if w := req.RebalanceContext.Workload; w != nil {
		state["app"] = map[string]int32{"replicas": w.Replicas, "min": w.MinReplicas, "max": w.MaxReplicas}
	}
	if req.EAOProfile != nil && req.EAOProfile.Verdict != "" {
		state["energy"] = string(req.EAOProfile.Verdict)
	}
	return state
}

// kevPodQuestions asks about one pod; each question carries its own numbers in its text. Without a usage history
// (no Prometheus) there are no averages or peaks, so only the node questions are asked.
// target and gain are the pod's best other node and what moving there gains (rebalance.MoveGain).
func kevPodQuestions(req placement.DecisionRequest, pod placement.PodPlacement, allowed kevAllowed,
	target string, gain float64, cfg rebalance.Config) map[string]kevQuestion {
	rc := req.RebalanceContext
	questions := map[string]kevQuestion{}
	var recent map[corev1.ResourceName]float64
	if rc.RecentWindow != nil {
		recent = shareOfRequest(pod, recentAverage)
	}
	if allowed.morePods {
		for name, share := range recent {
			questions[kevAskBusy+name.String()] = yesNo(
				fmt.Sprintf("Over the last %s, this pod averaged %s of its %s request.",
					window(*rc.RecentWindow), percent(share), name),
				fmt.Sprintf("Is this pod's %s use too high?", name),
				fmt.Sprintf("it averaged more than %s of its %s request", percent(cfg.GrowAbove), name),
				fmt.Sprintf("it averaged less than %s of its %s request", percent(cfg.GrowAbove), name))
		}
	}
	if allowed.moreResources {
		for name, share := range shareOfRequest(pod, longTermPeak) {
			if _, sizable := resizeAnswer(pod, name, cfg.ResizeStep, 0, ""); !sizable {
				continue
			}
			facts := fmt.Sprintf("Over the last %s, this pod's %s use peaked at %s of its request.",
				window(rc.LongTermWindow), name, percent(share))
			yes := fmt.Sprintf("its %s use peaked above %s of its request", name, percent(cfg.GrowAbove))
			no := fmt.Sprintf("its %s use peaked below %s of its request", name, percent(cfg.GrowAbove))
			// The contract's OOM kill is memory's, the one fact tied to a resource by name.
			if name == corev1.ResourceMemory &&
				slices.ContainsFunc(pod.Containers, func(c placement.ContainerInfo) bool { return c.OOMKilledLongTerm }) {
				facts += " In that time it was killed for running out of memory."
				yes += ", or it was killed for running out of memory"
				no += " and it was never killed for running out of memory"
			}
			questions[kevAskRequestShort+name.String()] = yesNo(facts,
				fmt.Sprintf("Is this pod's %s request too small?", name), yes, no)
		}
	}
	if w := rc.Workload; allowed.fewerPods && w != nil && w.Replicas > 1 && len(recent) > 0 {
		k := float64(w.Replicas) / float64(w.Replicas-1) // the same load spread over one pod less
		after := make([]string, 0, len(recent))
		for _, name := range slices.Sorted(maps.Keys(recent)) {
			share := percent(recent[name] * k)
			if share == "0%" {
				share = "at most 1%" // Kev doubts an idle pod's "0%" (yes 0.64), not "at most 1%" (0.77-0.84)
			}
			after = append(after, fmt.Sprintf("%s of its %s request", share, name))
		}
		questions[kevAskCanLoseOne] = yesNo(
			"With one pod less, this pod would average "+strings.Join(after, " and ")+".",
			"Can the app give up one pod?",
			fmt.Sprintf("with one pod less, it would average less than %s of each request", percent(cfg.ShrinkBelow)),
			fmt.Sprintf("with one pod less, it would average %s or more of a request", percent(cfg.ShrinkBelow)))
	}
	if resourceName, use, limit, averaged, busy := busyTrigger(req, pod); allowed.move && busy {
		node, verb := "This pod's node", "uses"
		if averaged {
			node, verb = fmt.Sprintf("Over the last %s, this pod's node", window(*rc.RecentWindow)), "averaged"
		}
		questions[kevAskNodeBusy] = yesNo(
			fmt.Sprintf("%s %s %s of its %s.", node, verb, percent(use), resourceName),
			"Is this pod's node too busy?",
			fmt.Sprintf("its node %s at least %s of its %s", verb, percent(limit), resourceName),
			fmt.Sprintf("its node %s less than %s of its %s", verb, percent(limit), resourceName))
	}
	// An unknown threshold (an older operator) would make any gain a yes, so the move isn't asked then.
	if w := rc.Workload; allowed.move && w != nil && w.ImprovementThreshold > 0 {
		questions[kevAskMove] = yesNo(
			fmt.Sprintf("The best other node is %s; moving this pod there gains %.0f points.", target, gain),
			"Should this pod move to the best other node?",
			fmt.Sprintf("moving gains at least %.0f points", w.ImprovementThreshold),
			fmt.Sprintf("moving gains less than %.0f points", w.ImprovementThreshold))
	}
	return questions
}

// The vote rules agreed after the trial.
const (
	kevYesFloor = 0.7 // p(yes) an answer needs to count as yes
	kevGrowVote = 0.5 // the app grows when more than this share of the pods asked say yes
)

// kevPodReview is what the review learned about one pod.
type kevPodReview struct {
	pod        placement.PodPlacement
	yes        map[string]float64 // Kev's p(yes) per question asked
	target     string             // the pod's best other node, and what moving there gains
	gain       float64
	staysUnder bool // the target stays under the busy-node limit with the pod added
}

// kevVotes turns the reviews into candidate answers in the agreed order: more pods, a bigger request, one pod fewer,
// a move off a busy node, then a balance move. A question is asked only while its fix is allowed, and a pod votes
// only on what it was asked. The caller sends the first answer that passes the check.
func kevVotes(req placement.DecisionRequest, reviews []kevPodReview,
	cfg rebalance.Config) []placement.RebalanceDecisionResponse {
	var candidates []placement.RebalanceDecisionResponse
	w := req.RebalanceContext.Workload

	// 1. An app change, by the votes of the pods asked; its improvement is the share that said yes.
	asked, yes := map[string]int{}, map[string]int{}
	for _, r := range reviews {
		for question, p := range r.yes {
			asked[question]++
			if p >= kevYesFloor {
				yes[question]++
			}
		}
	}
	grows := func(q string) bool { return asked[q] > 0 && float64(yes[q]) > kevGrowVote*float64(asked[q]) }
	share := func(q string) float64 { return 100 * float64(yes[q]) / float64(asked[q]) }
	why := func(q string) string { return fmt.Sprintf("%d of %d pods said %s", yes[q], asked[q], q) }
	questions := slices.Sorted(maps.Keys(asked))

	for _, q := range questions { // more pods, for the first resource most pods are busy on
		if name, busy := strings.CutPrefix(q, kevAskBusy); busy && grows(q) {
			if target, ok := scaleUpTarget(req, reviews, corev1.ResourceName(name), cfg.GrowAbove); ok {
				candidates = append(candidates, replicasAnswer(target, share(q), fmt.Sprintf("%s: %d pods", why(q), target)))
			}
			break
		}
	}
	for _, q := range questions { // a bigger request, for each resource most pods peaked high on
		if name, short := strings.CutPrefix(q, kevAskRequestShort); short && grows(q) {
			if resize, ok := resizeAnswer(reviews[0].pod, corev1.ResourceName(name), cfg.ResizeStep, share(q),
				why(q)); ok {
				candidates = append(candidates, resize)
			}
		}
	}
	// One pod fewer, only when every pod of the app said yes.
	if n := yes[kevAskCanLoseOne]; w != nil && n > 0 && n == len(req.RebalanceContext.CurrentPlacements) {
		candidates = append(candidates, replicasAnswer(w.Replicas-1, 100, fmt.Sprintf("all %d pods can lose one", n)))
	}

	// 2. A move off a busy node, when code checked the target stays under the limit.
	threshold := 0.0
	if w != nil {
		threshold = w.ImprovementThreshold
	}
	for _, r := range reviews {
		if r.yes[kevAskNodeBusy] >= kevYesFloor && r.staysUnder {
			// The scorer can't see a busy node, so relieving one clears the threshold.
			candidates = append(candidates, moveAnswer(r, max(r.gain, threshold), "its node is too busy"))
		}
	}

	// 3. A balance move: the pods Kev would move, surest first; the improvement is code's gain.
	var movers []kevPodReview
	for _, r := range reviews {
		if r.yes[kevAskMove] >= kevYesFloor {
			movers = append(movers, r)
		}
	}
	slices.SortStableFunc(movers, func(a, b kevPodReview) int { return cmp.Compare(b.yes[kevAskMove], a.yes[kevAskMove]) })
	for _, r := range movers {
		candidates = append(candidates, moveAnswer(r, r.gain, fmt.Sprintf("moving gains %.0f points", r.gain)))
	}
	return candidates
}

// scaleUpTarget is the replica count that brings the pods' average use of the busy resource down to growAbove, as
// an HPA computes it: at least one more pod, at most maxReplicas. False while a pod is unscheduled, as more would
// wait too.
func scaleUpTarget(req placement.DecisionRequest, reviews []kevPodReview, name corev1.ResourceName,
	growAbove float64) (int32, bool) {
	w := req.RebalanceContext.Workload
	if w == nil {
		return 0, false
	}
	for _, p := range req.RebalanceContext.CurrentPlacements {
		if p.NodeName == "" {
			return 0, false
		}
	}
	var sum, known float64
	for _, r := range reviews {
		if share, ok := shareOfRequest(r.pod, recentAverage)[name]; ok {
			sum, known = sum+share, known+1
		}
	}
	target := int32(math.Ceil(float64(w.Replicas) * (sum / known) / growAbove))
	return min(max(target, w.Replicas+1), w.MaxReplicas), true
}

// replicasAnswer sets the app to target replicas.
func replicasAnswer(target int32, improvement float64, why string) placement.RebalanceDecisionResponse {
	return placement.RebalanceDecisionResponse{Action: orchestrationv1alpha1.RebalanceActionAdjustReplicas,
		TargetReplicas: target, Improvement: improvement, Reason: "Kev review: " + why}
}

// moveAnswer moves the reviewed pod to its best other node.
func moveAnswer(r kevPodReview, improvement float64, why string) placement.RebalanceDecisionResponse {
	return placement.RebalanceDecisionResponse{Action: orchestrationv1alpha1.RebalanceActionMove,
		PodName: r.pod.PodName, TargetNode: r.target, Improvement: improvement,
		Reason: fmt.Sprintf("Kev review: move %s to %s: %s", r.pod.PodName, r.target, why)}
}

// resizeAnswer grows one resource of the pod's first container by step, a share of its request; false for a
// resource the answer has no target for.
// shortcut: only the first container is resized; upgrade when apps run several containers.
func resizeAnswer(pod placement.PodPlacement, name corev1.ResourceName, step, improvement float64,
	why string) (placement.RebalanceDecisionResponse, bool) {
	if len(pod.Containers) == 0 {
		return placement.RebalanceDecisionResponse{}, false
	}
	c := pod.Containers[0]
	q, requested := c.Requests[name]
	if !requested {
		return placement.RebalanceDecisionResponse{}, false
	}
	answer := placement.RebalanceDecisionResponse{Action: orchestrationv1alpha1.RebalanceActionAdjustResources,
		ContainerName: c.Name, Improvement: improvement,
		Reason: fmt.Sprintf("Kev review: %s: %s +%s", why, name, percent(step))}
	switch name { // the answer's target fields, the one place resources are named
	case corev1.ResourceCPU:
		answer.TargetCPU = resource.NewMilliQuantity(int64(float64(q.MilliValue())*(1+step)), resource.DecimalSI).String()
	case corev1.ResourceMemory:
		answer.TargetMemory = resource.NewQuantity(int64(float64(q.Value())*(1+step)), resource.BinarySI).String()
	default:
		return placement.RebalanceDecisionResponse{}, false
	}
	return answer, true
}

// DecideRebalance reviews each scheduled pod with Kev and sends the first voted answer that passes the check.
// With a pod on a down node, or nothing the gates allow to ask about, the rules decide.
func (kd *KevDecider) DecideRebalance(ctx context.Context, req placement.DecisionRequest,
	assessment rebalance.Assessment) (placement.RebalanceDecisionResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, kd.cfg.Timeout) // one deadline for the whole review, not per pod
	defer cancel()
	if assessment.RulesAnswer(kd.scorerCfg).Action == orchestrationv1alpha1.RebalanceActionMove {
		return placement.RebalanceDecisionResponse{}, ErrNothingToAsk // Kev has no question for a down node
	}

	// 1. Which fixes the gates allow, by checking a sample answer of each kind, so no gate logic is copied here.
	var pods []placement.PodPlacement
	for _, p := range req.RebalanceContext.CurrentPlacements {
		if p.NodeName != "" {
			pods = append(pods, p)
		}
	}
	policy := assessment.Config()
	var allowed kevAllowed
	if w := req.RebalanceContext.Workload; w != nil {
		allowed.morePods = assessment.Check(replicasAnswer(w.Replicas+1, 0, "")) == ""
		allowed.fewerPods = assessment.Check(replicasAnswer(w.Replicas-1, 0, "")) == ""
	}
	if len(pods) > 0 && len(pods[0].Containers) > 0 {
		for name := range pods[0].Containers[0].Requests { // the gates don't look at the resource, so any sizable one
			if resize, ok := resizeAnswer(pods[0], name, policy.ResizeStep, 0, ""); ok {
				allowed.moreResources = assessment.Check(resize) == ""
				break
			}
		}
	}

	// 2. One Kev call per pod, asking only about the fixes allowed for it.
	var reviews []kevPodReview
	for _, pod := range pods {
		target, gain, known := assessment.MoveGain(pod.PodName, kd.scorerCfg)
		review := kevPodReview{pod: pod, target: target, gain: gain}
		podAllowed := allowed
		podAllowed.move = known && assessment.Check(moveAnswer(review, 0, "")) == ""
		if resourceName, _, limit, _, busy := busyTrigger(req, pod); busy {
			review.staysUnder = assessment.StaysUnder(pod.PodName, target, resourceName, limit)
		}
		questions := kevPodQuestions(req, pod, podAllowed, target, gain, policy)
		if len(questions) == 0 {
			continue
		}
		yes, err := kd.kevAskPod(ctx, req.RequestID, kevPodState(req, pod), questions)
		if err != nil {
			return placement.RebalanceDecisionResponse{}, err
		}
		review.yes = yes
		reviews = append(reviews, review)
	}
	if len(reviews) == 0 {
		return placement.RebalanceDecisionResponse{}, ErrNothingToAsk
	}

	// 3. The first voted answer the gates allow.
	for _, answer := range kevVotes(req, reviews, policy) {
		if assessment.Check(answer) == "" {
			return answer, nil
		}
	}
	return placement.RebalanceDecisionResponse{Action: orchestrationv1alpha1.RebalanceActionNoOp,
		Reason: "Kev review: no change needed"}, nil
}

// kevAskPod sends one pod's questions to Kev and returns p(yes) for each.
func (kd *KevDecider) kevAskPod(ctx context.Context, requestID string, state map[string]any,
	questions map[string]kevQuestion) (map[string]float64, error) {
	kevReq := kevRequest{State: state, Model: kd.cfg.ModelName, Questions: questions}
	kd.log.Debug("Sent request to Kev", "requestId", requestID, "kevRequest", kevReq)

	var kevResp kevResponse
	if err := postJSON(ctx, kd.httpClient, kd.cfg.BaseURL+kd.cfg.Path, kd.cfg.APIKey, kevReq, &kevResp); err != nil {
		return nil, fmt.Errorf("(requestId=%s) Kev call failed: %w", requestID, err)
	}
	kd.log.Debug("Received answer from Kev", "requestId", requestID, "kevResponse", kevResp)

	yes := make(map[string]float64, len(questions))
	for name := range questions {
		answer, found := kevResp.Answers[name]
		if !found {
			return nil, fmt.Errorf("(requestId=%s) Kev gave no answer to %q", requestID, name)
		}
		yes[name] = answer.Noul
	}
	return yes, nil
}

// yesNo is one Kev yes/no question: its own facts, then the question, with what yes and no mean.
func yesNo(facts, question, yes, no string) kevQuestion {
	return kevQuestion{
		Type:         kevQuestionTypeNoul,
		Instructions: strings.TrimSpace(facts + " " + question),
		Criteria:     map[string]string{"true": yes, "false": no},
	}
}

// busyTrigger returns the resource, the node's use and the limit when the operator's CPU or memory trigger fired on
// this pod's node. The trigger fires on a live reading; use is the node's recent average when the request has one
// (averaged), so a short spike doesn't move a pod.
func busyTrigger(req placement.DecisionRequest, pod placement.PodPlacement) (resourceName string, use, limit float64,
	averaged, fired bool) {
	rc := req.RebalanceContext
	t := rc.Trigger
	if t == nil || t.Node != pod.NodeName || t.Value == nil || t.Threshold == nil {
		return "", 0, 0, false, false
	}
	switch orchestrationv1alpha1.TriggerCondition(t.Type) {
	case orchestrationv1alpha1.TriggerConditionCPUThreshold:
		resourceName = "cpu"
	case orchestrationv1alpha1.TriggerConditionMemoryThreshold:
		resourceName = "memory"
	default:
		return "", 0, 0, false, false
	}
	use, limit = *t.Value, *t.Threshold
	for _, n := range req.NodeStats {
		if r := n.Resources[resourceName]; n.Name == pod.NodeName && r.UsedRecentAverage != nil && r.Allocatable > 0 &&
			rc.RecentWindow != nil {
			use, averaged = float64(*r.UsedRecentAverage)/float64(r.Allocatable), true
		}
	}
	return resourceName, use, limit, averaged, true
}

// shareOfRequest is each resource's use as a share of the pod's request, over all its containers; values picks the
// use. A resource is left out when a container lacks its use or its request.
func shareOfRequest(pod placement.PodPlacement,
	values func(placement.ContainerInfo) corev1.ResourceList) map[corev1.ResourceName]float64 {
	shares := map[corev1.ResourceName]float64{}
	if len(pod.Containers) == 0 {
		return shares
	}
	for name := range values(pod.Containers[0]) { // a resource every container has is in the first
		var used, requested float64
		known := true
		for _, c := range pod.Containers {
			u, hasUse := values(c)[name]
			r, hasRequest := c.Requests[name]
			known = known && hasUse && hasRequest
			used += u.AsApproximateFloat64()
			requested += r.AsApproximateFloat64()
		}
		if known && requested > 0 {
			shares[name] = used / requested
		}
	}
	return shares
}

// recentAverage and longTermPeak pick a container's use for shareOfRequest.
func recentAverage(c placement.ContainerInfo) corev1.ResourceList { return c.UsedRecentAverage }
func longTermPeak(c placement.ContainerInfo) corev1.ResourceList  { return c.UsedLongTermPeak }

// percent writes a share as "35%".
func percent(share float64) string {
	return fmt.Sprintf("%.0f%%", 100*share)
}

// window writes a span as people do: "24h" for 24h0m0s, "10m" for 10m0s.
func window(d metav1.Duration) string {
	return strings.NewReplacer("h0m0s", "h", "m0s", "m").Replace(d.Duration.String())
}
