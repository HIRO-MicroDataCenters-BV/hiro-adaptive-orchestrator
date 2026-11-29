package model

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"

	corev1 "k8s.io/api/core/v1"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/scorer"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
)

// ProviderOpenAICompatible selects any LLM served through an OpenAI-style chat completions API.
const ProviderOpenAICompatible = "openai-compatible"

// openAIPlacementInstructions tells any LLM how to score; the facts come as JSON in the user message.
const openAIPlacementInstructions = `You choose the node for a new Kubernetes pod.
You get the placement strategy, the pod's size, and each candidate node's usage as it would be with the pod placed.
Nodes the pod can't go to are already left out.
Score every candidate from 0 to 100; the best node gets the highest score.
- Balanced: no node should become a hotspot. Prefer the node whose busiest resource is lowest.
- Packed: fill nodes already in use so others stay empty. Prefer the fuller node.
- Spread: keep this app's pods apart. Prefer fewer of this app's pods in the node's zone, then fewer on the node, ` +
	`then the less busy node.
A node with unknown usage may still be chosen, but it is less certain.`

// chatRequest is an OpenAI-style chat completions request; only the fields used here.
type chatRequest struct {
	Model          string             `json:"model"`
	Messages       []chatMessage      `json:"messages"`
	ResponseFormat chatResponseFormat `json:"response_format"`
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

type llmPod struct {
	CPUMillicores int64 `json:"cpuMillicores"`
	MemoryMiB     int64 `json:"memoryMiB"`
}

// llmNode is one candidate; usage is "unknown" when it can't be read, and then there are no percentages.
type llmNode struct {
	Name                string             `json:"name"`
	UsagePercentWithPod map[string]float64 `json:"usagePercentWithPod,omitempty"`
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
	factsJSON, err := json.Marshal(facts)
	if err != nil {
		return placement.DecisionResponse{}, fmt.Errorf("(requestId=%s) failed to encode the facts: %w", req.RequestID, err)
	}
	names := make([]string, 0, len(facts.Nodes))
	for _, node := range facts.Nodes {
		names = append(names, node.Name)
	}
	chatReq := chatRequest{
		Model: d.cfg.ModelName,
		Messages: []chatMessage{
			{Role: "system", Content: openAIPlacementInstructions},
			{Role: "user", Content: string(factsJSON)},
		},
		ResponseFormat: chatResponseFormat{Type: "json_schema",
			JSONSchema: chatJSONSchema{Name: "placement", Strict: true, Schema: placementReplySchema(names)}},
	}
	d.log.Debug("Sent request to the model", "requestId", req.RequestID, "chatRequest", chatReq)

	var chatResp chatResponse
	err = postJSON(ctx, d.httpClient, d.cfg.BaseURL+d.cfg.Path, d.cfg.APIKey, chatReq, &chatResp)
	if err != nil {
		return placement.DecisionResponse{}, fmt.Errorf("(requestId=%s) model call failed: %w", req.RequestID, err)
	}
	if len(chatResp.Choices) == 0 {
		return placement.DecisionResponse{}, fmt.Errorf("(requestId=%s) the model's reply has no choices", req.RequestID)
	}
	content := chatResp.Choices[0].Message.Content
	d.log.Debug("Received answer from the model", "requestId", req.RequestID, "content", content)

	var answer placement.DecisionResponse // the reply shape uses its JSON names, so it decodes straight in
	if err := json.Unmarshal([]byte(content), &answer); err != nil {
		return placement.DecisionResponse{},
			fmt.Errorf("(requestId=%s) the model's answer is not the JSON asked for: %w", req.RequestID, err)
	}
	answer.Reason = facts.Strategy + ": " + answer.Reason
	return answer, nil
}

// buildLLMPlacementFacts describes each candidate with the pod placed, using the same numbers as the scorer.
func buildLLMPlacementFacts(req placement.DecisionRequest, scorerCfg scorer.Config) llmPlacementFacts {
	pod := scorer.PodRequests(req.Pod)
	resources := scorer.ScoredResources(req.AOProfile)
	zonePods := scorer.CountAppPodsPerZone(req.NodeStats, scorerCfg).ZoneCounts // all nodes, so non-candidates count too
	facts := llmPlacementFacts{
		Strategy: scorer.Strategy(req.AOProfile),
		Pod: llmPod{
			CPUMillicores: pod[corev1.ResourceCPU.String()],
			MemoryMiB:     pod[corev1.ResourceMemory.String()] / (1024 * 1024),
		},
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
