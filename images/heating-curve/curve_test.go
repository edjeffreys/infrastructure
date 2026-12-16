package main

import (
	"strings"
	"testing"
	"time"
)

func TestCurveFlowMatchesDashboard(t *testing.T) {
	cases := []struct {
		slope, shift float64
		want         []float64
	}{
		{1.6, -6, []float64{54.2, 47.2, 39.6, 31.2, 21.7}},
		{1.4, -4, []float64{51.1, 44.9, 38.3, 30.9, 22.6}},
	}
	for _, c := range cases {
		for i, tout := range []float64{-5, 0, 5, 10, 15} {
			if got := round(curveFlow(c.slope, c.shift, tout, 19), 1); got != c.want[i] {
				t.Errorf("%v/%v at %v °C: got %v, want %v", c.slope, c.shift, tout, got, c.want[i])
			}
		}
	}
}

func synthetic(slope, shift float64, outdoors []float64, end time.Time) []sample {
	var out []sample
	for i, tout := range outdoors {
		x := curveX(tout, 19)
		y := slope*x + shift
		out = append(out, sample{
			Hour: end.Add(-time.Duration(len(outdoors)-i) * time.Hour), Valid: true, Reason: "ok",
			Outdoor: tout, Setpoint: 19, X: x, Y: y, RequiredFlow: y + 19, CurveFlow: curveFlow(1.6, -6, tout, 19), Supply: y + 19,
		})
	}
	return out
}

var testFit = fitConfig{BinWidth: 2, MinN: 24, ColdBelow: 5, MinCold: 12, MinBinN: 3, Tolerance: 0.5}

func TestFitRecoversCurve(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	var outdoors []float64
	for i := 0; i < 200; i++ {
		outdoors = append(outdoors, -3+float64(i%15))
	}
	r := fit(synthetic(1.4, -4, outdoors, now), now, 1.6, -6, testFit)
	if r.Status != "slope and shift" || r.Slope == nil || *r.Slope != 1.4 || *r.Shift != -4 {
		t.Fatalf("got %+v", r)
	}
	if *r.ResidualSD > 0.5 {
		t.Errorf("residual sd %v", *r.ResidualSD)
	}
	for _, b := range r.Bins {
		// Current curve 1.6/-6 runs hot of 1.4/-4 below about 10 °C.
		if b.OutdoorTo <= 8 && b.Shortfall >= 0 {
			t.Errorf("bin %+v: want a negative shortfall", b)
		}
	}
}

func TestFitNarrowRangeIsShiftOnly(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	var outdoors []float64
	for i := 0; i < 48; i++ {
		outdoors = append(outdoors, 8+float64(i%2))
	}
	r := fit(synthetic(1.4, -4, outdoors, now), now, 1.6, -6, testFit)
	if !strings.HasPrefix(r.Status, "shift only") || *r.Slope != 1.6 {
		t.Fatalf("got %+v", r)
	}
}

func TestFitCollecting(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	r := fit(synthetic(1.4, -4, []float64{1, 2, 3}, now), now, 1.6, -6, testFit)
	if r.Status != "collecting (3/24 hours)" || r.Slope != nil {
		t.Fatalf("got %+v", r)
	}
	if r := fit(nil, now, 1.6, -6, testFit); r.Status != "collecting (0/24 hours)" {
		t.Fatalf("got %+v", r)
	}
}

// The shape seen in Nov-Dec 2026: the curve in use is right below 8 °C and
// short above it. A free line fit cut the 0 °C flow by 3 °C to cover that.
func TestFitDoesNotCutColdEndToCoverMild(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var samples []sample
	for i := 0; i < 200; i++ {
		tout := float64(i % 14)
		need := curveFlow(1.7, -7, tout, 19)
		if tout >= 8 {
			need += 2
		}
		samples = append(samples, sample{
			Hour: now.Add(-time.Duration(i) * time.Hour), Valid: true, Outdoor: tout, Setpoint: 19,
			X: curveX(tout, 19), Y: need - 19, RequiredFlow: need, CurveFlow: curveFlow(1.7, -7, tout, 19), Supply: need,
		})
	}
	r := fit(samples, now, 1.7, -7, testFit)
	if r.Status != "slope and shift" {
		t.Fatalf("got %+v", r)
	}
	for _, tout := range []float64{0, 1, 8, 13} {
		need := curveFlow(1.7, -7, tout, 19)
		if tout >= 8 {
			need += 2
		}
		if got := curveFlow(*r.Slope, float64(*r.Shift), tout, 19); got < need-testFit.Tolerance-0.5 {
			t.Errorf("%v/%v at %v °C: %.1f, needs %.1f", *r.Slope, *r.Shift, tout, got, need)
		}
	}
}

func TestFitWithoutColdHoursIsShiftOnly(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	var outdoors []float64
	for i := 0; i < 100; i++ {
		outdoors = append(outdoors, 5.5+float64(i%8))
	}
	r := fit(synthetic(1.4, -4, outdoors, now), now, 1.6, -6, testFit)
	if !strings.HasPrefix(r.Status, "shift only (needs 12 hours below 5") || *r.Slope != 1.6 {
		t.Fatalf("got %+v", r)
	}
}

func TestSupplyGap(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	s := synthetic(1.6, -6, []float64{1, 1, 1}, now)
	for i := range s {
		s[i].Supply = s[i].CurveFlow - 4
	}
	if r := fit(s, now, 1.6, -6, testFit); len(r.Bins) != 1 || r.Bins[0].SupplyGap == nil || *r.Bins[0].SupplyGap != -4 {
		t.Fatalf("got %+v", r.Bins)
	}
}

func TestOldSamplesDecay(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	var outdoors []float64
	for i := 0; i < 48; i++ {
		outdoors = append(outdoors, float64(i%12))
	}
	old := synthetic(1.4, -4, outdoors, now.Add(-90*24*time.Hour))
	decay := testFit
	decay.HalfLife = 30 * 24 * time.Hour
	r := fit(old, now, 1.6, -6, decay)
	if r.N > 7 || !strings.HasPrefix(r.Status, "collecting") {
		t.Fatalf("90-day-old samples should weigh about 1/8: got %+v", r)
	}
}
