package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/ai-decision-service/scorer"
	"github.com/HIRO-MicroDataCenters-BV/hiro-adaptive-orchestrator/pkg/placement"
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
	want := `{"strategy":"Spread","pod":{"cpuMillicores":50,"memoryMiB":64},"nodes":[` +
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

// chatReply wraps content the way an OpenAI-style API returns the model's message.
func chatReply(content string) string {
	reply, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": chatMessage{Role: "assistant", Content: content}}},
	})
	return string(reply)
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
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var sent chatRequest
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("could not decode the request sent to the model: %v", err)
				}
				if r.URL.Path != openAITestPath || sent.Model != openAITestModel {
					t.Errorf("got %s with model %q, want %s with model %q", r.URL.Path, sent.Model, openAITestPath, openAITestModel)
				}
				_, _ = w.Write([]byte(c.reply))
			}))
			t.Cleanup(srv.Close)
			decider := NewOpenAICompatibleDecider(Config{
				BaseURL:   srv.URL,
				Path:      openAITestPath,
				ModelName: openAITestModel,
				Timeout:   kevTestTimeout,
			}, scorer.DefaultConfig(), discardLog)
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
