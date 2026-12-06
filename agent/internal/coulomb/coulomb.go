// Package coulomb is the agent's own charge counter, independent of the BMS's percent.
//
// Why: the owner charges to 27.2 V on purpose (3.40 V per cell), while the JK BMS calibrates its counter to 100 %
// only at 3.50 V per cell and refuses a lower calibration voltage. So the BMS counter is calibrated only at the
// bottom and drifts for days (29.11.2026: 6 % → 0 % at once). This counter integrates the BMS current and
// calibrates at the points this system actually reaches:
//
//   - top: the inverter stops charging from the grid at its stop voltage — the pack was at ≥ TopV while charging,
//     and within a minute the current fell to almost zero with the grid still present (a grid loss turns the
//     current negative instead, so it is not mistaken for a full battery). Counter := CapacityAh.
//   - bottom: the lowest cell at or below BottomCellV under a light load (the inverter cuts off soon after).
//     Counter := 0. If a top calibration happened before, the counter's value at that moment shows how wrong the
//     assumed capacity was, and the capacity is corrected (within limits).
//
// It is labelled everywhere as "the agent's counter, may differ from the BMS".
package coulomb

import (
	"encoding/json"
	"math"
	"os"
	"time"
)

type Config struct {
	CapacityAh  float64       // usable Ah between the top and the bottom calibration points
	TopV        float64       // pack voltage that counts as "charged to the stop voltage" (27.2 V stop -> 27.1)
	TopIdleA    float64       // |current| below this after charging = the inverter stopped charging
	TopWithin   time.Duration // how soon after the last high-voltage charging sample the current must drop
	TaperA      float64       // the charge must have tapered below this (absorption) at ≥ TopV ...
	TaperWithin time.Duration // ... within this time before it stopped
	TopConfirm  time.Duration // and the current must then stay at ~0 this long (a pause that resumes is not a stop)
	BottomCellV float64       // lowest cell at or below this = empty
	BottomMaxA  float64       // ... with a discharge current smaller than this (light load, little sag)
	MinCapAh    float64       // bounds for the learned capacity
	MaxCapAh    float64
}

// Defaults for the 8S 314 Ah pack with the inverter's charge stop at 27.2 V and cutoff at 22 V.
func Defaults() Config {
	// 04.12.2026 00:36: charging at 48 A paused for 30 s (no taper before) and was taken for 100 % at 88 %;
	// the real stop at 01:43 came after a taper 48 -> ~26 A at 27.2 V, and the current then stayed at ~0
	return Config{CapacityAh: 314, TopV: 27.1, TopIdleA: 2, TopWithin: 90 * time.Second,
		TaperA: 35, TaperWithin: 15 * time.Minute, TopConfirm: 2 * time.Minute,
		BottomCellV: 2.75, BottomMaxA: 15, MinCapAh: 250, MaxCapAh: 330}
}

// State is persisted (counter.json) so a restart keeps the count.
type State struct {
	Ah          float64 `json:"ah"`           // remaining by this counter
	CapacityAh  float64 `json:"capacity_ah"`  // current capacity (default or learned)
	Updated     string  `json:"updated"`      // last integration time
	CalTime     string  `json:"cal_time"`     // last calibration
	CalKind     string  `json:"cal_kind"`     // top | bottom | bms (start-up from the BMS value)
	LastTop     string  `json:"last_top"`     // last 100 % calibration
	LastBottom  string  `json:"last_bottom"`  // last 0 % calibration
	CapLearned  string  `json:"cap_learned"`  // when the capacity was last corrected
	TopCount    int     `json:"top_count"`
	BottomCount int     `json:"bottom_count"`
}

