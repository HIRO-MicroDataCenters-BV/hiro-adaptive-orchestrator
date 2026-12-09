package model

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/rebalance"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/scorer"
	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
)

// ProviderOpenAICompatible selects any LLM served through an OpenAI-style chat completions API.
const ProviderOpenAICompatible = "openai-compatible"

// openAIPlacementInstructions tells any LLM how to score; the facts come as JSON in the user message.
const openAIPlacementInstructions = `You choose the node for a new Kubernetes pod.
You get the placement strategy, the pod's requests, and each candidate node's usage as it would be with the pod placed.
Nodes the pod can't go to are already left out.
Score every candidate from 0 to 100; the best node gets the highest score.
- Balanced: no node should become a hotspot. Prefer the node whose busiest resource is lowest.
- Packed: fill nodes already in use so others stay empty. Prefer the fuller node.
- Spread: keep this app's pods apart. Prefer fewer of this app's pods in the node's zone, then fewer on the node, ` +
	`then the less busy node.
A node's unitSizes is the size of one unit of a resource the pod asks for, such as one GPU's memory. ` +
	`Prefer the smallest unit, so bigger ones stay free for pods that need them.
A node with unknown usage may still be chosen, but it is less certain.`

// openAIRebalanceInstructions tells any LLM how to review a running app and how to read the request, which comes as
// JSON; the app policy and what's blocked are added per request.
const openAIRebalanceInstructions = `You decide whether to change a running Kubernetes app, and how.
You get the whole request as JSON. Answer with one action:
- NoOp: change nothing. Right whenever nothing clearly needs to change.
- Move: move podName, a pod in rebalanceContext.currentPlacements, to targetNode,
  a node in nodeStats with candidate true and condition Ready "True".
- AdjustReplicas: set targetReplicas, within rebalanceContext.workload.minReplicas..maxReplicas.
- AdjustResources: set targetCpu and/or targetMemory (e.g. "500m", "512Mi") for containerName.
Leave the fields the action doesn't use empty ("" or 0).
A pod on a node whose Ready isn't "True" must move first, when a healthy node can take it.
improvement: the expected gain, from 0 to 100.
The operator ignores a change below rebalanceContext.workload.improvementThreshold.
reason: one short sentence.

How to read the request:
- nodeStats[].resources: allocatable, requested and use per resource, in base units: cpu in millicores, memory in
  bytes. usedNow is the live reading, usedRecentAverage the average over rebalanceContext.recentWindow; null is unknown.
- A container's requests, limits and use are Kubernetes quantities, such as "50m" cpu or "64Mi" memory.
  usedRecentAverage is its average over rebalanceContext.recentWindow. usedLongTermPeak is the use its request must
  cover over rebalanceContext.longTermWindow: cpu's 95th percentile, memory's maximum. A missing value is unknown.
- cpuThrottledLongTermShare is the share of cpu periods throttled over longTermWindow (0-1), and
  cpuThrottledLongTermSeconds the time throttled: a high share with few seconds was a short burst.
- oomKilledLongTerm: the container was killed for running out of memory within longTermWindow.
- rebalanceContext.trigger is what started this review. For CPUThreshold and MemoryThreshold, value and threshold
  are shares of the allocatable of the node named in node.
- eaoProfile.verdict: RunNow, Hold (no new pods until holdUntil, as there's no energy) or Unknown.
- rebalanceContext.history lists past decisions, newest first.`

// openAIRebalancePolicy is the app policy, filled from the service's settings: grow above, shrink below, resize step.
const openAIRebalancePolicy = `App policy, as shares of a pod's request:
- More pods when most pods averaged above %[1]s of a request over recentWindow.
- A bigger request when a container's usedLongTermPeak is above %[1]s of its request, or it was killed for running
  out of memory: the new request is the current one plus %[3]s.
- One pod fewer only when, without it, every pod would average below %[2]s of each request.
- Without usedRecentAverage or usedLongTermPeak, don't change the app's size.
- Judge a node's load by its usedRecentAverage, not usedNow, so a short spike changes nothing.`

// chatRequest is an OpenAI-style chat completions request; only the fields used here.
type chatRequest struct {
	Model          string             `json:"model"`
	Messages       []chatMessage      `json:"messages"`
	ResponseFormat chatResponseFormat `json:"response_format"`
	// left out when empty, since some APIs reject it
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatResponseFormat asks the model to answer in exactly this JSON shape.
type chatResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema chatJSONSchema `json:"json_schema"`
}

type chatJSONSchema struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

