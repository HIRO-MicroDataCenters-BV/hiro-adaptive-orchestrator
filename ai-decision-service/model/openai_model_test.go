package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/rebalance"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/scorer"
	orchestrationv1alpha1 "github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/api/v1alpha1"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	openAITestPath  = "/v1/chat/completions"
	openAITestModel = "qwen3:8b"
)

func TestBuildLLMPlacementFacts(t *testing.T) {
	req := kevTestRequest(
		inZone(nodeStat("sample-worker", 4000, 200, 8<<30, 1<<30, 1, true), "zone-a"),
		placement.NodeStat{Name: "sample-worker2", Candidate: true},               // no usage data
		inZone(nodeStat("sample-worker3", 4000, 0, 8<<30, 0, 2, false), "zone-a"), // left out, but its pods count in zone-a
	)
	// The JSON the LLM reads: usage with the pod placed, so 250m of 4000m CPU and 1088Mi of 8Gi memory on sample-worker.
	want := `{"strategy":"Spread","pod":{"requests":{"cpu":"50m","memory":"64Mi"}},"nodes":[` +
		`{"name":"sample-worker","usagePercentWithPod":{"cpu":6,"memory":13},` +
		`"zone":"zone-a","appPodsInZone":3,"appPodsOnNode":1},` +
		`{"name":"sample-worker2","usage":"unknown"}]}`

	got, err := json.Marshal(buildLLMPlacementFacts(req, scorer.DefaultConfig()))
	if err != nil {
		t.Fatalf("could not encode the facts: %v", err)
	}
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestBuildLLMPlacementFactsUnitSizes(t *testing.T) {
	const gpu, gpuMemory = "example.com/gpu", "example.com/gpu.memory"
	cfg := scorer.DefaultConfig()
	cfg.UnitSizeLabels = []string{gpu + "=" + gpuMemory}
	labelled := nodeStat("sample-worker", 4000, 0, 8<<30, 0, 0, true)
	labelled.Labels = map[string]string{gpuMemory: "15360"}
	req := kevTestRequest(labelled, nodeStat("sample-worker2", 4000, 0, 8<<30, 0, 0, true))
	req.Pod.Spec.Containers[0].Resources.Requests[gpu] = resource.MustParse("1")

	facts := buildLLMPlacementFacts(req, cfg)
	if got := facts.Pod.Requests[gpu]; got.String() != "1" {
		t.Errorf("pod requests %s = %s, want 1", gpu, got.String())
	}
	if got := facts.Nodes[0].UnitSizes[gpu]; got != 15360 {
		t.Errorf("sample-worker unit size = %v, want 15360", got)
	}
	if facts.Nodes[1].UnitSizes != nil {
		t.Errorf("sample-worker2 has no label, want no unit sizes, got %v", facts.Nodes[1].UnitSizes)
	}
}

// chatReply wraps content the way an OpenAI-style API returns the model's message.
func chatReply(content string) string {
	reply, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": chatMessage{Role: "assistant", Content: content}}},
	})
	return string(reply)
}

// fakeOpenAI starts a stand-in for an OpenAI-style API: it checks the path and model,
// hands what was sent to checkSent when given, then replies with reply.
func fakeOpenAI(t *testing.T, reply string, checkSent func(sent chatRequest)) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sent chatRequest
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("could not decode the request sent to the model: %v", err)
		}
		if r.URL.Path != openAITestPath || sent.Model != openAITestModel {
			t.Errorf("got %s with model %q, want %s with model %q", r.URL.Path, sent.Model, openAITestPath, openAITestModel)
		}
		if checkSent != nil {
			checkSent(sent)
		}
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// openAITestDecider returns an OpenAICompatibleDecider that calls baseURL.
func openAITestDecider(baseURL string) *OpenAICompatibleDecider {
	return NewOpenAICompatibleDecider(Config{
		BaseURL:   baseURL,
		Path:      openAITestPath,
		ModelName: openAITestModel,
		Timeout:   kevTestTimeout,
	}, scorer.DefaultConfig(), discardLog)
}

