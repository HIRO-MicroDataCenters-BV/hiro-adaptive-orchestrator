package scorer

import (
	"fmt"
	"math"
	"strings"

	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Strategy returns the placement strategy from the profile, defaulting to Balanced.
func Strategy(profile *placement.AOProfileContext) string {
	strategy := string(orchestrationv1alpha1.PlacementStrategyBalanced)
	if profile != nil && profile.Strategy != "" {
		strategy = profile.Strategy
	}
	return strategy
}

// PodResources sums the pod's container requests, for every resource it asks for.
func PodResources(pod *corev1.Pod) corev1.ResourceList {
	total := corev1.ResourceList{}
	if pod == nil {
		return total
	}
	for _, container := range pod.Spec.Containers {
		for name, q := range container.Resources.Requests {
			sum := total[name]
			sum.Add(q)
			total[name] = sum
		}
	}
	return total
}

// PodRequests is PodResources in NodeResource's units: CPU in millicores, every other resource in base units.
func PodRequests(pod *corev1.Pod) map[string]int64 {
	resources := make(map[string]int64)
	for name, q := range PodResources(pod) {
		resources[name.String()] = placement.BaseValue(name, q)
	}
	return resources
}

// Fits reports whether every resource the pod asks for fits in what the node has left, as the scheduler counts it:
// a resource the node doesn't list has none, and an unknown requested can't be judged, so it passes.
func Fits(node placement.NodeStat, pod map[string]int64) bool {
	for name, want := range pod {
		if want <= 0 {
			continue
		}
		r, listed := node.Resources[name]
		if !listed || (r.Requested != nil && *r.Requested+want > r.Allocatable) {
			return false
		}
	}
	return true
}

// ScoredResources picks the resources the profile cares about; none flagged means CPU and memory.
func ScoredResources(profile *placement.AOProfileContext) []string {
	var resources []string
	if profile != nil && profile.Awareness.CPU {
		resources = append(resources, corev1.ResourceCPU.String())
	}
	if profile != nil && profile.Awareness.Memory {
		resources = append(resources, corev1.ResourceMemory.String())
	}
	if len(resources) == 0 {
		return []string{
			corev1.ResourceCPU.String(),
			corev1.ResourceMemory.String(),
		}
	}
	return resources
}

// Average returns the mean utilisation among the scored resources.
func Average(util map[string]float64) float64 {
	var sum float64
	for _, u := range util {
		sum += u
	}
	if len(util) == 0 {
		return 0
	}
	return sum / float64(len(util))
}

// Utilization is (the higher of requested and used + pod) / allocatable per resource; ok is false when any of it
// is unknown. Used is the recent average when the request has one, so a short spike doesn't count, else used now.
func Utilization(node placement.NodeStat,
	pod map[string]int64,
	resources []string) (util map[string]float64, ok bool) {
	util = make(map[string]float64)
	for _, r := range resources {
		nr, found := node.Resources[r]
		if !found || nr.Requested == nil || nr.Allocatable <= 0 {
			return nil, false
		}
		used := nr.UsedNow
		if nr.UsedRecentAverage != nil {
			used = nr.UsedRecentAverage
		}
		base := *nr.Requested
		if used != nil {
			base = max(base, *used) // a node busy by usage must not look empty
		}
		util[r] = float64(base+pod[r]) / float64(nr.Allocatable)
	}
	return util, true
}

// MaxUtil returns the highest utilisation among the scored resources.
func MaxUtil(util map[string]float64) float64 {
	var highest float64
	for _, u := range util {
		if u > highest {
			highest = u
		}
	}
	return highest
}

// Allowed reports whether a node may take the pod, for any decider: the pod must fit (util includes it),
// and under Packed the node must stay within PackedMaxUtil, as Packed fills nodes and needs headroom.
func Allowed(util map[string]float64, strategy string, cfg Config) bool {
	limit := 1.0
	if strategy == string(orchestrationv1alpha1.PlacementStrategyPacked) {
		limit = cfg.PackedMaxUtil
	}
	return MaxUtil(util) <= limit
}

// packedScore prefers fuller nodes; Score has already dropped nodes over the packed limit.
func packedScore(util map[string]float64) float64 {
	return 100 * Average(util)
}

// balancedScore prefers emptier nodes, minus a penalty when CPU and memory are uneven;
// Score has already dropped nodes the pod does not fit on.
func balancedScore(util map[string]float64, cfg Config) float64 {
	score := 100 * (1 - MaxUtil(util))
	cpu, cpuFound := util[corev1.ResourceCPU.String()]
	mem, memFound := util[corev1.ResourceMemory.String()]
	if cpuFound && memFound {
		penalty := math.Abs(cpu - mem)
		score -= 100 * cfg.ImbalancePenalty * penalty
	}
	if score < 0 {
		score = 0
	}
	return score
}

// SpreadCounts is how many of the app's pods each zone has, and the highest zone and node counts.
type SpreadCounts struct {
	ZoneCounts       map[string]int
	HighestZoneCount int
	HighestNodeCount int
}

// CountAppPodsPerZone counts the app's pods per zone;
// nodes with unknown appPods or no zone label are skipped for zones.
func CountAppPodsPerZone(nodes []placement.NodeStat, cfg Config) SpreadCounts {
	counts := SpreadCounts{
		ZoneCounts: make(map[string]int),
	}
	for _, node := range nodes {
		appPods := node.AppPods
		if appPods == nil {
			continue
		}
		counts.HighestNodeCount = max(counts.HighestNodeCount, *appPods)
		zone := node.Labels[cfg.ZoneLabel]
		if zone != "" {
			counts.ZoneCounts[zone] += *appPods
			counts.HighestZoneCount = max(counts.HighestZoneCount, counts.ZoneCounts[zone])
		}
	}
	return counts
}

// spreadScore prefers nodes and zones with fewer of the app's pods, with Balanced as a tie-break;
// Score has already dropped nodes the pod does not fit on.
func spreadScore(node placement.NodeStat, util map[string]float64, counts SpreadCounts, cfg Config) float64 {
	var nodePart float64
	if node.AppPods == nil {
		nodePart = cfg.UnknownScore
	} else if counts.HighestNodeCount == 0 {
		nodePart = 100
	} else {
		nodePart = 100 * (1 - float64(*node.AppPods)/float64(counts.HighestNodeCount))
	}

	var zonePart float64
	zone := node.Labels[cfg.ZoneLabel]
	if zone == "" {
		zonePart = nodePart
	} else if counts.HighestZoneCount == 0 {
		zonePart = 100
	} else {
		zonePart = 100 * (1 - float64(counts.ZoneCounts[zone])/float64(counts.HighestZoneCount))
	}

	zoneWeight := cfg.SpreadZoneWeight
	nodeWeight := cfg.SpreadNodeWeight
	balancedWeight := cfg.SpreadBalancedWeight
	score := (zoneWeight*zonePart + nodeWeight*nodePart + balancedWeight*balancedScore(util, cfg)) /
		(zoneWeight + nodeWeight + balancedWeight)
	return score
}

// UnitSize is the size of one unit of the named resource on the node, read from the label UnitSizeLabels pairs with
// it (e.g. the memory of one GPU); false when no label is set for it, or the node's value is missing or not a quantity.
func UnitSize(node placement.NodeStat, name string, cfg Config) (float64, bool) {
	for _, pair := range cfg.UnitSizeLabels {
		if resourceName, label, _ := strings.Cut(pair, "="); resourceName == name {
			size, err := resource.ParseQuantity(node.Labels[label])
			return size.AsApproximateFloat64(), err == nil && size.Sign() > 0
		}
	}
	return 0, false
}

// smallestUnits is, for each sized resource the pod asks for, the smallest unit among the candidates it fits on.
func smallestUnits(nodes []placement.NodeStat, pod map[string]int64, cfg Config) map[string]float64 {
	smallest := map[string]float64{}
	for name, want := range pod {
		for _, node := range nodes {
			size, sized := UnitSize(node, name, cfg)
			if want > 0 && sized && node.Candidate && Fits(node, pod) && (smallest[name] == 0 || size < smallest[name]) {
				smallest[name] = size
			}
		}
	}
	return smallest
}

// bestFit is the share of its score a node keeps: the smallest unit over its own, so the smallest unit that fits wins
// and bigger ones stay free for pods that need them; a node with no known size keeps all of it.
func bestFit(node placement.NodeStat, smallest map[string]float64, cfg Config) float64 {
	share := 1.0
	for name, smallestSize := range smallest {
		if size, sized := UnitSize(node, name, cfg); sized {
			share *= smallestSize / size
		}
	}
	return share
}

// Score rates every candidate node 0–100 for the request's strategy; the reason names the best node.
func Score(req placement.DecisionRequest, cfg Config) ([]placement.NodeScore, string) {
	strategy := Strategy(req.AOProfile)
	pod := PodRequests(req.Pod)
	resources := ScoredResources(req.AOProfile)
	counts := CountAppPodsPerZone(req.NodeStats, cfg)
	smallest := smallestUnits(req.NodeStats, pod, cfg)

	nodeScores := make([]placement.NodeScore, 0, len(req.NodeStats))
	var bestNodeScore float64
	var bestNodeName string
	for _, nodeStat := range req.NodeStats {
		if !nodeStat.Candidate {
			continue // not a target; rebalance requests list it only so the decider sees every pod's node
		}
		var score float64
		util, ok := Utilization(nodeStat, pod, resources)
		if !Fits(nodeStat, pod) {
			score = 0 // known even when usage isn't, e.g. a GPU pod on a node without GPUs
		} else if !ok {
			score = cfg.UnknownScore
		} else if !Allowed(util, strategy, cfg) {
			score = 0
		} else {
			switch strategy {
			case string(orchestrationv1alpha1.PlacementStrategyPacked):
				score = packedScore(util)
			case string(orchestrationv1alpha1.PlacementStrategySpread):
				score = spreadScore(nodeStat, util, counts, cfg)
			default:
				score = balancedScore(util, cfg)
			}
		}
		score *= bestFit(nodeStat, smallest, cfg)
		nodeScores = append(nodeScores, placement.NodeScore{NodeName: nodeStat.Name, Score: score})
		if bestNodeName == "" || score > bestNodeScore {
			bestNodeScore = score
			bestNodeName = nodeStat.Name
		}
	}
	if bestNodeName == "" {
		return nodeScores, fmt.Sprintf("%s: no candidate nodes", strategy)
	}
	reason := fmt.Sprintf("%s: %s best (score %.0f)", strategy, bestNodeName, bestNodeScore)

	return nodeScores, reason
}
