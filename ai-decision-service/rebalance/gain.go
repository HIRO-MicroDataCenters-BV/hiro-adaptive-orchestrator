package rebalance

import (
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/scorer"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
)

// MoveGain is what moving the pod gains: the placement scorer's score for the best healthy other node, minus its
// own node's, with the pod taken off its own node first. It is a Move's improvement; ok is false when unknown.
func (a Assessment) MoveGain(podName string, scorerCfg scorer.Config) (target string, gain float64, ok bool) {
	pod, found := findPod(a.req.RebalanceContext.CurrentPlacements, podName)
	size, sized := podSize(pod)
	if !found || !sized {
		return "", 0, false
	}

	// 1. A copy of the request with this pod to place, taken off its own node; nodes of unknown usage
	// aren't targets, since their neutral score isn't a real gain.
	req := a.req
	req.Pod = size
	podRequests, resources := scorer.PodRequests(size), scorer.ScoredResources(req.AOProfile)
	req.NodeStats = make([]placement.NodeStat, len(a.req.NodeStats))
	ownKnown := false
	for i, n := range a.req.NodeStats {
		_, known := scorer.Utilization(n, podRequests, resources)
		if n.Name == pod.NodeName {
			n = withoutPod(n, podRequests, podUsed(pod))
			n.Candidate = true // scored as the baseline
			ownKnown = known
		} else if !known {
			n.Candidate = false
		}
		req.NodeStats[i] = n
	}
	if !ownKnown {
		return "", 0, false
	}

	// 2. The best healthy other node against the pod's own.
	scores, _ := scorer.Score(req, scorerCfg)
	var own, best float64
	for _, s := range scores {
		switch {
		case s.NodeName == pod.NodeName:
			own = s.Score
		case a.classes[s.NodeName] == classHealthy && (target == "" || s.Score > best):
			target, best = s.NodeName, s.Score
		}
	}
	if target == "" {
		return "", 0, false
	}
	return target, max(0, best-own), true
}

// StaysUnder reports whether the target node stays under limit on one resource with the pod added.
func (a Assessment) StaysUnder(podName, target, resourceName string, limit float64) bool {
	pod, podFound := findPod(a.req.RebalanceContext.CurrentPlacements, podName)
	node, nodeFound := findNode(a.req.NodeStats, target)
	size, sized := podSize(pod)
	if !podFound || !nodeFound || !sized {
		return false
	}
	util, known := scorer.Utilization(node, scorer.PodRequests(size), []string{resourceName})
	return known && util[resourceName] < limit
}

// podSize is the pod as the scorer reads it, from its containers' requests; false when a request is missing.
func podSize(pod placement.PodPlacement) (*corev1.Pod, bool) {
	size := &corev1.Pod{}
	for _, c := range pod.Containers {
		_, hasCPU := c.Requests[corev1.ResourceCPU]
		_, hasMemory := c.Requests[corev1.ResourceMemory]
		if !hasCPU || !hasMemory {
			return nil, false
		}
		size.Spec.Containers = append(size.Spec.Containers,
			corev1.Container{Resources: corev1.ResourceRequirements{Requests: c.Requests}})
	}
	return size, len(size.Spec.Containers) > 0
}

// podUsed is the pod's live use in the scorer's units (CPU in millicores); an unknown use counts as 0.
func podUsed(pod placement.PodPlacement) map[string]int64 {
	used := map[string]int64{}
	for _, c := range pod.Containers {
		used[corev1.ResourceCPU.String()] += c.UsedNow.Cpu().MilliValue()
		used[corev1.ResourceMemory.String()] += c.UsedNow.Memory().Value()
	}
	return used
}

// withoutPod is node n with the pod's requests and use taken off it, and one app pod fewer; n itself is unchanged.
func withoutPod(n placement.NodeStat, requests, used map[string]int64) placement.NodeStat {
	resources := make(map[string]placement.NodeResource, len(n.Resources))
	for name, r := range n.Resources {
		if r.Requested != nil {
			left := *r.Requested - requests[name]
			r.Requested = &left
		}
		if r.UsedNow != nil {
			left := *r.UsedNow - used[name] // the scorer takes the higher of requested and used, so the pod must leave both
			r.UsedNow = &left
		}
		resources[name] = r
	}
	n.Resources = resources
	if n.AppPods != nil && *n.AppPods > 0 {
		left := *n.AppPods - 1
		n.AppPods = &left
	}
	return n
}
