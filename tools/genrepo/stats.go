package main

import (
	"math"
	"sort"
	"time"
)

// Summary is the latency distribution of one operation. Percentiles use the
// nearest-rank method: pN is the smallest sample with at least N% of the
// samples at or below it, so p100 = max and every reported value is a real
// sample.
type Summary struct {
	Count  int     `json:"count"`
	MeanMS float64 `json:"mean_ms"`
	P50MS  float64 `json:"p50_ms"`
	P90MS  float64 `json:"p90_ms"`
	P99MS  float64 `json:"p99_ms"`
	MaxMS  float64 `json:"max_ms"`
}

// Summarize sorts a copy of samples and returns their distribution. An empty
// input gives a zero Summary.
func Summarize(samples []time.Duration) Summary {
	n := len(samples)
	if n == 0 {
		return Summary{}
	}
	s := make([]time.Duration, n)
	copy(s, samples)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	var total time.Duration
	for _, d := range s {
		total += d
	}
	return Summary{
		Count:  n,
		MeanMS: ms(total / time.Duration(n)),
		P50MS:  ms(Percentile(s, 50)),
		P90MS:  ms(Percentile(s, 90)),
		P99MS:  ms(Percentile(s, 99)),
		MaxMS:  ms(s[n-1]),
	}
}

// Percentile returns the nearest-rank p-th percentile (0 < p <= 100) of
// sorted, which must be in ascending order and non-empty.
func Percentile(sorted []time.Duration, p float64) time.Duration {
	n := len(sorted)
	rank := int(math.Ceil(p / 100 * float64(n)))
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1]
}

// Ratio returns large/small, or +Inf when small is zero and large is not
// (0 when both are zero), so a missing baseline never reads as a pass.
func Ratio(large, small float64) float64 {
	switch {
	case small > 0:
		return large / small
	case large > 0:
		return math.Inf(1)
	default:
		return 0
	}
}

func ms(d time.Duration) float64 {
	return math.Round(float64(d)/float64(time.Microsecond)) / 1000
}
