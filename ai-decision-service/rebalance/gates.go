package rebalance

import (
	"fmt"
	"slices"
	"time"

	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
)

// change is what an answer would do, so the gates can judge it.
type change struct {
	action         orchestrationv1alpha1.RebalanceAction
	addsPods       bool   // a move's replacement, a resize rollout or a scale-up
	source, target string // the nodes a moved pod leaves and lands on
}

// block is one thing a gate forbids right now; each field left empty matches any change.
type block struct {
	action   orchestrationv1alpha1.RebalanceAction // only this action
	addsPods bool                                  // only a change that starts new pods
	source   string                                // only a move off this node
	target   string                                // only a move onto this node
	reason   string
}

// gateInput is what every gate may read; classes tells which nodes are at risk.
type gateInput struct {
	req     placement.DecisionRequest
	now     time.Time
	cfg     Config
	classes map[string]nodeClass
}

// allGates run in this order, and the first matching block gives the reason; a new gate is one func added here.
var allGates = []func(gateInput) []block{cooldownGate, managedElsewhereGate, pdbGate, energyHoldGate, recentMovesGate}

// gates is every block from every gate, in gate order.
type gates []block

// applyGates works out what isn't safe or allowed right now.
func applyGates(req placement.DecisionRequest, now time.Time, cfg Config, classes map[string]nodeClass) gates {
	in := gateInput{req: req, now: now, cfg: cfg, classes: classes}
	g := make(gates, 0, len(allGates))
	for _, gate := range allGates {
		g = append(g, gate(in)...)
	}
	return g
}

// cooldownGate blocks every change until the cooldown ends.
func cooldownGate(in gateInput) []block {
	until := in.req.RebalanceContext.CooldownUntil
	if until == nil || !in.now.Before(until.Time) {
		return nil
	}
	return []block{{reason: "cooldown until " + until.UTC().Format(time.RFC3339)}}
}

// managedElsewhereGate blocks the replicas or resources another controller owns.
func managedElsewhereGate(in gateInput) []block {
	if in.req.AOProfile == nil {
		return nil
	}
	var blocks []block
	if in.req.AOProfile.Rebalancing.ReplicasExternallyManaged {
		blocks = append(blocks, block{action: orchestrationv1alpha1.RebalanceActionAdjustReplicas,
			reason: "replicas are externally managed"})
	}
	if in.req.AOProfile.Rebalancing.ResourcesExternallyManaged {
		blocks = append(blocks, block{action: orchestrationv1alpha1.RebalanceActionAdjustResources,
			reason: "resources are externally managed"})
	}
	return blocks
}

// pdbGate blocks a Move, which evicts a pod, while the PDB allows no disruption.
func pdbGate(in gateInput) []block {
	pdb := in.req.RebalanceContext.PDB
	if pdb == nil || pdb.AllowedDisruptions != 0 {
		return nil
	}
	return []block{{action: orchestrationv1alpha1.RebalanceActionMove,
		reason: fmt.Sprintf("PDB %s does not allow disruptions", pdb.Name)}}
}

// energyHoldGate blocks any change that starts new pods while the EAO holds them, as they would sit Pending.
func energyHoldGate(in gateInput) []block {
	why := eaoHoldReason(in.req.EAOProfile, in.now, in.cfg)
	if why == "" {
		return nil
	}
	return []block{{addsPods: true, reason: why}}
}

// recentMovesGate stops churn (taking a pod off a node a recent move filled, unless it's now at risk)
// and ping-pong (moving one back to a node a recent move emptied).
func recentMovesGate(in gateInput) []block {
	cutoff := in.now.Add(-in.cfg.FlipMoveActionWindow)
	var sources, targets []block
	for _, h := range in.req.RebalanceContext.History {
		// NewPodNode is set only when a replacement pod really appeared, so a wrong-node Failed Move counts too.
		if h.Action != orchestrationv1alpha1.RebalanceActionMove || h.NewPodNode == "" || !h.At.After(cutoff) {
			continue
		}
		if in.classes[h.NewPodNode] != classAtRisk {
			sources = append(sources, block{source: h.NewPodNode,
				reason: fmt.Sprintf("a recent move put a pod on %s", h.NewPodNode)})
		}
		if h.SourceNode != "" {
			targets = append(targets, block{target: h.SourceNode,
				reason: fmt.Sprintf("a recent move took a pod off %s", h.SourceNode)})
		}
	}
	return append(sources, targets...) // a move that matches both gets the churn reason
}

