package coulomb

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local)

func at(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }

func TestIntegrateAndTop(t *testing.T) {
	c := New(Defaults(), nil)
	c.Update(Reading{Time: at(0), BMSAh: 280, PackV: 27.0, Grid: true})
	if c.State().Ah != 280 || c.State().CalKind != "bms" {
		t.Fatalf("start %+v", c.State())
	}
	// 30 min at +48 A, voltage rising to 27.2
	for s := 10; s <= 1800; s += 10 {
		v := 27.0 + 0.2*float64(s)/1800
		c.Update(Reading{Time: at(s), Current: 48, PackV: v, CellMin: 3.38, Grid: true})
	}
	if got := c.State().Ah; math.Abs(got-(280+24)) > 0.2 {
		t.Fatalf("after 30 min at 48 A: %.2f, want 304", got)
	}
	// absorption: the current tapers to ~26 A at 27.2 V for 10 min
	for s := 1810; s <= 2400; s += 10 {
		c.Update(Reading{Time: at(s), Current: 26, PackV: 27.2, CellMin: 3.39, Grid: true})
	}
	// the inverter stops: the current drops to ~0, grid still there; confirmed after 2 min
	var evs []Event
	for s := 2410; s <= 2560; s += 10 {
		evs = append(evs, c.Update(Reading{Time: at(s), Current: -0.9, PackV: 27.05, CellMin: 3.38, Grid: true})...)
	}
	// full at 2410 minus 15 samples of 0.9 A since then
	if len(evs) != 1 || evs[0].Kind != "top" || math.Abs(c.State().Ah-(314-0.9*150/3600)) > 0.01 {
		t.Fatalf("top not detected: %v %+v", evs, c.State())
	}
	if c.State().CalTime != at(2410).Format(layout) {
		t.Fatalf("calibration time %s, want the moment the charge stopped", c.State().CalTime)
	}
}

func TestPauseIsNotTop(t *testing.T) {
	// 04.12.2026 00:36: 48 A at ~27.1 V (no taper), a 30 s pause, then 48 A again
	c := New(Defaults(), &State{Ah: 277, CapacityAh: 314, Updated: at(0).Format(layout)})
	for s := 10; s <= 300; s += 10 {
		c.Update(Reading{Time: at(s), Current: 48, PackV: 27.1, Grid: true})
	}
	var evs []Event
	for s := 310; s <= 340; s += 10 {
		evs = append(evs, c.Update(Reading{Time: at(s), Current: 0.5, PackV: 26.87, Grid: true})...)
	}
	for s := 350; s <= 600; s += 10 {
		evs = append(evs, c.Update(Reading{Time: at(s), Current: 48, PackV: 27.05, Grid: true})...)
	}
	if len(evs) != 0 || c.State().CalKind == "top" {
		t.Fatalf("pause taken for full: %v %+v", evs, c.State())
	}
	// a pause after a taper that resumes within 2 min is not a stop either
	c2 := New(Defaults(), &State{Ah: 300, CapacityAh: 314, Updated: at(0).Format(layout)})
	for s := 10; s <= 300; s += 10 {
		c2.Update(Reading{Time: at(s), Current: 26, PackV: 27.2, Grid: true})
	}
	for s := 310; s <= 360; s += 10 {
		evs = append(evs, c2.Update(Reading{Time: at(s), Current: 0, PackV: 27.0, Grid: true})...)
	}
	for s := 370; s <= 600; s += 10 {
		evs = append(evs, c2.Update(Reading{Time: at(s), Current: 25, PackV: 27.2, Grid: true})...)
	}
	if len(evs) != 0 {
		t.Fatalf("resumed charge taken for full: %v", evs)
	}
}

