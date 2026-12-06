package main

import (
	"math"
	"testing"
)

func TestFitInvModel(t *testing.T) {
	acc := map[int64]*minuteAcc{}
	// battery = 31 W + load/0.94, loads 10..1000 W; plus dirty minutes that would break the fit
	for i := 0; i < 200; i++ {
		load := 10 + float64(i)*5
		acc[int64(i)] = &minuteAcc{loadSum: load * 6, ln: 6, battSum: (31 + load/0.94) * 6, bn: 6}
	}
	acc[1000] = &minuteAcc{loadSum: 150 * 6, ln: 6, battSum: -500 * 6, bn: 6, dirty: true} // external charging
	acc[1001] = &minuteAcc{loadSum: 150 * 2, ln: 2, battSum: 900 * 6, bn: 6}                 // too few readings
	m := fitInvModel(acc)
	if m.Minutes != 200 {
		t.Fatalf("minutes %d, want 200", m.Minutes)
	}
	if m.IdleW == nil || math.Abs(*m.IdleW-31) > 0.5 {
		t.Fatalf("idle %v, want 31", m.IdleW)
	}
	if m.ConvEff == nil || math.Abs(*m.ConvEff-94) > 0.1 {
		t.Fatalf("conv eff %v, want 94", m.ConvEff)
	}
	if len(m.Bands) != 6 || m.Bands[0].From != 0 || m.Bands[5].To != 0 {
		t.Fatalf("bands %+v", m.Bands)
	}
	if x := idleWith(acc, 94); x == nil || math.Abs(*x-31) > 0.5 {
		t.Fatalf("idleWith %v, want 31", x)
	}
	if d := m.inverterDrawKWh(10, 1); d == nil || math.Abs(*d-(0.31+1/0.94)) > 0.002 {
		t.Fatalf("draw %v", d)
	}
}

func TestFitInvModelFlatLoad(t *testing.T) {
	acc := map[int64]*minuteAcc{}
	for i := 0; i < 100; i++ { // the same 15 W all the time: idle and conversion cannot be separated
		acc[int64(i)] = &minuteAcc{loadSum: 15 * 6, ln: 6, battSum: 47 * 6, bn: 6}
	}
	m := fitInvModel(acc)
	if m.IdleW != nil || m.ConvEff != nil {
		t.Fatalf("expected no fit on flat load, got %v %v", *m.IdleW, *m.ConvEff)
	}
	if m.AvgEff == nil || math.Abs(*m.AvgEff-31.9) > 0.1 {
		t.Fatalf("avg eff %v", m.AvgEff)
	}
}
