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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metricsv "k8s.io/metrics/pkg/client/clientset/versioned"
)

// MetricsServer is the LiveUsage of the metrics.k8s.io API, served by metrics-server
// or a replacement such as prometheus-adapter.
type MetricsServer struct {
	Client metricsv.Interface
}

func (m MetricsServer) NodeUsage(ctx context.Context, node string) (corev1.ResourceList, error) {
	nodeMetrics, err := m.Client.MetricsV1beta1().NodeMetricses().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return nodeMetrics.Usage, nil
}

func (m MetricsServer) NodesUsage(ctx context.Context) (map[string]corev1.ResourceList, error) {
	list, err := m.Client.MetricsV1beta1().NodeMetricses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	used := make(map[string]corev1.ResourceList, len(list.Items))
	for i := range list.Items {
		used[list.Items[i].Name] = list.Items[i].Usage
	}
	return used, nil
}

func (m MetricsServer) ContainersUsage(ctx context.Context,
	namespace string) (map[string]map[string]corev1.ResourceList, error) {
	list, err := m.Client.MetricsV1beta1().PodMetricses(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	used := make(map[string]map[string]corev1.ResourceList, len(list.Items))
	for i := range list.Items {
		containers := make(map[string]corev1.ResourceList, len(list.Items[i].Containers))
		for _, c := range list.Items[i].Containers {
			containers[c.Name] = c.Usage
		}
		used[list.Items[i].Name] = containers
	}
	return used, nil
}
