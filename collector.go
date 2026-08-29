package main

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
	metricsclientset "k8s.io/metrics/pkg/client/clientset/versioned"
)

// GitPathAnnotation, when present on a Deployment, points at the YAML file
// (relative to a git repo root) that Deployment was applied from — e.g.
// "k8s/apps/api/deployment.yaml". Set with --open-pr to have recommendations
// filed as a PR against that file instead of (or alongside) a live patch.
const GitPathAnnotation = "rightsizing-recommender/git-path"

type ContainerTarget struct {
	Deployment string
	Container  string
	Selector   labels.Selector
	GitPath    string // from GitPathAnnotation, empty if not set

	ReqCPUMilli int64
	ReqMemBytes int64
	LimCPUMilli int64
	LimMemBytes int64

	CPUSamplesMilli []int64
	MemSamplesBytes []int64

	RestartCount int32
	SawOOMKilled bool
}

func discoverTargets(clientset kubernetes.Interface, namespace string) ([]*ContainerTarget, error) {
	deployments, err := clientset.AppsV1().Deployments(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	var targets []*ContainerTarget
	for i := range deployments.Items {
		d := &deployments.Items[i]
		sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil {
			continue
		}
		for _, c := range d.Spec.Template.Spec.Containers {
			targets = append(targets, &ContainerTarget{
				Deployment:  d.Name,
				Container:   c.Name,
				Selector:    sel,
				GitPath:     d.Annotations[GitPathAnnotation],
				ReqCPUMilli: quantityToMilli(c.Resources.Requests, corev1.ResourceCPU),
				ReqMemBytes: quantityToBytes(c.Resources.Requests, corev1.ResourceMemory),
				LimCPUMilli: quantityToMilli(c.Resources.Limits, corev1.ResourceCPU),
				LimMemBytes: quantityToBytes(c.Resources.Limits, corev1.ResourceMemory),
			})
		}
	}
	return targets, nil
}

func quantityToMilli(list corev1.ResourceList, name corev1.ResourceName) int64 {
	q, ok := list[name]
	if !ok {
		return 0
	}
	return q.MilliValue()
}

func quantityToBytes(list corev1.ResourceList, name corev1.ResourceName) int64 {
	q, ok := list[name]
	if !ok {
		return 0
	}
	return q.Value()
}

func collect(metricsClient metricsclientset.Interface, namespace string, targets []*ContainerTarget, interval, duration time.Duration) error {
	deadline := time.Now().Add(duration)
	samples := 0
	for {
		podMetrics, err := metricsClient.MetricsV1beta1().PodMetricses(namespace).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("listing pod metrics: %w", err)
		}

		for _, t := range targets {
			for _, pm := range podMetrics.Items {
				if !t.Selector.Matches(labels.Set(pm.Labels)) {
					continue
				}
				for _, cm := range pm.Containers {
					if cm.Name != t.Container {
						continue
					}
					cpuQ := cm.Usage[corev1.ResourceCPU]
					memQ := cm.Usage[corev1.ResourceMemory]
					t.CPUSamplesMilli = append(t.CPUSamplesMilli, cpuQ.MilliValue())
					t.MemSamplesBytes = append(t.MemSamplesBytes, memQ.Value())
				}
			}
		}
		samples++
		fmt.Printf("샘플 #%d 수집 완료 (%s 경과)\n", samples, time.Since(deadline.Add(-duration)).Round(time.Second))

		if time.Now().After(deadline) {
			break
		}
		time.Sleep(interval)
	}
	fmt.Println()
	return nil
}

func annotateRestarts(clientset kubernetes.Interface, namespace string, targets []*ContainerTarget) error {
	pods, err := clientset.CoreV1().Pods(namespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, t := range targets {
		for _, p := range pods.Items {
			if !t.Selector.Matches(labels.Set(p.Labels)) {
				continue
			}
			for _, cs := range p.Status.ContainerStatuses {
				if cs.Name != t.Container {
					continue
				}
				if cs.RestartCount > t.RestartCount {
					t.RestartCount = cs.RestartCount
				}
				if cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.Reason == "OOMKilled" {
					t.SawOOMKilled = true
				}
			}
		}
	}
	return nil
}

func percentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func (t *ContainerTarget) percentilesCPU() (p50, p95, p99 int64) {
	s := append([]int64(nil), t.CPUSamplesMilli...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return percentile(s, 0.50), percentile(s, 0.95), percentile(s, 0.99)
}

func (t *ContainerTarget) percentilesMem() (p50, p95, p99 int64) {
	s := append([]int64(nil), t.MemSamplesBytes...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return percentile(s, 0.50), percentile(s, 0.95), percentile(s, 0.99)
}

func fmtCPU(milli int64) string {
	return fmt.Sprintf("%dm", milli)
}

func fmtMem(bytes int64) string {
	mi := float64(bytes) / (1024 * 1024)
	return fmt.Sprintf("%.0fMi", mi)
}
