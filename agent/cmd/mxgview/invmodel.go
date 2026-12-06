package main

import "math"

// Inverter model: battery power (BMS) ≈ IdleW + load_w / ConvEff.
//
// A single "efficiency for the day" mixes two things: the inverter's own constant draw (~30 W on the PV18) and the
// conversion loss, so at a 15 W load it reads ~30 % and at 1 kW ~90 % with the same inverter. The fit separates them.
// Only "clean" minutes are used: inverter on battery all minute, BMS discharging all minute (no external charger
// feeding the battery past the inverter), at least 4 of 6 readings from each side.

type minuteAcc struct {
	loadSum, battSum float64
	ln, bn           int
	dirty            bool
}

type loadBand struct {
	From    float64 `json:"from"`
	To      float64 `json:"to"` // 0 = no upper limit
	Minutes int     `json:"minutes"`
	LoadW   float64 `json:"load_w"`
	BattW   float64 `json:"batt_w"`
	Eff     float64 `json:"eff"`
	LossW   float64 `json:"loss_w"`
}

type invModel struct {
	Minutes  int        `json:"minutes"`   // clean minutes used
	IdleW    *float64   `json:"idle_w"`    // own consumption at zero load
	ConvEff  *float64   `json:"conv_eff"`  // %, marginal: extra battery watts per load watt
	R2       *float64   `json:"r2"`        // fit quality
	AvgEff   *float64   `json:"avg_eff"`   // %, sum load / sum battery over clean minutes
	AvgLossW *float64   `json:"avg_loss_w"`
	AvgLoadW *float64   `json:"avg_load_w"`
	Bands    []loadBand `json:"bands,omitempty"`
}

var bandEdges = []float64{0, 40, 100, 200, 400, 800, 0}

func fptr(x float64, dec int) *float64 {
	p := math.Pow(10, float64(dec))
	v := math.Round(x*p) / p
	return &v
}

// fitInvModel fits battery_W = a + k*load_W over clean minutes.
func fitInvModel(acc map[int64]*minuteAcc) invModel {
	var xs, ys []float64
	for _, m := range acc {
		if m.dirty || m.ln < 4 || m.bn < 4 {
			continue
		}
		xs = append(xs, m.loadSum/float64(m.ln))
		ys = append(ys, m.battSum/float64(m.bn))
	}
	mod := invModel{Minutes: len(xs)}
	if len(xs) < 30 {
		return mod
	}
	var sx, sy, sxx, sxy, syy float64
	high := 0 // minutes at a real load: without them idle and conversion loss cannot be told apart
	for i := range xs {
		if xs[i] >= 300 {
			high++
		}
		sx += xs[i]
		sy += ys[i]
		sxx += xs[i] * xs[i]
		sxy += xs[i] * ys[i]
		syy += ys[i] * ys[i]
	}
	n := float64(len(xs))
	mod.AvgLoadW = fptr(sx/n, 0)
	if sy > 0 {
		mod.AvgEff = fptr(sx/sy*100, 1)
		mod.AvgLossW = fptr((sy-sx)/n, 0)
	}
	varX := sxx/n - (sx/n)*(sx/n)
	varY := syy/n - (sy/n)*(sy/n)
	// the load must vary enough to separate idle draw from conversion loss: a single day of 15 W routers and a
	// 150 W fridge gave "98.7 %"; ≥30 minutes at ≥300 W make it stable
	if varX >= 15*15 && high >= 30 {
		k := (n*sxy - sx*sy) / (n*sxx - sx*sx)
		a := (sy - k*sx) / n
		// k < 1 would mean more than 100 % conversion: a narrow load range, not physics
		if k >= 1 && k < 3 && a > -50 && a < 300 {
			mod.IdleW = fptr(a, 0)
			mod.ConvEff = fptr(100/k, 1)
			if varY > 0 {
				cov := sxy/n - (sx/n)*(sy/n)
				mod.R2 = fptr(cov*cov/(varX*varY), 3)
			}
		}
	}
	for i := 0; i+1 < len(bandEdges); i++ {
		lo, hi := bandEdges[i], bandEdges[i+1]
		var l, b float64
		c := 0
		for j := range xs {
			if xs[j] >= lo && (hi == 0 || xs[j] < hi) {
				l += xs[j]
				b += ys[j]
				c++
			}
		}
		if c == 0 {
			continue
		}
		bd := loadBand{From: lo, To: hi, Minutes: c, LoadW: math.Round(l / float64(c)), BattW: math.Round(b / float64(c)),
			LossW: math.Round((b - l) / float64(c))}
		if b > 0 {
			bd.Eff = math.Round(l/b*1000) / 10
		}
		mod.Bands = append(mod.Bands, bd)
	}
	return mod
}

// idleWith returns the idle draw over clean minutes for a known conversion efficiency (%). One day rarely has a
// wide enough load range to fit both numbers, but the idle draw alone is stable and shows drift day to day.
func idleWith(acc map[int64]*minuteAcc, convEff float64) *float64 {
	if convEff <= 0 {
		return nil
	}
	k := 100 / convEff
	var s float64
	n := 0
	for _, m := range acc {
		if m.dirty || m.ln < 4 || m.bn < 4 {
			continue
		}
		s += m.battSum/float64(m.bn) - k*m.loadSum/float64(m.ln)
		n++
	}
	if n < 30 {
		return nil
	}
	return fptr(s/float64(n), 0)
}

// inverterDrawKWh estimates what the inverter took from the battery over h hours with loadKWh delivered.
func (m invModel) inverterDrawKWh(h, loadKWh float64) *float64 {
	if m.IdleW == nil || m.ConvEff == nil || *m.ConvEff <= 0 {
		return nil
	}
	x := *m.IdleW*h/1000 + loadKWh*100 / *m.ConvEff
	return fptr(x, 3)
}
