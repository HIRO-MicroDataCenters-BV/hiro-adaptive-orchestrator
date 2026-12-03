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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	cpuMetric       = "container_cpu_usage_seconds_total"
	memoryMetric    = "container_memory_working_set_bytes"
	throttledMetric = "container_cpu_cfs_throttled_periods_total"
)

// fakePrometheus answers a query naming a metric in values with that value for web-1/app,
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
	all := map[string]string{cpuMetric: "0.00412", memoryMetric: "13950976", throttledMetric: "0.25"}
	tests := []struct {
		name                   string
		values                 map[string]string
		delay, timeout         time.Duration
		cpu, memory, throttled string // "" when unknown
		wantErr                bool
	}{
		{"all three", all, 0, time.Second, "4m", "13624Ki", "0.25", false},
		{"a failed query leaves out only its value",
			map[string]string{cpuMetric: "0.00412", throttledMetric: "0.25"}, 0, time.Second, "4m", "", "0.25", true},
		{"a NaN answer stays unknown",
			map[string]string{cpuMetric: "0.00412", memoryMetric: "13950976", throttledMetric: "NaN"}, 0, time.Second,
			"4m", "13624Ki", "", false},
		{"too slow leaves everything unknown", all, 300 * time.Millisecond, 50 * time.Millisecond, "", "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := fakePrometheus(t, tc.values, tc.delay, tc.timeout)
			history, err := p.ContainersHistory(context.Background(), "shop", []string{"web-1"}, time.Hour)
			if (err != nil) != tc.wantErr {
				t.Errorf("err = %v, want an error: %v", err, tc.wantErr)
			}
			got := history["web-1"]["app"]
			var cpu, memory, throttled string
			if q, ok := got.Peak[corev1.ResourceCPU]; ok {
				cpu = q.String()
			}
			if q, ok := got.Peak[corev1.ResourceMemory]; ok {
				memory = q.String()
			}
			if got.CPUThrottled != nil {
				throttled = fmt.Sprint(*got.CPUThrottled)
			}
			if cpu != tc.cpu || memory != tc.memory || throttled != tc.throttled {
				t.Errorf("cpu %q memory %q throttled %q, want %q %q %q",
					cpu, memory, throttled, tc.cpu, tc.memory, tc.throttled)
			}
		})
	}
}

func TestPrometheus_SelectsOnlyTheNamedPods(t *testing.T) {
	p, queries := fakePrometheus(t, nil, 0, time.Second)
	_, _ = p.ContainersHistory(context.Background(), "shop", []string{"web-1", "web.2"}, time.Hour)
	if len(*queries) != 3 {
		t.Fatalf("queries = %d, want 3", len(*queries))
	}
	for _, q := range *queries {
		// The dot is escaped, so "web.2" can't match some other pod such as "webx2".
		if !strings.Contains(q, `namespace="shop",pod=~"web-1|web\\.2"`) {
			t.Errorf("query %q doesn't select the named pods", q)
		}
	}
}
