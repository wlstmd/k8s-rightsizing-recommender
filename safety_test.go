package main

import (
	"testing"
	"time"
)

func TestSafetyPolicy(t *testing.T) {
	policy := SafetyPolicy{MinChangePercent: 10, MaxReductionPercent: 50}

	cases := []struct {
		name        string
		curReqCPU   int64
		newReqCPU   int64
		curReqMem   int64
		newReqMem   int64
		wantVerdict policyVerdict
	}{
		{"tiny change is noise", 500, 505, 512, 513, policySkipTooSmall},
		{"normal reduction proceeds", 500, 300, 512, 350, policyProceed},
		{"normal increase proceeds", 500, 600, 512, 600, policyProceed},
		{"reduction over threshold warns", 1000, 100, 1024, 1024, policyWarnLargeReduction},
		{"exactly at threshold warns", 1000, 500, 1024, 1024, policyWarnLargeReduction},
		{"large increase is not a reduction warning", 500, 2000, 512, 512, policyProceed},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Recommendation{
				CurReqCPU: tc.curReqCPU, NewReqCPU: tc.newReqCPU,
				CurReqMem: tc.curReqMem, NewReqMem: tc.newReqMem,
			}
			got := policy.evaluate(r)
			if got != tc.wantVerdict {
				t.Errorf("evaluate() = %v, want %v (cpuChange=%.1f%% memChange=%.1f%%)",
					got, tc.wantVerdict, r.CPUChangePercent(), r.MemChangePercent())
			}
		})
	}
}

func TestConfidence(t *testing.T) {
	cases := []struct {
		seconds int64
		want    string
	}{
		{30, "Low (관찰 시간이 짧음)"},
		{600, "Medium"},
		{7200, "High"},
	}
	for _, tc := range cases {
		r := Recommendation{ObservationWindow: time.Duration(tc.seconds) * time.Second}
		if got := r.Confidence(); got != tc.want {
			t.Errorf("Confidence() with %ds = %q, want %q", tc.seconds, got, tc.want)
		}
	}
}
