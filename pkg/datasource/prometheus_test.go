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

package datasource

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// Each is text found in only one of the queries.
const (
	recentAverageQuery    = " offset "
	cpuPeakQuery          = "quantile_over_time"
	memoryQuery           = "container_memory_working_set_bytes"
	throttledQuery        = "container_cpu_cfs_throttled_periods_total"
	throttledSecondsQuery = "container_cpu_cfs_throttled_seconds_total"
)

// fakePrometheus answers a query containing a key of values with that value for web-1/app,
// and any other query with HTTP 500. It records every query it gets.
func fakePrometheus(t *testing.T, values map[string]string, delay, timeout time.Duration) (Prometheus, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.FormValue("query")
		mu.Lock()
		queries = append(queries, q)
		mu.Unlock()
		time.Sleep(delay)
		for metric, v := range values {
			if strings.Contains(q, metric) {
				_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
					`{"metric":{"pod":"web-1","container":"app"},"value":[0,%q]}]}}`, v)
				return
			}
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPrometheus(srv.URL, timeout)
	if err != nil {
		t.Fatalf("NewPrometheus: %v", err)
	}
	return p, &queries
}

func TestPrometheus_FillsEachValueFromItsOwnQuery(t *testing.T) {
	all := map[string]string{
		recentAverageQuery: "0.007", cpuPeakQuery: "0.00412", memoryQuery: "13950976", throttledQuery: "0.25",
		throttledSecondsQuery: "2.5",
	}
	tests := []struct {
		name           string
		values         map[string]string
		delay, timeout time.Duration
		want           string // null when unknown
		wantErr        bool
	}{
		{"every value", all, 0, time.Second,
			`{"UsedRecentAverage":{"cpu":"7m"},"UsedLongTermPeak":{"cpu":"4m","memory":"13624Ki"},` +
				`"CPUThrottledLongTermShare":0.25,"CPUThrottledLongTermSeconds":2.5}`, false},
		{"failed queries leave out only their values",
			map[string]string{cpuPeakQuery: "0.00412", throttledQuery: "0.25"}, 0, time.Second,
			`{"UsedRecentAverage":null,"UsedLongTermPeak":{"cpu":"4m"},"CPUThrottledLongTermShare":0.25,` +
				`"CPUThrottledLongTermSeconds":null}`, true},
		{"a NaN answer stays unknown",
			map[string]string{
				recentAverageQuery: "0.007", cpuPeakQuery: "0.00412", memoryQuery: "13950976", throttledQuery: "NaN",
				throttledSecondsQuery: "2.5",
			},
			0, time.Second, `{"UsedRecentAverage":{"cpu":"7m"},"UsedLongTermPeak":{"cpu":"4m","memory":"13624Ki"},` +
				`"CPUThrottledLongTermShare":null,"CPUThrottledLongTermSeconds":2.5}`, false},
		{"too slow leaves everything unknown", all, 300 * time.Millisecond, 50 * time.Millisecond,
			`{"UsedRecentAverage":null,"UsedLongTermPeak":null,"CPUThrottledLongTermShare":null,` +
				`"CPUThrottledLongTermSeconds":null}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := fakePrometheus(t, tc.values, tc.delay, tc.timeout)
			history, err := p.ContainersHistory(context.Background(), "shop", []string{"web-1"}, time.Hour, 10*time.Minute)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if got, _ := json.Marshal(history["web-1"]["app"]); string(got) != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestPrometheus_NodesUsedRecentAverage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[`+
			`{"metric":{"namespace":"shop","pod":"web-1","container":"app"},"value":[0,"0.1"]},`+
			`{"metric":{"namespace":"shop","pod":"web-1","container":"sidecar"},"value":[0,"0.02"]},`+
			`{"metric":{"namespace":"shop","pod":"web-2","container":"app"},"value":[0,"0.3"]},`+
			`{"metric":{"namespace":"other","pod":"web-1","container":"app"},"value":[0,"5"]}]}}`)
	}))
	t.Cleanup(srv.Close)
	p, err := NewPrometheus(srv.URL, time.Second)
	if err != nil {
		t.Fatalf("NewPrometheus: %v", err)
	}

	got, err := p.NodesUsedRecentAverage(context.Background(), map[string][]types.NamespacedName{
		"node-a": {{Namespace: "shop", Name: "web-1"}},
		"node-b": {{Namespace: "shop", Name: "web-2"}},
		"node-c": {{Namespace: "shop", Name: "web-3"}}, // no data
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("NodesUsedRecentAverage: %v", err)
	}
	// other/web-1 shares a name with a pod on node-a but isn't given, so it isn't counted.
	a, b := got["node-a"], got["node-b"]
	if a.Cpu().String() != "120m" || b.Cpu().String() != "300m" || len(got) != 2 {
		t.Errorf("got %v, want node-a 120m (both containers), node-b 300m, node-c missing", got)
	}
}

func TestPrometheus_SelectsTheNamedPodsAndWindow(t *testing.T) {
	p, queries := fakePrometheus(t, nil, 0, time.Second)
	_, _ = p.ContainersHistory(context.Background(), "shop", []string{"web-1", "web.2"}, time.Hour, 10*time.Minute)
	if len(*queries) != 5 {
		t.Fatalf("queries = %d, want 5", len(*queries))
	}
	for _, q := range *queries {
		// The dot is escaped, so "web.2" can't match some other pod such as "webx2".
		if !strings.Contains(q, `namespace="shop",pod=~"web-1|web\\.2"`) {
			t.Errorf("query %q doesn't select the named pods", q)
		}
		window := "[1h"
		if strings.Contains(q, recentAverageQuery) {
			window = "[10m"
		}
		if !strings.Contains(q, window) {
			t.Errorf("query %q doesn't cover %s]", q, window)
		}
	}
}