// Counter integrates current; not safe for concurrent use (the agent calls it from the poll loop).
type Counter struct {
	cfg       Config
	st        State
	last      time.Time
	lastBMSAh float64   // the BMS counter at the last reading: its change bridges our gaps
	haveBMS   bool      // lastBMSAh is set (0 is a valid value: the BMS has just reset itself to 0 %)
	highChg   time.Time // last sample charging at or above TopV
	taper     time.Time // last sample charging at or above TopV with a tapered current (≤ TaperA)
	stopAt    time.Time // candidate stop: the current fell to ~0 here; confirmed after TopConfirm
	ahAtStop  float64   // the count at stopAt
	charging  bool      // charged for a while since the last top calibration
	atBottom  bool      // latched after a bottom calibration until the cells come up again
}

// Reading is one BMS sample plus whether the grid is present (from the inverter).
type Reading struct {
	Time    time.Time
	Current float64 // A, + charge
	PackV   float64
	CellMin float64
	BMSAh   float64 // the BMS's own remaining Ah (used only to start)
	Grid    bool
}

// Event tells the caller that something worth logging happened.
type Event struct {
	Kind string // top | bottom | capacity
	Text string
}

const layout = "2006-01-02 15:04:05"

// New starts from a saved state, or from the BMS value when there is none.
func New(cfg Config, saved *State) *Counter {
	c := &Counter{cfg: cfg}
	if saved != nil && saved.CapacityAh > 0 {
		c.st = *saved
		if t, err := time.ParseInLocation(layout, saved.Updated, time.Local); err == nil {
			c.last = t
		}
	} else {
		c.st.CapacityAh = cfg.CapacityAh
		c.st.Ah = -1 // set from the first BMS reading
	}
	return c
}

// State returns a copy of the current state.
func (c *Counter) State() State { return c.st }

// Percent is the counter in percent of the capacity, 0..100.
func (c *Counter) Percent() float64 {
	if c.st.CapacityAh <= 0 || c.st.Ah < 0 {
		return math.NaN()
	}
	return math.Max(0, math.Min(100, c.st.Ah/c.st.CapacityAh*100))
}

