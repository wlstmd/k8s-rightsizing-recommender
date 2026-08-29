package main

import "math"

// SafetyPolicy gates what buildRecommendations() found before it becomes an
// action (a live --apply patch or an --open-pr). It never changes the
// report/diff output — those always show every recommendation as-is; the
// policy only decides whether to act on one automatically.
type SafetyPolicy struct {
	// MinChangePercent: if both the CPU and memory change are smaller than
	// this, the recommendation is noise (rounding, sampling jitter) and no
	// action is taken.
	MinChangePercent float64
	// MaxReductionPercent: if either CPU or memory would be cut by more
	// than this in one shot, the change is still proposed but flagged for
	// manual review rather than treated as routine — a single short
	// sampling window claiming "cut this by 80%" is exactly the kind of
	// recommendation that deserves a human's second look before it lands.
	MaxReductionPercent float64
}

type policyVerdict int

const (
	policyProceed policyVerdict = iota
	policySkipTooSmall
	policyWarnLargeReduction
)

func (p SafetyPolicy) evaluate(r Recommendation) policyVerdict {
	cpuChange := r.CPUChangePercent()
	memChange := r.MemChangePercent()

	if math.Abs(cpuChange) < p.MinChangePercent && math.Abs(memChange) < p.MinChangePercent {
		return policySkipTooSmall
	}
	if cpuChange <= -p.MaxReductionPercent || memChange <= -p.MaxReductionPercent {
		return policyWarnLargeReduction
	}
	return policyProceed
}
