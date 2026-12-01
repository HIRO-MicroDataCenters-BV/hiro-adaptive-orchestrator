package model

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/rebalance"
	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Kev rebalance asks yes/no questions about each pod; code then counts the votes into one action.
// The wording is the trial's that answered 15 of 15 cases; each question carries its own numbers,
// since facts in the shared state leaked into other questions.

// kevUseTarget is the % of its own request a pod may use before the app needs more, as an HPA target.
const kevUseTarget = 80

// The question names, also used when counting the votes.
const (
	kevAskCPUShort    = "cpu short"
	kevAskMemoryShort = "memory short"
	kevAskCanLoseOne  = "can lose one"
	kevAskNodeBusy    = "node busy"
	kevAskMove        = "move"
)

// kevAllowed says which fixes the gates allow right now; each question is asked only when its fix is.
type kevAllowed struct{ morePods, fewerPods, moreResources, move bool }

// kevPodState is what every question about one pod shares: its own use, the app and energy.
func kevPodState(req placement.DecisionRequest, pod placement.PodPlacement) map[string]any {
	use := podUse(pod)
	cpu, cpuKnown := use["cpu"]
	memory, memoryKnown := use["memory"]
	state := map[string]any{
		"pod": pod.PodName,
		"this pod's use of its own request": map[string]string{
			"cpu":    percent(cpu, cpuKnown),
			"memory": percent(memory, memoryKnown),
		},
		"energy": "unknown",
	}
	if w := req.RebalanceContext.Workload; w != nil {
		state["app"] = map[string]int32{"replicas": w.Replicas, "min": w.MinReplicas, "max": w.MaxReplicas}
	}
	if req.EAOProfile != nil && req.EAOProfile.Verdict != "" {
		state["energy"] = string(req.EAOProfile.Verdict)
	}
	return state
}