func TestGridLossIsNotTop(t *testing.T) {
	c := New(Defaults(), &State{Ah: 300, CapacityAh: 314, Updated: at(0).Format(layout)})
	c.Update(Reading{Time: at(10), Current: 48, PackV: 27.2, Grid: true})
	// grid lost: current turns into a discharge, the grid flag goes off
	evs := c.Update(Reading{Time: at(20), Current: -1.5, PackV: 26.9, Grid: false})
	if len(evs) != 0 || c.State().CalKind == "top" {
		t.Fatalf("grid loss taken for full: %v", evs)
	}
}

func TestBottomLearnsCapacity(t *testing.T) {
	c := New(Defaults(), &State{Ah: 20, CapacityAh: 314, Updated: at(0).Format(layout),
		LastTop: at(-3 * 86400).Format(layout)})
	evs := c.Update(Reading{Time: at(10), Current: -3, PackV: 22.5, CellMin: 2.74})
	if c.State().Ah != 0 {
		t.Fatalf("bottom: %+v", c.State())
	}
	var capEv bool
	for _, e := range evs {
		capEv = capEv || e.Kind == "capacity"
	}
	if !capEv || c.State().CapacityAh != 294 {
		t.Fatalf("capacity not learned: %v %+v", evs, c.State())
	}
	// a heavy load sags the cells: not the empty point
	c2 := New(Defaults(), &State{Ah: 100, CapacityAh: 314, Updated: at(0).Format(layout)})
	if evs := c2.Update(Reading{Time: at(10), Current: -45, PackV: 23, CellMin: 2.74}); len(evs) != 0 {
		t.Fatalf("sag under 1 kW taken for empty: %v", evs)
	}
}

func TestGapTakesBMSChange(t *testing.T) {
	c := New(Defaults(), &State{Ah: 200, CapacityAh: 314, Updated: at(0).Format(layout)})
	c.Update(Reading{Time: at(10), Current: -2, BMSAh: 150}) // BMS absolute value is off by 50 Ah
	// two hours without readings; meanwhile the BMS counted +25 Ah of charging
	c.Update(Reading{Time: at(7210), Current: 18, BMSAh: 175})
	if got := c.State().Ah; math.Abs(got-225) > 0.1 {
		t.Fatalf("gap: %.2f, want 225 (our value + the BMS change)", got)
	}
	// the BMS resets itself to 0 right before the gap: the change is counted from 0
	c3 := New(Defaults(), &State{Ah: 0, CapacityAh: 314, Updated: at(0).Format(layout)})
	c3.Update(Reading{Time: at(10), Current: -3, BMSAh: 18.4})
	c3.Update(Reading{Time: at(20), Current: -3, BMSAh: 0})
	c3.Update(Reading{Time: at(6800), Current: 18, BMSAh: 28})
	if got := c3.State().Ah; math.Abs(got-28) > 0.1 {
		t.Fatalf("gap after a BMS reset: %.2f, want 28", got)
	}
	// no BMS value: nothing guessed
	c2 := New(Defaults(), &State{Ah: 200, CapacityAh: 314, Updated: at(0).Format(layout)})
	c2.Update(Reading{Time: at(3600), Current: -10})
	if c2.State().Ah != 200 {
		t.Fatalf("gap without BMS data integrated: %.2f", c2.State().Ah)
	}
}

func TestBottomOnce(t *testing.T) {
	c := New(Defaults(), &State{Ah: 10, CapacityAh: 314, Updated: at(0).Format(layout)})
	n := 0
	for s := 10; s <= 600; s += 10 {
		for _, e := range c.Update(Reading{Time: at(s), Current: -3, CellMin: 2.70}) {
			if e.Kind == "bottom" {
				n++
			}
		}
	}
	if n != 1 {
		t.Fatalf("bottom fired %d times, want once", n)
	}
}

func TestSaveLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "counter.json")
	c := New(Defaults(), &State{Ah: 123.4, CapacityAh: 300, Updated: at(0).Format(layout), CalKind: "top"})
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	s := Load(p)
	if s == nil || s.Ah != 123.4 || s.CapacityAh != 300 {
		t.Fatalf("load %+v", s)
	}
}
