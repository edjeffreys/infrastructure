package main

import (
	"math"
	"sort"
	"strconv"
	"time"
)

// curveX is the Viessmann heating curve's outdoor term: flow = setpoint +
// shift + slope*curveX(outdoor, setpoint).
func curveX(outdoor, setpoint float64) float64 {
	d := outdoor - setpoint
	return -d * (1.4347 + 0.021*d + 0.0002479*d*d)
}

func curveFlow(slope, shift, outdoor, setpoint float64) float64 {
	return setpoint + shift + slope*curveX(outdoor, setpoint)
}

type fitConfig struct {
	// The boiler's response to a command is part of the fit, and it drifts (it
	// delivered 2.7 °C less from 2026-12-01), so old hours must fade.
	HalfLife time.Duration
	BinWidth float64
	MinN     float64
	// ColdBelow and MinCold gate the slope: without enough cold hours it is
	// extrapolated from mild weather, so only the shift is recommended.
	ColdBelow float64
	MinCold   float64
	MinBinN   float64
	Tolerance float64
}

type bin struct {
	OutdoorFrom float64 `json:"outdoor_from"`
	OutdoorTo   float64 `json:"outdoor_to"`
	N           float64 `json:"n"`
	// Mean of required flow minus the current curve's, not the curve set at the
	// time: hours from an older curve would otherwise mislead. Positive: runs cold.
	Shortfall float64 `json:"shortfall"`
	// Mean of measured supply minus commanded flow: negative means the boiler
	// delivered less than the curve asked for, which no curve change fixes.
	SupplyGap *float64 `json:"supply_gap"`
	gapN      float64
	gapSum    float64
}

type recommendation struct {
	Status     string   `json:"status"`
	Slope      *float64 `json:"slope"`
	Shift      *int     `json:"shift"`
	N          float64  `json:"n"`
	OutdoorMin *float64 `json:"outdoor_min"`
	OutdoorMax *float64 `json:"outdoor_max"`
	ResidualSD *float64 `json:"residual_sd"`
	Bins       []bin    `json:"bins"`
}

type pt struct{ x, y, w, tout, short, gap, gapW float64 }

// fit searches the settings the boiler accepts for the best curve that leaves
// no populated bin short; a free fit trades one bin's shortfall for another's excess.
func fit(samples []sample, now time.Time, currentSlope, currentShift float64, cfg fitConfig) recommendation {
	binOf := func(tout float64) float64 { return math.Floor(tout/cfg.BinWidth) * cfg.BinWidth }

	var pts []pt
	binW := map[float64]float64{}
	var cold float64
	for _, s := range samples {
		if !s.Valid {
			continue
		}
		w := 1.0
		if cfg.HalfLife > 0 {
			age := max(now.Sub(s.Hour), 0)
			w = math.Exp2(-age.Hours() / cfg.HalfLife.Hours())
		}
		p := pt{x: s.X, y: s.Y, w: w, tout: s.Outdoor, short: s.RequiredFlow - curveFlow(currentSlope, currentShift, s.Outdoor, s.Setpoint)}
		if s.Supply > 0 {
			p.gap, p.gapW = s.Supply-s.CurveFlow, w
		}
		pts = append(pts, p)
		binW[binOf(s.Outdoor)] += w
		if s.Outdoor < cfg.ColdBelow {
			cold += w
		}
	}

	r := recommendation{Bins: []bin{}}
	var n float64
	for _, w := range binW {
		n += w
	}
	r.N = round(n, 1)
	if len(pts) == 0 {
		r.Status = "collecting (0/" + itoa(cfg.MinN) + " hours)"
		return r
	}

	lo, hi := math.Inf(1), math.Inf(-1)
	bins := map[float64]*bin{}
	for _, p := range pts {
		if p.w >= 0.05 {
			lo, hi = math.Min(lo, p.tout), math.Max(hi, p.tout)
		}
		k := binOf(p.tout)
		b := bins[k]
		if b == nil {
			b = &bin{OutdoorFrom: k, OutdoorTo: k + cfg.BinWidth}
			bins[k] = b
		}
		b.N += p.w
		b.Shortfall += p.w * p.short
		b.gapSum += p.gapW * p.gap
		b.gapN += p.gapW
	}
	keys := make([]float64, 0, len(bins))
	for k := range bins {
		keys = append(keys, k)
	}
	sort.Float64s(keys)
	for _, k := range keys {
		if b := bins[k]; b.N >= 0.05 {
			out := bin{OutdoorFrom: b.OutdoorFrom, OutdoorTo: b.OutdoorTo, N: round(b.N, 1), Shortfall: round(b.Shortfall/b.N, 1)}
			if b.gapN > 0 {
				out.SupplyGap = ptr(round(b.gapSum/b.gapN, 1))
			}
			r.Bins = append(r.Bins, out)
		}
	}
	if !math.IsInf(lo, 0) {
		r.OutdoorMin, r.OutdoorMax = ptr(round(lo, 1)), ptr(round(hi, 1))
	}

	if n < cfg.MinN {
		r.Status = "collecting (" + itoa(n) + "/" + itoa(cfg.MinN) + " hours)"
		return r
	}

	// Divided by the root of the bin weight so mild hours don't swamp cold ones.
	raw := make([]float64, len(pts))
	var sw, sx, sxx float64
	for i := range pts {
		raw[i] = pts[i].w
		pts[i].w /= math.Sqrt(binW[binOf(pts[i].tout)])
		p := pts[i]
		sw += p.w
		sx += p.w * p.x
		sxx += p.w * p.x * p.x
	}
	mx := sx / sw
	varX := sxx/sw - mx*mx

	slopes := []float64{round(clamp(currentSlope, 0.2, 3.5), 1)}
	switch {
	// Same spread threshold as the HA advisor: below it the slope is noise.
	case varX < 4:
		r.Status = "shift only (needs a wider outdoor range for slope)"
	case cold < cfg.MinCold:
		r.Status = "shift only (needs " + itoa(cfg.MinCold) + " hours below " + itoa(cfg.ColdBelow) + " °C for slope, has " + itoa(cold) + ")"
	default:
		r.Status = "slope and shift"
		slopes = slopes[:0]
		for i := 2; i <= 35; i++ {
			slopes = append(slopes, float64(i)/10)
		}
	}

	type cand struct {
		slope       float64
		shift       int
		sse, excess float64
	}
	best := cand{sse: math.Inf(1), excess: math.Inf(1)}
	for _, slope := range slopes {
		for shift := -13; shift <= 40; shift++ {
			var sse float64
			binE := map[float64]float64{}
			for i, p := range pts {
				e := p.y - (slope*p.x + float64(shift))
				sse += p.w * e * e
				binE[binOf(p.tout)] += raw[i] * e
			}
			var excess float64
			for k, e := range binE {
				if binW[k] >= cfg.MinBinN {
					excess = math.Max(excess, e/binW[k]-cfg.Tolerance)
				}
			}
			c := cand{slope, shift, sse, excess}
			if c.excess < best.excess-1e-9 || (math.Abs(c.excess-best.excess) <= 1e-9 && c.sse < best.sse) {
				best = c
			}
		}
	}
	r.Slope, r.Shift = &best.slope, &best.shift
	r.ResidualSD = ptr(round(math.Sqrt(best.sse/sw), 2))
	return r
}

func clamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

func round(v float64, places int) float64 {
	p := math.Pow10(places)
	return math.Round(v*p) / p
}

func ptr[T any](v T) *T { return &v }

func itoa(v float64) string { return strconv.Itoa(int(math.Round(v))) }
