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
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	promapi "github.com/prometheus/client_golang/api"
	promv1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// DefaultPrometheusTimeout limits all queries of one request.
const DefaultPrometheusTimeout = 3 * time.Second

// Prometheus is the UsageHistory of any server with the Prometheus query API that scrapes the kubelet's cAdvisor.
type Prometheus struct {
	API     promv1.API
	Timeout time.Duration
}

// NewPrometheus returns a source for the Prometheus at url.
func NewPrometheus(url string, timeout time.Duration) (Prometheus, error) {
	client, err := promapi.NewClient(promapi.Config{Address: url})
	if err != nil {
		return Prometheus{}, fmt.Errorf("prometheus client for %q: %w", url, err)
	}
	return Prometheus{API: promv1.NewAPI(client), Timeout: timeout}, nil
}

// ContainersHistory runs one query per value; a failed one leaves out just its own value.
func (p Prometheus) ContainersHistory(ctx context.Context, namespace string, pods []string,
	longTermWindow, recentWindow time.Duration) (map[string]map[string]ContainerHistory, error) {
	if len(pods) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()

	names := make([]string, len(pods))
	for i := range pods {
		names[i] = regexp.QuoteMeta(pods[i])
	}
	sel := fmt.Sprintf(`namespace=%q,pod=~%q,container!="",container!="POD"`, namespace, strings.Join(names, "|"))
	longTerm := model.Duration(longTermWindow).String()

	history := map[string]map[string]ContainerHistory{}
	var errs []error
	query := func(value, promql string, set func(*ContainerHistory, float64)) {
		v, _, err := p.API.Query(ctx, promql, time.Now())
		if err != nil {
			errs = append(errs, fmt.Errorf("%s query: %w", value, err))
			return
		}
		vec, _ := v.(model.Vector)
		for _, sample := range vec {
			if math.IsNaN(float64(sample.Value)) {
				continue // a NaN answer is unknown, never a value in the request
			}
			pod, container := string(sample.Metric["pod"]), string(sample.Metric["container"])
			if history[pod] == nil {
				history[pod] = map[string]ContainerHistory{}
			}
			h, found := history[pod][container]
			if !found {
				h.UsedLongTermPeak = corev1.ResourceList{}
			}
			set(&h, float64(sample.Value))
			history[pod][container] = h
		}
	}

	cpu := func(cores float64) resource.Quantity {
		return *resource.NewMilliQuantity(int64(math.Round(cores*1000)), resource.DecimalSI)
	}
	query("cpu recent average", fmt.Sprintf(
		// Only a container running both at the window's start and now: rate reads a younger one too low.
		`max by (pod, container) (rate(container_cpu_usage_seconds_total{%[1]s}[%[2]s])`+
			` and container_cpu_usage_seconds_total{%[1]s} offset %[2]s and container_cpu_usage_seconds_total{%[1]s})`,
		sel, model.Duration(recentWindow)), func(h *ContainerHistory, cores float64) {
		h.UsedRecentAverage = corev1.ResourceList{corev1.ResourceCPU: cpu(cores)}
	})
	query("cpu peak", fmt.Sprintf(
		`max by (pod, container) (quantile_over_time(0.95, rate(container_cpu_usage_seconds_total{%s}[5m])[%s:1m]))`,
		sel, longTerm), func(h *ContainerHistory, cores float64) {
		h.UsedLongTermPeak[corev1.ResourceCPU] = cpu(cores)
	})
	query("memory peak", fmt.Sprintf(
		`max by (pod, container) (max_over_time(container_memory_working_set_bytes{%s}[%s]))`,
		sel, longTerm), func(h *ContainerHistory, bytes float64) {
		h.UsedLongTermPeak[corev1.ResourceMemory] = *resource.NewQuantity(int64(bytes), resource.BinarySI)
	})
	query("cpu throttled", fmt.Sprintf(
		`sum by (pod, container) (increase(container_cpu_cfs_throttled_periods_total{%[1]s}[%[2]s]))`+
			// At least 1 period: a container idle all window ran no periods, so it was never throttled (0, not 0/0).
			` / clamp_min(sum by (pod, container) (increase(container_cpu_cfs_periods_total{%[1]s}[%[2]s])), 1)`,
		sel, longTerm), func(h *ContainerHistory, share float64) {
		h.CPUThrottledLongTerm = &share
	})
	return history, errors.Join(errs...)
}