// Update integrates one reading and returns calibration events.
func (c *Counter) Update(r Reading) []Event {
	var evs []Event
	if c.st.Ah < 0 { // first reading ever: take the BMS value as the starting point
		c.st.Ah = math.Max(0, math.Min(r.BMSAh, c.st.CapacityAh))
		c.st.CalKind, c.st.CalTime = "bms", r.Time.Format(layout)
		c.last = r.Time
		c.st.Updated = r.Time.Format(layout)
		return nil
	}
	dt := r.Time.Sub(c.last).Seconds()
	switch {
	case dt > 0 && dt <= 120:
		c.st.Ah += r.Current * dt / 3600
	case dt > 120 && c.haveBMS && r.BMSAh >= 0:
		// a gap (agent restarted, box without power while the inverter was off, no BMS data): the BMS kept
		// counting all the time, and over a gap its *change* is good even when its absolute value has drifted.
		// Its own resets (0 %) and its 99 % cap make the change unreliable, so those cases are left alone.
		if d := r.BMSAh - c.lastBMSAh; r.BMSAh < 0.985*r2(c.st.CapacityAh) || d < 0 {
			c.st.Ah += d
		}
	}
	// every reading, including 0: a BMS reset to 0 % right before a gap is the new reference (29.11: the reset at
	// 19:17, then the box was off 19:21–21:13 while the battery took ~28 Ah; keeping the old 18.4 lost ~18 Ah)
	if r.BMSAh >= 0 {
		c.lastBMSAh, c.haveBMS = r.BMSAh, true
	}
	if dt > 0 {
		c.last = r.Time
	}
	c.st.Updated = r.Time.Format(layout)

	// top: charging at the stop voltage with a tapered current (absorption), then the current drops to ~0 with
	// the grid still there and stays there for TopConfirm — the inverter has finished. A pause that resumes, a
	// drop without a taper before it, or a grid loss is not a full battery.
	if r.Current > c.cfg.TopIdleA && r.PackV >= c.cfg.TopV {
		c.highChg = r.Time
		c.charging = true
		if r.Current <= c.cfg.TaperA {
			c.taper = r.Time
		}
	}
	idle := r.Grid && math.Abs(r.Current) <= c.cfg.TopIdleA
	switch {
	case !c.stopAt.IsZero() && !idle:
		c.stopAt = time.Time{} // charging resumed or the grid went: not a stop
	case c.stopAt.IsZero() && idle && c.charging && !c.highChg.IsZero() && r.Time.Sub(c.highChg) <= c.cfg.TopWithin &&
		!c.taper.IsZero() && r.Time.Sub(c.taper) <= c.cfg.TaperWithin:
		c.stopAt, c.ahAtStop = r.Time, c.st.Ah
	case !c.stopAt.IsZero() && idle && r.Time.Sub(c.stopAt) >= c.cfg.TopConfirm:
		// full at the moment the charge stopped, minus what went out while confirming
		c.st.Ah = c.st.CapacityAh + math.Min(0, c.st.Ah-c.ahAtStop)
		c.st.CalKind, c.st.CalTime, c.st.LastTop = "top", c.stopAt.Format(layout), c.stopAt.Format(layout)
		c.st.TopCount++
		c.charging, c.highChg, c.taper, c.stopAt = false, time.Time{}, time.Time{}, time.Time{}
		evs = append(evs, Event{"top", "счётчик агента: 100 % (инвертор закончил заряд)"})
	}

	// bottom: the weakest cell at the empty point under a light load; once, until the cells come up again
	if c.atBottom && (r.CellMin > c.cfg.BottomCellV+0.15 || r.Current > c.cfg.TopIdleA) {
		c.atBottom = false
	}
	if !c.atBottom && r.CellMin > 0 && r.CellMin <= c.cfg.BottomCellV && r.Current < 0 && -r.Current <= c.cfg.BottomMaxA {
		c.atBottom = true
		before := c.st.Ah
		c.st.Ah = 0
		c.st.CalKind, c.st.CalTime, c.st.LastBottom = "bottom", r.Time.Format(layout), r.Time.Format(layout)
		c.st.BottomCount++
		evs = append(evs, Event{"bottom", "счётчик агента: 0 % (слабая ячейка дошла до нижней точки)"})
		// a top calibration within a week before: the leftover shows the capacity error
		if top, err := time.ParseInLocation(layout, c.st.LastTop, time.Local); err == nil && r.Time.Sub(top) < 7*24*time.Hour &&
			math.Abs(before) > 2 {
			nc := math.Max(c.cfg.MinCapAh, math.Min(c.cfg.MaxCapAh, c.st.CapacityAh-before))
			if math.Abs(nc-c.st.CapacityAh) >= 1 {
				evs = append(evs, Event{"capacity", capText(c.st.CapacityAh, nc)})
				c.st.CapacityAh = math.Round(nc)
				c.st.CapLearned = r.Time.Format(layout)
			}
		}
	}
	// guard against drift past the ends between calibrations
	if c.st.Ah > c.st.CapacityAh {
		c.st.Ah = c.st.CapacityAh
	}
	if c.st.Ah < 0 {
		c.st.Ah = 0
	}
	return evs
}

// r2: the BMS caps its counter near 99 % of its own capacity; compare against that, not against ours.
func r2(capAh float64) float64 { return capAh }

func capText(old, nc float64) string {
	return "счётчик агента: ёмкость между 100 % и 0 % уточнена " + ftoa(old) + " → " + ftoa(nc) + " А·ч"
}

func ftoa(x float64) string { b, _ := json.Marshal(math.Round(x)); return string(b) }

// Load reads a saved state; nil when there is none.
func Load(path string) *State {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var s State
	if json.Unmarshal(b, &s) != nil || s.CapacityAh <= 0 {
		return nil
	}
	return &s
}

// Save writes the state atomically.
func (c *Counter) Save(path string) error {
	b, _ := json.MarshalIndent(c.st, "", " ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