// chatResponse is the model's reply; only the fields used here.
type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
}

// llmPlacementFacts is what the LLM reads, sent as JSON.
type llmPlacementFacts struct {
	Strategy string    `json:"strategy"`
	Pod      llmPod    `json:"pod"`
	Nodes    []llmNode `json:"nodes"`
}

// llmPod is what the pod asks for: every resource, as Kubernetes quantities.
type llmPod struct {
	Requests corev1.ResourceList `json:"requests"`
}

// llmNode is one candidate; usage is "unknown" when it can't be read, and then there are no percentages.
type llmNode struct {
	Name                string             `json:"name"`
	UsagePercentWithPod map[string]float64 `json:"usagePercentWithPod,omitempty"`
	UnitSizes           map[string]float64 `json:"unitSizes,omitempty"` // one unit's size, e.g. a GPU's memory
	Usage               string             `json:"usage,omitempty"`
	Zone                string             `json:"zone,omitempty"`
	AppPodsInZone       *int               `json:"appPodsInZone,omitempty"`
	AppPodsOnNode       *int               `json:"appPodsOnNode,omitempty"`
	EnergyWatts         *float64           `json:"energyWatts,omitempty"` // the node's power draw (Kepler); null today
}

// OpenAICompatibleDecider asks any LLM served through an OpenAI-style chat completions API.
type OpenAICompatibleDecider struct {
	cfg        Config
	scorerCfg  scorer.Config
	httpClient *http.Client
	log        *slog.Logger
}

var _ PlacementDecider = (*OpenAICompatibleDecider)(nil) // the build fails if it stops matching the interface

// NewOpenAICompatibleDecider returns a decider whose calls stop after cfg.Timeout.
func NewOpenAICompatibleDecider(cfg Config, scorerCfg scorer.Config, log *slog.Logger) *OpenAICompatibleDecider {
	return &OpenAICompatibleDecider{cfg: cfg, scorerCfg: scorerCfg,
		httpClient: &http.Client{Timeout: cfg.Timeout}, log: log}
}

// DecidePlacement asks the LLM to score every candidate node, in the reply shape it is given.
func (d *OpenAICompatibleDecider) DecidePlacement(ctx context.Context,
	req placement.DecisionRequest) (placement.DecisionResponse, error) {
	facts := buildLLMPlacementFacts(req, d.scorerCfg)
	names := make([]string, 0, len(facts.Nodes))
	for _, node := range facts.Nodes {
		names = append(names, node.Name)
	}
	var answer placement.DecisionResponse // the reply shape uses its JSON names, so it decodes straight in
	err := d.chat(ctx, req.RequestID, openAIPlacementInstructions, facts,
		"placement", placementReplySchema(names), &answer)
	if err != nil {
		return placement.DecisionResponse{}, err
	}
	answer.Reason = facts.Strategy + ": " + answer.Reason
	return answer, nil
}

// DecideRebalance asks the LLM for one action on the whole request, telling it the app policy from the settings
// and what the gates block right now.
func (d *OpenAICompatibleDecider) DecideRebalance(ctx context.Context, req placement.DecisionRequest,
	assessment rebalance.Assessment) (placement.RebalanceDecisionResponse, error) {
	policy := assessment.Config()
	instructions := openAIRebalanceInstructions + "\n\n" + fmt.Sprintf(openAIRebalancePolicy,
		percent(policy.GrowAbove), percent(policy.ShrinkBelow), percent(policy.ResizeStep))
	if blocked := assessment.Blocked(); len(blocked) > 0 {
		instructions += "\nBlocked right now:\n- " + strings.Join(blocked, "\n- ")
	}
	var answer placement.RebalanceDecisionResponse // the reply shape uses its JSON names, so it decodes straight in
	err := d.chat(ctx, req.RequestID, instructions, req, "rebalance", rebalanceReplySchema(), &answer)
	if err != nil {
		return placement.RebalanceDecisionResponse{}, err
	}
	return answer, nil
}

