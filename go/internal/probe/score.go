package probe

// Weights are WEIGHT_* of the config.
type Weights struct{ Loss, Latency, Jitter, DNS float64 }

// ComputeScore is compute_score: the 0-100 internet quality score.
func ComputeScore(loss, latency, jitter, dns float64, w Weights, t Thresholds) float64 {
	eval := func(value, threshold float64) float64 {
		if threshold <= 0 {
			return 0
		}
		r := value / threshold
		if r >= 1 {
			return 1
		}
		return r
	}
	raw := 1.0 - (w.Loss*eval(loss, t.Loss) + w.Latency*eval(latency, t.Latency) + w.Jitter*eval(jitter, t.Jitter) + w.DNS*eval(dns, t.DNS))
	if raw < 0 {
		raw = 0
	}
	if raw > 1 {
		raw = 1
	}
	return raw * 100
}
