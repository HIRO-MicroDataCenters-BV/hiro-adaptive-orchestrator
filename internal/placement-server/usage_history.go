package placementserver

import (
	"context"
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
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// DefaultUsageWindow is how far back each container's usage looks; a day covers a daily peak.
const DefaultUsageWindow = 24 * time.Hour

// DefaultPrometheusTimeout limits all usage queries of one request.
const DefaultPrometheusTimeout = 3 * time.Second

// UsageSource reads each container's usage over Window from Prometheus; a nil API means Prometheus is off.
type UsageSource struct {
	API     promv1.API
	Window  time.Duration
	Timeout time.Duration
}

// NewUsageSource returns a source for the Prometheus at url; an empty url leaves Prometheus off.
func NewUsageSource(url string, window, timeout time.Duration) (UsageSource, error) {
	s := UsageSource{Window: window, Timeout: timeout}
	if url == "" {
		return s, nil
	}
	client, err := promapi.NewClient(promapi.Config{Address: url})
	if err != nil {
		return s, fmt.Errorf("prometheus client for %q: %w", url, err)
	}
	s.API = promv1.NewAPI(client)
	return s, nil
}

// podUsage returns usage by pod and container name, with only the Prometheus fields set;
// nil when Prometheus is off. A failed query leaves just its own field empty.
func (s UsageSource) podUsage(ctx context.Context, namespace string, pods []corev1.Pod) map[string]map[string]ContainerInfo {
	if s.API == nil || len(pods) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()

	names := make([]string, len(pods))
	for i := range pods {
		names[i] = regexp.QuoteMeta(pods[i].Name)
	}
	sel := fmt.Sprintf(`namespace=%q,pod=~%q,container!="",container!="POD"`, namespace, strings.Join(names, "|"))
	win := model.Duration(s.Window).String()

	usage := map[string]map[string]ContainerInfo{}
	query := func(field, promql string, set func(*ContainerInfo, float64)) {
		v, _, err := s.API.Query(ctx, promql, time.Now())
		if err != nil {
			logf.FromContext(ctx).V(1).Info("builder: usage query failed, field left empty", "field", field, "err", err)
			return
		}
		vec, _ := v.(model.Vector)
		for _, sample := range vec {
			if math.IsNaN(float64(sample.Value)) {
				continue // a NaN answer is unknown, never a value in the request
			}
			pod, container := string(sample.Metric["pod"]), string(sample.Metric["container"])
			if usage[pod] == nil {
				usage[pod] = map[string]ContainerInfo{}
			}
			info := usage[pod][container]
			set(&info, float64(sample.Value))
			usage[pod][container] = info
		}
	}

	query("cpuP95", fmt.Sprintf(
		`max by (pod, container) (quantile_over_time(0.95, rate(container_cpu_usage_seconds_total{%s}[5m])[%s:1m]))`,
		sel, win), func(i *ContainerInfo, cores float64) {
		i.CPUP95 = resource.NewMilliQuantity(int64(math.Round(cores*1000)), resource.DecimalSI).String()
	})
	query("memoryMax", fmt.Sprintf(
		`max by (pod, container) (max_over_time(container_memory_working_set_bytes{%s}[%s]))`,
		sel, win), func(i *ContainerInfo, bytes float64) {
		i.MemoryMax = resource.NewQuantity(int64(bytes), resource.BinarySI).String()
	})
	query("cpuThrottled", fmt.Sprintf(
		`sum by (pod, container) (increase(container_cpu_cfs_throttled_periods_total{%[1]s}[%[2]s]))`+
			// At least 1 period: a container idle all window ran no periods, so it was never throttled (0, not 0/0).
			` / clamp_min(sum by (pod, container) (increase(container_cpu_cfs_periods_total{%[1]s}[%[2]s])), 1)`,
		sel, win), func(i *ContainerInfo, share float64) {
		i.CPUThrottled = &share
	})
	return usage
}