func TestOpenAIDecidePlacement(t *testing.T) {
	cases := []struct {
		name       string
		reply      string
		wantErr    bool
		wantScores []placement.NodeScore
		wantReason string
	}{
		{
			name: "good answer",
			reply: chatReply(`{"nodeScores":[{"nodeName":"sample-worker","score":30},` +
				`{"nodeName":"sample-worker2","score":80}],"reason":"lower usage"}`),
			wantScores: []placement.NodeScore{{NodeName: "sample-worker", Score: 30}, {NodeName: "sample-worker2", Score: 80}},
			wantReason: "Spread: lower usage",
		},
		{name: "no choices", reply: `{"choices":[]}`, wantErr: true},
		{name: "answer is not the JSON asked for", reply: chatReply("sample-worker2 is best"), wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			decider := openAITestDecider(fakeOpenAI(t, c.reply, nil).URL)
			req := kevTestRequest(
				nodeStat("sample-worker", 4000, 200, 8<<30, 1<<30, 1, true),
				nodeStat("sample-worker2", 8000, 1000, 16<<30, 2<<30, 0, true),
			)

			got, err := decider.DecidePlacement(context.Background(), req)
			if c.wantErr {
				if err == nil || !strings.Contains(err.Error(), req.RequestID) {
					t.Errorf("got error %v, want one naming requestId %q", err, req.RequestID)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got.NodeScores, c.wantScores) || got.Reason != c.wantReason {
				t.Errorf("got %v %q, want %v %q", got.NodeScores, got.Reason, c.wantScores, c.wantReason)
			}
		})
	}
}

func TestOpenAIDecideRebalance(t *testing.T) {
	req := placement.DecisionRequest{
		RequestID: "test-decision",
		NodeStats: []placement.NodeStat{
			nodeStat("sample-worker", 4000, 200, 8<<30, 1<<30, 1, true),
			nodeStat("sample-worker2", 8000, 1000, 16<<30, 2<<30, 0, true),
		},
		RebalanceContext: &placement.RebalanceContext{
			CurrentPlacements: []placement.PodPlacement{{PodName: "web-1", NodeName: "sample-worker", Phase: "Running"}},
			PDB:               &placement.RebalancePDB{Name: "web", AllowedDisruptions: 0}, // blocks Move
		},
	}
	cfg := rebalance.DefaultConfig()
	cfg.GrowAbove = 0.75 // not the default, so the check below proves the policy comes from the settings
	assessment := rebalance.Assess(req, time.Now(), cfg)
	if len(assessment.Blocked()) == 0 {
		t.Fatal("the test request must block something, so the prompt check below means something")
	}
	wantPolicy := fmt.Sprintf(openAIRebalancePolicy, "75%", "60%", "50%")
	cases := []struct {
		name    string
		reply   string
		wantErr bool
		want    placement.RebalanceDecisionResponse
	}{
		{
			name: "good answer",
			reply: chatReply(`{"action":"AdjustReplicas","podName":"","targetNode":"","targetReplicas":3,` +
				`"containerName":"","targetCpu":"","targetMemory":"","improvement":40,"reason":"more load"}`),
			want: placement.RebalanceDecisionResponse{Action: orchestrationv1alpha1.RebalanceActionAdjustReplicas,
				TargetReplicas: 3, Improvement: 40, Reason: "more load"},
		},
		{name: "answer is not the JSON asked for", reply: chatReply("scale up"), wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := fakeOpenAI(t, c.reply, func(sent chatRequest) {
				if len(sent.Messages) != 2 {
					t.Errorf("got %d messages, want the instructions and the facts", len(sent.Messages))
					return
				}
				if !strings.Contains(sent.Messages[0].Content, wantPolicy) {
					t.Errorf("the instructions do not hold the app policy from the settings:\n%s", wantPolicy)
				}
				for _, reason := range assessment.Blocked() {
					if !strings.Contains(sent.Messages[0].Content, reason) {
						t.Errorf("the instructions do not say %q is blocked", reason)
					}
				}
				if !strings.Contains(sent.Messages[1].Content, `"podName":"web-1"`) {
					t.Error("the whole request was not sent as the facts")
				}
			})

			got, err := openAITestDecider(srv.URL).DecideRebalance(context.Background(), req, assessment)
			if c.wantErr {
				if err == nil || !strings.Contains(err.Error(), req.RequestID) {
					t.Errorf("got error %v, want one naming requestId %q", err, req.RequestID)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestChatSendsReasoningEffortOnlyWhenSet(t *testing.T) {
	// empty: the field is left out of the JSON, so an API that rejects it never sees it
	if body, _ := json.Marshal(chatRequest{}); strings.Contains(string(body), "reasoning_effort") {
		t.Errorf("an empty reasoning effort was sent: %s", body)
	}
	// set: it reaches the model
	srv := fakeOpenAI(t, chatReply(`{"nodeScores":[],"reason":""}`), func(sent chatRequest) {
		if sent.ReasoningEffort != "none" {
			t.Errorf("got reasoning_effort %q, want %q", sent.ReasoningEffort, "none")
		}
	})
	decider := openAITestDecider(srv.URL)
	decider.cfg.ReasoningEffort = "none"
	if _, err := decider.DecidePlacement(context.Background(), kevTestRequest()); err != nil {
		t.Fatalf("unexpected error: %v", err) // also proves the call happened, so the check above ran
	}
}