// kevPodQuestions asks about one pod; each question carries its own numbers in its text.
// target and gain are the pod's best other node and what moving there gains (rebalance.MoveGain).
func kevPodQuestions(req placement.DecisionRequest, pod placement.PodPlacement,
	allowed kevAllowed, target string, gain float64) map[string]kevQuestion {
	questions := map[string]kevQuestion{}
	if allowed.morePods || allowed.moreResources {
		questions[kevAskCPUShort] = yesNo("", "Is this pod short of CPU?",
			fmt.Sprintf("this pod uses more than %d%% of its cpu request", kevUseTarget),
			fmt.Sprintf("this pod uses less than %d%% of its cpu request", kevUseTarget))
	}
	if allowed.moreResources {
		questions[kevAskMemoryShort] = yesNo("", "Is this pod short of memory?",
			fmt.Sprintf("this pod uses more than %d%% of its memory request", kevUseTarget),
			fmt.Sprintf("this pod uses less than %d%% of its memory request", kevUseTarget))
	}
	if w := req.RebalanceContext.Workload; allowed.fewerPods && w != nil && w.Replicas > 1 {
		k := float64(w.Replicas) / float64(w.Replicas-1) // the same load spread over one pod less
		use := podUse(pod)
		cpu, cpuKnown := use["cpu"]
		memory, memoryKnown := use["memory"]
		questions[kevAskCanLoseOne] = yesNo(
			fmt.Sprintf("With one pod less, this pod would use %s of its cpu request and %s of its memory request.",
				percent(cpu*k, cpuKnown), percent(memory*k, memoryKnown)),
			"Can the app give up one pod?",
			fmt.Sprintf("with one pod less, this pod would use less than %d%% of its cpu and memory request",
				kevUseTarget),
			fmt.Sprintf("with one pod less, this pod would use more than %d%% of its cpu or memory request",
				kevUseTarget))
	}
	if resourceName, value, limit, busy := busyTrigger(req, pod); allowed.move && busy {
		questions[kevAskNodeBusy] = yesNo(
			fmt.Sprintf("This pod's node uses %s of its %s.", percent(value, true), resourceName),
			"Is this pod's node too busy?",
			fmt.Sprintf("its node uses at least %s of its %s", percent(limit, true), resourceName),
			fmt.Sprintf("its node uses less than %s of its %s", percent(limit, true), resourceName))
	}
	// An unknown threshold (an older operator) would make any gain a yes, so the move isn't asked then.
	if w := req.RebalanceContext.Workload; allowed.move && w != nil && w.ImprovementThreshold > 0 {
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
	kevYesFloor   = 0.7 // p(yes) an answer needs to count as yes
	kevGrowVote   = 0.5 // the app grows when more than this share of voting pods say yes
	kevResizeStep = 0.5 // a resize adds this share of the current request
)

// kevPodReview is what the review learned about one pod.
type kevPodReview struct {
	pod        placement.PodPlacement
	yes        map[string]float64 // Kev's p(yes) per question asked
	target     string             // the pod's best other node, and what moving there gains
	gain       float64
	staysUnder bool // the target stays under the busy-node limit with the pod added
}

// kevVotes turns the reviews into candidate answers in the agreed order: an app change by votes,
// a move off a busy node, then a balance move. The caller sends the first one that passes the check.
func kevVotes(req placement.DecisionRequest, reviews []kevPodReview,
	allowed kevAllowed) []placement.RebalanceDecisionResponse {
	var candidates []placement.RebalanceDecisionResponse
	w := req.RebalanceContext.Workload

	// 1. An app change, by the votes of the pods whose use is known.
	var voters []kevPodReview
	for _, r := range reviews {
		if len(podUse(r.pod)) == 2 {
			voters = append(voters, r)
		}
	}
	votes := func(question string) int {
		n := 0
		for _, r := range voters {
			if r.yes[question] >= kevYesFloor {
				n++
			}
		}
		return n
	}
	grows := func(n int) bool { return len(voters) > 0 && float64(n) > kevGrowVote*float64(len(voters)) }
	share := func(n int) float64 { return 100 * float64(n) / float64(len(voters)) } // a change's improvement

	if n := votes(kevAskCPUShort); grows(n) {
		why := fmt.Sprintf("%d of %d pods are short of cpu", n, len(voters))
		if target, ok := scaleUpTarget(req, voters); allowed.morePods && ok {
			candidates = append(candidates, replicasAnswer(target, share(n), fmt.Sprintf("%s: %d pods", why, target)))
		}
		if resize, ok := resizeAnswer(voters[0].pod, "cpu", share(n), why); allowed.moreResources && ok {
			candidates = append(candidates, resize)
		}
	}
	if n := votes(kevAskMemoryShort); grows(n) && allowed.moreResources {
		why := fmt.Sprintf("%d of %d pods are short of memory", n, len(voters))
		if resize, ok := resizeAnswer(voters[0].pod, "memory", share(n), why); ok {
			candidates = append(candidates, resize)
		}
	}
	// One pod fewer, only when every pod of the app voted yes.
	if n := votes(kevAskCanLoseOne); allowed.fewerPods && w != nil && n > 0 &&
		n == len(req.RebalanceContext.CurrentPlacements) {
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

// scaleUpTarget is the replica count that brings the voters' average cpu use down to the target, as an HPA
// computes it: at least one more pod, at most maxReplicas. False while a pod is unscheduled, as more would wait too.
func scaleUpTarget(req placement.DecisionRequest, voters []kevPodReview) (int32, bool) {
	w := req.RebalanceContext.Workload
	if w == nil {
		return 0, false
	}
	for _, p := range req.RebalanceContext.CurrentPlacements {
		if p.NodeName == "" {
			return 0, false
		}
	}
	var sum float64
	for _, r := range voters {
		sum += podUse(r.pod)["cpu"]
	}
	target := int32(math.Ceil(float64(w.Replicas) * (sum / float64(len(voters))) / (kevUseTarget / 100.0)))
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

// resizeAnswer grows one resource of the pod's first container by kevResizeStep.
// shortcut: only the first container is resized; upgrade when apps run several containers.
func resizeAnswer(pod placement.PodPlacement, resourceName string, improvement float64,
	why string) (placement.RebalanceDecisionResponse, bool) {
	if len(pod.Containers) == 0 {
		return placement.RebalanceDecisionResponse{}, false
	}
	c := pod.Containers[0]
	memory := resourceName == corev1.ResourceMemory.String()
	request := c.CPURequest
	if memory {
		request = c.MemoryRequest
	}
	q, err := resource.ParseQuantity(request)
	if err != nil {
		return placement.RebalanceDecisionResponse{}, false
	}
	answer := placement.RebalanceDecisionResponse{Action: orchestrationv1alpha1.RebalanceActionAdjustResources,
		ContainerName: c.Name, Improvement: improvement,
		Reason: fmt.Sprintf("Kev review: %s: %s +%.0f%%", why, resourceName, 100*kevResizeStep)}
	if memory {
		answer.TargetMemory = resource.NewQuantity(int64(float64(q.Value())*(1+kevResizeStep)), resource.BinarySI).String()
	} else {
		answer.TargetCPU = resource.NewMilliQuantity(int64(float64(q.MilliValue())*(1+kevResizeStep)),
			resource.DecimalSI).String()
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
	var allowed kevAllowed
	if w := req.RebalanceContext.Workload; w != nil {
		allowed.morePods = assessment.Check(replicasAnswer(w.Replicas+1, 0, "")) == ""
		allowed.fewerPods = assessment.Check(replicasAnswer(w.Replicas-1, 0, "")) == ""
	}
	if len(pods) > 0 {
		resize, ok := resizeAnswer(pods[0], corev1.ResourceCPU.String(), 0, "")
		allowed.moreResources = ok && assessment.Check(resize) == ""
	}

	// 2. One Kev call per pod, asking only about the fixes allowed for it.
	var reviews []kevPodReview
	for _, pod := range pods {
		target, gain, known := assessment.MoveGain(pod.PodName, kd.scorerCfg)
		review := kevPodReview{pod: pod, target: target, gain: gain}
		podAllowed := allowed
		podAllowed.move = known && assessment.Check(moveAnswer(review, 0, "")) == ""
		if resourceName, _, limit, busy := busyTrigger(req, pod); busy {
			review.staysUnder = assessment.StaysUnder(pod.PodName, target, resourceName, limit)
		}
		questions := kevPodQuestions(req, pod, podAllowed, target, gain)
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
	for _, answer := range kevVotes(req, reviews, allowed) {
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

// busyTrigger returns the resource, value and limit when the operator's CPU or memory trigger fired on this pod's node.
func busyTrigger(req placement.DecisionRequest, pod placement.PodPlacement) (string, float64, float64, bool) {
	t := req.RebalanceContext.Trigger
	if t == nil || t.Node != pod.NodeName || t.Value == nil || t.Threshold == nil {
		return "", 0, 0, false
	}
	switch orchestrationv1alpha1.TriggerCondition(t.Type) {
	case orchestrationv1alpha1.TriggerConditionCPUThreshold:
		return "cpu", *t.Value, *t.Threshold, true
	case orchestrationv1alpha1.TriggerConditionMemoryThreshold:
		return "memory", *t.Value, *t.Threshold, true
	}
	return "", 0, 0, false
}

// usedAndRequest is one container's use and request of one resource, as Kubernetes quantities.
type usedAndRequest struct{ used, request string }

// podUse is the pod's use of its own request per resource, over all its containers; an unknown one is left out.
func podUse(pod placement.PodPlacement) map[string]float64 {
	cpu := make([]usedAndRequest, 0, len(pod.Containers))
	memory := make([]usedAndRequest, 0, len(pod.Containers))
	for _, c := range pod.Containers {
		cpu = append(cpu, usedAndRequest{c.CPUUsed, c.CPURequest})
		memory = append(memory, usedAndRequest{c.MemoryUsed, c.MemoryRequest})
	}
	use := map[string]float64{}
	if share, ok := usedShare(cpu); ok {
		use["cpu"] = share
	}
	if share, ok := usedShare(memory); ok {
		use["memory"] = share
	}
	return use
}

// usedShare sums use and request over the containers; it's unknown when any value is missing or nothing is requested.
func usedShare(containers []usedAndRequest) (float64, bool) {
	var used, requested float64
	for _, c := range containers {
		u, errUsed := resource.ParseQuantity(c.used)
		r, errRequest := resource.ParseQuantity(c.request)
		if errUsed != nil || errRequest != nil {
			return 0, false
		}
		used += u.AsApproximateFloat64()
		requested += r.AsApproximateFloat64()
	}
	if requested <= 0 {
		return 0, false
	}
	return used / requested, true
}

// percent writes a share as "35%", or "unknown".
func percent(share float64, known bool) string {
	if !known {
		return "unknown"
	}
	return fmt.Sprintf("%.0f%%", 100*share)
}
