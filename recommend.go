package main

import (
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"
	"time"
)

type Verdict string

const (
	VerdictOverProvisioned  Verdict = "OVER"
	VerdictUnderProvisioned Verdict = "UNDER"
	VerdictWellSized        Verdict = "OK"
)

type Recommendation struct {
	Deployment string
	Namespace  string
	Container  string
	Verdict    Verdict
	Reason     string
	GitPath    string

	// ObservationWindow is how long collect() actually sampled for (the
	// --duration flag). Surfaced in PR bodies so a reader can judge how
	// much to trust the recommendation — a 60s window is a much weaker
	// basis than days of history (see Confidence()).
	ObservationWindow time.Duration

	P50CPU, P95CPU, P99CPU int64
	P50Mem, P95Mem, P99Mem int64

	CurReqCPU, CurLimCPU int64
	CurReqMem, CurLimMem int64

	NewReqCPU, NewLimCPU int64
	NewReqMem, NewLimMem int64
}

// CPUChangePercent and MemChangePercent express the recommended requests
// change relative to the current requests — negative means a reduction.
// Used both for the PR's "explainable diff" numbers and by SafetyPolicy.
func (r Recommendation) CPUChangePercent() float64 {
	if r.CurReqCPU == 0 {
		return 0
	}
	return 100 * float64(r.NewReqCPU-r.CurReqCPU) / float64(r.CurReqCPU)
}

func (r Recommendation) MemChangePercent() float64 {
	if r.CurReqMem == 0 {
		return 0
	}
	return 100 * float64(r.NewReqMem-r.CurReqMem) / float64(r.CurReqMem)
}

// Confidence is a blunt, honest signal for how much to trust the
// recommendation given how short --duration typically is (default 60s) —
// nowhere near the "observe for days" window a sound recommendation
// actually wants (see README limitations). It only looks at the sampling
// window, not sample count or variance, on purpose: it's meant to stop
// short observation windows from *looking* as authoritative as a long one,
// not to be a rigorous statistical confidence score.
func (r Recommendation) Confidence() string {
	switch {
	case r.ObservationWindow >= time.Hour:
		return "High"
	case r.ObservationWindow >= 5*time.Minute:
		return "Medium"
	default:
		return "Low (관찰 시간이 짧음)"
	}
}

// buffer applied on top of p95 so the recommendation isn't a knife's-edge fit
const (
	cpuBuffer = 1.3
	memBuffer = 1.3

	overProvisionedThreshold  = 0.30 // p95 usage below 30% of request => over-provisioned
	underProvisionedThreshold = 0.90 // p95 usage above 90% of limit => under-provisioned
)

