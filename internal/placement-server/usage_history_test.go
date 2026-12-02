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

package placementserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	cpuMetric       = "container_cpu_usage_seconds_total"
	memoryMetric    = "container_memory_working_set_bytes"
	throttledMetric = "container_cpu_cfs_throttled_periods_total"
)

// fakePrometheus answers a query naming a metric in values with that value for web-1/app,
// and any other query with HTTP 500. It records every query it gets.
func fakePrometheus(t *testing.T, values map[string]string, delay time.Duration) (string, *[]string) {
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
	return srv.URL, &queries
}

func podsNamed(names ...string) []corev1.Pod {
	pods := make([]corev1.Pod, len(names))
	for i, n := range names {
		pods[i] = corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: n}}
	}
	return pods
}

func TestPodUsage_FillsEachFieldFromItsOwnQuery(t *testing.T) {
	quarter := 0.25
	all := map[string]string{cpuMetric: "0.00412", memoryMetric: "13950976", throttledMetric: "0.25"}
	tests := []struct {
		name    string
		values  map[string]string
		delay   time.Duration
		timeout time.Duration
		want    ContainerInfo
	}{
		{"all three", all, 0, time.Second,
			ContainerInfo{CPUP95: "4m", MemoryMax: "13624Ki", CPUThrottled: &quarter}},
		{"a failed query empties only its field", map[string]string{cpuMetric: "0.00412", throttledMetric: "0.25"}, 0, time.Second,
			ContainerInfo{CPUP95: "4m", CPUThrottled: &quarter}},
		{"a NaN answer stays unknown", map[string]string{throttledMetric: "NaN"}, 0, time.Second,
			ContainerInfo{}},
		{"too slow leaves everything unknown", all, 300 * time.Millisecond, 50 * time.Millisecond,
			ContainerInfo{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := fakePrometheus(t, tc.values, tc.delay)
			src, err := NewUsageSource(url, time.Hour, tc.timeout)
			if err != nil {
				t.Fatalf("NewUsageSource: %v", err)
			}
			got := src.podUsage(context.Background(), "shop", podsNamed("web-1"))["web-1"]["app"]
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("usage = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestPodUsage_SelectsOnlyTheAppsPods(t *testing.T) {
	url, queries := fakePrometheus(t, nil, 0)
	src, _ := NewUsageSource(url, time.Hour, time.Second)
	src.podUsage(context.Background(), "shop", podsNamed("web-1", "web.2"))
	if len(*queries) != 3 {
		t.Fatalf("queries = %d, want 3", len(*queries))
	}
	for _, q := range *queries {
		// The dot is escaped, so "web.2" can't match some other pod such as "webx2".
		if !strings.Contains(q, `namespace="shop",pod=~"web-1|web\\.2"`) {
			t.Errorf("query %q doesn't select the app's pods", q)
		}
	}
}

func TestPodUsage_OffWithoutAURL(t *testing.T) {
	src, err := NewUsageSource("", time.Hour, time.Second)
	if err != nil {
		t.Fatalf("NewUsageSource: %v", err)
	}
	if got := src.podUsage(context.Background(), "shop", podsNamed("web-1")); got != nil {
		t.Errorf("usage = %v, want nil when Prometheus is off", got)
	}
}

func TestBuildCurrentPlacements_AddsUsageAndRecentOOMKills(t *testing.T) {
	now := time.Now()
	ended := func(reason string, ago time.Duration) *corev1.ContainerStateTerminated {
		return &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(now.Add(-ago))}
	}
	pod := func(name string, current, last *corev1.ContainerStateTerminated) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:                 "app",
				State:                corev1.ContainerState{Terminated: current},
				LastTerminationState: corev1.ContainerState{Terminated: last},
			}}},
		}
	}
	pods := []corev1.Pod{
		pod("oom-then-restarted", nil, ended("OOMKilled", time.Minute)),
		pod("oom-not-restarted-yet", ended("OOMKilled", time.Minute), nil),
		pod("oom-before-the-window", nil, ended("OOMKilled", 2*time.Hour)),
		pod("other-exit", nil, ended("Error", time.Minute)),
		pod("never-ended", nil, nil),
	}
	usage := map[string]map[string]ContainerInfo{"oom-then-restarted": {"app": {CPUP95: "4m", MemoryMax: "14Mi"}}}

	got := buildCurrentPlacements(pods, nil, usage, now.Add(-time.Hour))

	wantOOM := []bool{true, true, false, false, false}
	for i, p := range got {
		if c := p.Containers[0]; c.OOMKilled != wantOOM[i] {
			t.Errorf("%s: oomKilled = %v, want %v", p.PodName, c.OOMKilled, wantOOM[i])
		}
	}
	if c := got[0].Containers[0]; c.Name != "app" || c.CPUP95 != "4m" || c.MemoryMax != "14Mi" {
		t.Errorf("usage didn't land on its own container: %+v", c)
	}
	if c := got[1].Containers[0]; c.CPUP95 != "" || c.MemoryMax != "" {
		t.Errorf("another pod's usage leaked in: %+v", c)
	}
}