// chat sends instructions and facts (as JSON) to the LLM, and decodes its reply, which must follow schema, into answer.
func (d *OpenAICompatibleDecider) chat(ctx context.Context, requestID, instructions string, facts any,
	schemaName string, schema map[string]any, answer any) error {
	factsJSON, err := json.Marshal(facts)
	if err != nil {
		return fmt.Errorf("(requestId=%s) failed to encode the facts: %w", requestID, err)
	}
	chatReq := chatRequest{
		Model: d.cfg.ModelName,
		Messages: []chatMessage{
			{Role: "system", Content: instructions},
			{Role: "user", Content: string(factsJSON)},
		},
		ResponseFormat: chatResponseFormat{Type: "json_schema",
			JSONSchema: chatJSONSchema{Name: schemaName, Strict: true, Schema: schema}},
		ReasoningEffort: d.cfg.ReasoningEffort,
	}
	d.log.Debug("Sent request to the model", "requestId", requestID, "chatRequest", chatReq)

	var chatResp chatResponse
	if err := postJSON(ctx, d.httpClient, d.cfg.BaseURL+d.cfg.Path, d.cfg.APIKey, chatReq, &chatResp); err != nil {
		return fmt.Errorf("(requestId=%s) model call failed: %w", requestID, err)
	}
	if len(chatResp.Choices) == 0 {
		return fmt.Errorf("(requestId=%s) the model's reply has no choices", requestID)
	}
	content := chatResp.Choices[0].Message.Content
	d.log.Debug("Received answer from the model", "requestId", requestID, "content", content)
	if err := json.Unmarshal([]byte(content), answer); err != nil {
		return fmt.Errorf("(requestId=%s) the model's answer is not the JSON asked for: %w", requestID, err)
	}
	return nil
}

// buildLLMPlacementFacts describes each candidate with the pod placed, using the same numbers as the scorer.
func buildLLMPlacementFacts(req placement.DecisionRequest, scorerCfg scorer.Config) llmPlacementFacts {
	pod := scorer.PodRequests(req.Pod)
	resources := scorer.ScoredResources(req.AOProfile)
	zonePods := scorer.CountAppPodsPerZone(req.NodeStats, scorerCfg).ZoneCounts // all nodes, so non-candidates count too
	facts := llmPlacementFacts{
		Strategy: scorer.Strategy(req.AOProfile),
		Pod:      llmPod{Requests: scorer.PodResources(req.Pod)},
	}
	for _, nodeStat := range req.NodeStats {
		if !nodeStat.Candidate {
			continue
		}
		node := llmNode{Name: nodeStat.Name, AppPodsOnNode: nodeStat.AppPods, EnergyWatts: nodeStat.Energy}
		if zone := nodeStat.Labels[scorerCfg.ZoneLabel]; zone != "" {
			count := zonePods[zone]
			node.Zone, node.AppPodsInZone = zone, &count
		}
		util, known := scorer.Utilization(nodeStat, pod, resources)
		if known {
			node.UsagePercentWithPod = map[string]float64{}
			for resource, share := range util {
				node.UsagePercentWithPod[resource] = math.Round(100 * share)
			}
		} else {
			node.Usage = "unknown"
		}
		for name, want := range pod {
			if size, sized := scorer.UnitSize(nodeStat, name, scorerCfg); want > 0 && sized {
				if node.UnitSizes == nil {
					node.UnitSizes = map[string]float64{}
				}
				node.UnitSizes[name] = size
			}
		}
		facts.Nodes = append(facts.Nodes, node)
	}
	return facts
}

// placementReplySchema is the JSON shape the LLM must answer in; node names may only be the candidates.
func placementReplySchema(candidates []string) map[string]any {
	nodeScore := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"nodeName", "score"},
		"properties": map[string]any{
			"nodeName": map[string]any{"type": "string", "enum": candidates},
			"score":    map[string]any{"type": "number"},
		},
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"nodeScores", "reason"},
		"properties": map[string]any{
			"nodeScores": map[string]any{"type": "array", "items": nodeScore},
			"reason":     map[string]any{"type": "string"},
		},
	}
}

// rebalanceReplySchema is the JSON shape of one rebalance action; Defer, Reject and Escalate are left out,
// since a Defer counts toward escalation.
func rebalanceReplySchema() map[string]any {
	text := map[string]any{"type": "string"}
	number := map[string]any{"type": "number"}
	properties := map[string]any{
		"action": map[string]any{"type": "string", "enum": []orchestrationv1alpha1.RebalanceAction{
			orchestrationv1alpha1.RebalanceActionNoOp,
			orchestrationv1alpha1.RebalanceActionMove,
			orchestrationv1alpha1.RebalanceActionAdjustReplicas,
			orchestrationv1alpha1.RebalanceActionAdjustResources,
		}},
		"podName":        text,
		"targetNode":     text,
		"targetReplicas": map[string]any{"type": "integer"},
		"containerName":  text,
		"targetCpu":      text,
		"targetMemory":   text,
		"improvement":    number,
		"reason":         text,
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             slices.Sorted(maps.Keys(properties)), // strict mode needs every field listed
		"properties":           properties,
	}
}