func buildRecommendations(targets []*ContainerTarget, namespace string, observationWindow time.Duration) []Recommendation {
	var out []Recommendation
	for _, t := range targets {
		if len(t.CPUSamplesMilli) == 0 {
			continue
		}
		p50c, p95c, p99c := t.percentilesCPU()
		p50m, p95m, p99m := t.percentilesMem()

		r := Recommendation{
			Deployment:        t.Deployment,
			Namespace:         namespace,
			Container:         t.Container,
			GitPath:           t.GitPath,
			ObservationWindow: observationWindow,
			P50CPU:            p50c,
			P95CPU:            p95c,
			P99CPU:            p99c,
			P50Mem:            p50m,
			P95Mem:            p95m,
			P99Mem:            p99m,
			CurReqCPU:         t.ReqCPUMilli,
			CurLimCPU:         t.LimCPUMilli,
			CurReqMem:         t.ReqMemBytes,
			CurLimMem:         t.LimMemBytes,
		}

		underCPU := t.LimCPUMilli > 0 && float64(p95c) > underProvisionedThreshold*float64(t.LimCPUMilli)
		underMem := t.LimMemBytes > 0 && float64(p95m) > underProvisionedThreshold*float64(t.LimMemBytes)
		overCPU := t.ReqCPUMilli > 0 && float64(p95c) < overProvisionedThreshold*float64(t.ReqCPUMilli)
		overMem := t.ReqMemBytes > 0 && float64(p95m) < overProvisionedThreshold*float64(t.ReqMemBytes)

		switch {
		case t.SawOOMKilled || underCPU || underMem:
			r.Verdict = VerdictUnderProvisioned
			reasons := []string{}
			if t.SawOOMKilled {
				reasons = append(reasons, "최근 OOMKilled 이력 있음")
			}
			if underCPU {
				reasons = append(reasons, fmt.Sprintf("p95 CPU(%dm)가 limit(%dm)의 90%% 초과", p95c, t.LimCPUMilli))
			}
			if underMem {
				reasons = append(reasons, fmt.Sprintf("p95 Mem(%s)가 limit(%s)의 90%% 초과", fmtMem(p95m), fmtMem(t.LimMemBytes)))
			}
			r.Reason = joinReasons(reasons)
			r.NewReqCPU = int64(float64(p95c) * cpuBuffer)
			r.NewLimCPU = int64(float64(p95c) * cpuBuffer * 1.6)
			r.NewReqMem = int64(float64(p95m) * memBuffer)
			r.NewLimMem = int64(float64(p95m) * memBuffer * 1.6)

		case overCPU && overMem:
			r.Verdict = VerdictOverProvisioned
			r.Reason = fmt.Sprintf("p95 사용량이 request 대비 CPU %.0f%%, Mem %.0f%% 수준 (30%% 미만)",
				100*float64(p95c)/float64(max64(t.ReqCPUMilli, 1)),
				100*float64(p95m)/float64(max64(t.ReqMemBytes, 1)))
			r.NewReqCPU = int64(float64(p95c) * cpuBuffer)
			r.NewLimCPU = int64(float64(p95c) * cpuBuffer * 2)
			r.NewReqMem = int64(float64(p95m) * memBuffer)
			r.NewLimMem = int64(float64(p95m) * memBuffer * 2)

		default:
			r.Verdict = VerdictWellSized
			r.Reason = "request/limit이 실사용 패턴과 합리적으로 맞음"
			r.NewReqCPU, r.NewLimCPU = t.ReqCPUMilli, t.LimCPUMilli
			r.NewReqMem, r.NewLimMem = t.ReqMemBytes, t.LimMemBytes
		}

		out = append(out, r)
	}
	return out
}

func joinReasons(rs []string) string {
	out := ""
	for i, r := range rs {
		if i > 0 {
			out += "; "
		}
		out += r
	}
	return out
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func printReport(recs []Recommendation) {
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "DEPLOYMENT\tCONTAINER\t판정\tp50 CPU\tp95 CPU\tp50 MEM\tp95 MEM\t현재 REQ/LIM (CPU)\t현재 REQ/LIM (MEM)\t근거")
	for _, r := range recs {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s/%s\t%s/%s\t%s\n",
			r.Deployment, r.Container, verdictLabel(r.Verdict),
			fmtCPU(r.P50CPU), fmtCPU(r.P95CPU),
			fmtMem(r.P50Mem), fmtMem(r.P95Mem),
			fmtCPU(r.CurReqCPU), fmtCPU(r.CurLimCPU),
			fmtMem(r.CurReqMem), fmtMem(r.CurLimMem),
			r.Reason,
		)
	}
	w.Flush()
	fmt.Println()
}

func verdictLabel(v Verdict) string {
	switch v {
	case VerdictOverProvisioned:
		return "과할당"
	case VerdictUnderProvisioned:
		return "부족"
	default:
		return "적정"
	}
}

func renderDiff(r Recommendation) string {
	return fmt.Sprintf(`--- deployment/%s (container: %s, 현재)
+++ deployment/%s (container: %s, 권장)
@@ resources @@
-  requests:
-    cpu: %s
-    memory: %s
-  limits:
-    cpu: %s
-    memory: %s
+  requests:
+    cpu: %s
+    memory: %s
+  limits:
+    cpu: %s
+    memory: %s`,
		r.Deployment, r.Container, r.Deployment, r.Container,
		fmtCPU(r.CurReqCPU), fmtMem(r.CurReqMem), fmtCPU(r.CurLimCPU), fmtMem(r.CurLimMem),
		fmtCPU(r.NewReqCPU), fmtMem(r.NewReqMem), fmtCPU(r.NewLimCPU), fmtMem(r.NewLimMem),
	)
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value string `json:"value"`
}

func writeJSONPatch(path string, r Recommendation) error {
	ops := []jsonPatchOp{
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/requests/cpu", Value: fmtCPU(r.NewReqCPU)},
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/requests/memory", Value: fmtMem(r.NewReqMem)},
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/limits/cpu", Value: fmtCPU(r.NewLimCPU)},
		{Op: "replace", Path: "/spec/template/spec/containers/0/resources/limits/memory", Value: fmtMem(r.NewLimMem)},
	}
	b, err := json.MarshalIndent(ops, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
