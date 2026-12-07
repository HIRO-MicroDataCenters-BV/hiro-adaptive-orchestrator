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

// Package datasource reads usage from other tools, one file per tool. A new tool implements
// LiveUsage, UsageHistory or both, and cmd/main.go picks it.
//
// It must never import internal/, so the AI service can use it too. What the operator publishes
// about itself is in internal/observability.
package datasource

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// LiveUsage reads what is used now. A resource the tool doesn't measure is left out.
type LiveUsage interface {
	// NodeUsage is one node's use.
	NodeUsage(ctx context.Context, node string) (corev1.ResourceList, error)
	// NodesUsage is every node's use, by node name.
	NodesUsage(ctx context.Context) (map[string]corev1.ResourceList, error)
	// ContainersUsage is every container's use in the namespace, by pod and container name.
	ContainersUsage(ctx context.Context, namespace string) (map[string]map[string]corev1.ResourceList, error)
}

// UsageHistory reads usage over a window of time.
type UsageHistory interface {
	// ContainersHistory is the named pods' history, by pod and container name. What couldn't be read
	// is left out and named in the error, so the rest is still usable.
	ContainersHistory(ctx context.Context, namespace string, pods []string,
		longTermWindow, recentWindow time.Duration) (map[string]map[string]ContainerHistory, error)
	// NodesUsedRecentAverage is each node's average use over recentWindow, by node name: its given pods added up.
	// A pod that didn't run the whole window is left out; a node with none is missing.
	NodesUsedRecentAverage(ctx context.Context, podsByNode map[string][]types.NamespacedName,
		recentWindow time.Duration) (map[string]corev1.ResourceList, error)
}

// ContainerHistory is one container's usage over time; what is unknown is left out.
type ContainerHistory struct {
	// UsedRecentAverage is the average use over recentWindow; left out for a container that didn't run all of it.
	UsedRecentAverage corev1.ResourceList
	// UsedLongTermPeak is the use a request has to cover: the 95th percentile of cpu, the maximum of memory.
	UsedLongTermPeak corev1.ResourceList
	// CPUThrottledLongTermShare is the share of CPU periods throttled, 0–1.
	CPUThrottledLongTermShare *float64
	// CPUThrottledLongTermSeconds is the time throttled; a high share with few seconds was a short burst.
	CPUThrottledLongTermSeconds *float64
}