// blocks says why c isn't allowed now, or "" when it is; the first matching block wins.
func (g gates) blocks(c change) string {
	if isNoChange(c.action) {
		return ""
	}
	for _, b := range g {
		if b.matches(c) {
			return b.reason
		}
	}
	return ""
}

// matches is true when every field b sets agrees with c.
func (b block) matches(c change) bool {
	return (b.action == "" || b.action == c.action) &&
		(!b.addsPods || c.addsPods) &&
		(b.source == "" || b.source == c.source) &&
		(b.target == "" || b.target == c.target)
}

// blocksEverything is true when a block matches every change, such as a cooldown.
func (g gates) blocksEverything() bool {
	return slices.ContainsFunc(g, block.matchesAll)
}

// matchesAll is true when b sets no field, so it blocks every change.
func (b block) matchesAll() bool {
	return b.action == "" && !b.addsPods && b.source == "" && b.target == ""
}

// blockedReasons lists what is blocked right now, for the NoOp reason and a model's prompt;
// a block on one node only limits some moves, so it isn't listed.
func (g gates) blockedReasons() []string {
	var reasons []string
	for _, b := range g {
		switch {
		case b.source != "" || b.target != "":
			continue
		case b.action != "":
			reasons = append(reasons, fmt.Sprintf("%s: %s", b.action, b.reason))
		case b.addsPods:
			reasons = append(reasons, "new pods: "+b.reason)
		default:
			reasons = append(reasons, b.reason)
		}
	}
	return reasons
}

// changeOf describes what response would do; an action it doesn't know is assumed to add pods.
func changeOf(resp placement.RebalanceDecisionResponse, req placement.DecisionRequest) change {
	c := change{action: resp.Action}
	switch resp.Action {
	case orchestrationv1alpha1.RebalanceActionMove:
		pod, _ := findPod(req.RebalanceContext.CurrentPlacements, resp.PodName)
		c.addsPods, c.source, c.target = true, pod.NodeName, resp.TargetNode
	case orchestrationv1alpha1.RebalanceActionAdjustReplicas:
		w := req.RebalanceContext.Workload
		c.addsPods = w != nil && resp.TargetReplicas > w.Replicas
	default:
		c.addsPods = !isNoChange(resp.Action) // AdjustResources rolls out new pods
	}
	return c
}

// isNoChange reports whether action a leaves the workload as it is.
func isNoChange(a orchestrationv1alpha1.RebalanceAction) bool {
	switch a {
	case orchestrationv1alpha1.RebalanceActionNoOp,
		orchestrationv1alpha1.RebalanceActionDefer,
		orchestrationv1alpha1.RebalanceActionReject,
		orchestrationv1alpha1.RebalanceActionEscalate:
		return true
	}
	return false
}

// eaoHoldReason says why the EAO's fresh verdict holds new pods now, or "" when it doesn't.
func eaoHoldReason(eao *placement.EAOProfileContext, now time.Time, cfg Config) string {
	if eao == nil || eao.Verdict != placement.EAOVerdictHold {
		return ""
	}
	lastUpdated, err := time.Parse(time.RFC3339, eao.LastUpdated)
	if err != nil || now.Sub(lastUpdated) > cfg.EAOStaleAfter {
		return ""
	}
	if eao.HoldUntil != nil {
		return "EAO holds until " + eao.HoldUntil.UTC().Format(time.RFC3339)
	}
	return "EAO holds the workload for lack of energy"
}
