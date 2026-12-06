package main

import (
	"math"
	"net/http"
	"sort"
)

// Energy balance for a period, split by inverter mode, with efficiencies of the conversion stages.
//
// What the data can and cannot tell (checked on a PV18-3224 VPM II):
//   - on battery (work_state 2) the inverter measures its output (load_w, e_load grows) and the BMS measures what
//     the battery gave -> inverter efficiency and its own consumption;
//   - on grid (bypass, work_state 4) the household load goes through the bypass relay and is NOT measured
//     (load_w = 0, e_load does not grow). grid_w < 0 is the AC power taken by the charger; the BMS measures what
//     the battery received -> charger efficiency. e_buy grows by about the charging energy only.
//   - efficiencies use only intervals where BOTH inverter and BMS data exist ("paired"); counters (0.1 kWh steps,
//     increments across data gaps) are reported separately as totals.

const maxGap = 60 // s: longer gaps are not integrated (no data)

type modeEnergy struct {
	Hours       float64 `json:"hours"`        // inverter data in this mode
	PairedHours float64 `json:"paired_hours"` // inverter and BMS both present
	// inverter counters (kWh, increments that appear in this mode, incl. across gaps)
	CLoad       float64 `json:"c_load"`
	CBuy        float64 `json:"c_buy"`
	CDischarge  float64 `json:"c_discharge"`
	CGridCharge float64 `json:"c_grid_charge"`
	// integrals of inverter power over paired intervals (kWh)
	Load     float64 `json:"load"`      // delivered to the load (load_w)
	InvOut   float64 `json:"inv_out"`   // inverter output (inv_w > 0)
	GridIn   float64 `json:"grid_in"`   // AC taken for charging (-grid_w, grid_w < 0)
	BattInv  float64 `json:"batt_inv"`  // battery power as the inverter sees it (|batt_w|)
	LoadAll  float64 `json:"load_all"`  // load_w over all intervals of this mode (incl. without BMS)
	GridInAll float64 `json:"grid_in_all"`
	// BMS integrals (paired with an inverter reading of this mode)
	BmsOut float64 `json:"bms_out"` // kWh given by the battery
	BmsIn  float64 `json:"bms_in"`  // kWh received
	AhOut  float64 `json:"ah_out"`
	AhIn   float64 `json:"ah_in"`
	// battery mode only: the BMS sees charging while there is no grid = an external DC source (power bank,
	// generator charger) feeds the battery directly, past the inverter; BmsIn/AhIn of this mode is that energy
	ExtHours float64 `json:"ext_hours"`
	ExtLoad  float64 `json:"ext_load"`             // kWh to the load during those hours
	ExtInv   *float64 `json:"ext_inv_est,omitempty"` // estimated inverter draw then (model), kWh
	ExtGross *float64 `json:"ext_gross,omitempty"`   // external source delivered ≈ BmsIn + ExtInv
}

type energyReport struct {
	From  string  `json:"from"`
	To    string  `json:"to"`
	Hours float64 `json:"hours"`
	Batt  modeEnergy `json:"battery"`
	Grid  modeEnergy `json:"grid"`
	// BMS without inverter data (link gaps): mode unknown
	UnBmsOut float64 `json:"unpaired_bms_out"`
	UnBmsIn  float64 `json:"unpaired_bms_in"`
	UnHours  float64 `json:"unpaired_hours"`
	// whole-period counters (last - first, incl. gaps)
	TotLoad       float64  `json:"tot_load"`
	TotBuy        float64  `json:"tot_buy"`
	TotDischarge  float64  `json:"tot_discharge"`
	TotGridCharge float64  `json:"tot_grid_charge"`
	SocStart      *float64 `json:"soc_start"`
	SocEnd        *float64 `json:"soc_end"`
	AhStart       *float64 `json:"ah_start"`
	AhEnd         *float64 `json:"ah_end"`
	VAvg          float64  `json:"v_avg"`
	BmsInTotal    float64  `json:"bms_in_total"`
	BmsOutTotal   float64  `json:"bms_out_total"`
	AhInTotal     float64  `json:"ah_in_total"`
	AhOutTotal    float64  `json:"ah_out_total"`
	Inv           invModel `json:"inv"`
	Model         modelInfo `json:"model"`
	Days          []dayEnergy `json:"days,omitempty"`
	acc           map[int64]*minuteAcc
}

type dayEnergy struct {
	Day       string   `json:"day"`
	BattHours float64  `json:"batt_hours"`
	GridHours float64  `json:"grid_hours"`
	Load      float64  `json:"load"`     // kWh to the load on battery (counter)
	BmsOut    float64  `json:"bms_out"`  // kWh from the battery
	GridIn    float64  `json:"grid_in"`  // kWh AC into the charger (paired integral)
	BmsIn     float64  `json:"bms_in"`   // kWh into the battery
	ExtIn     float64  `json:"ext_in"`   // kWh into the battery from an external source while on battery (no grid)
	ExtHours  float64  `json:"ext_hours"`
	ExtGross  *float64 `json:"ext_gross"` // external source delivered, incl. the inverter's draw meanwhile (model)
	IdleW     *float64 `json:"idle_w"`    // this day's idle draw at the period's conversion efficiency
	InvMin    int      `json:"inv_minutes"`
	InvEff    *float64 `json:"inv_eff"`  // %, clean minutes only
	ChgEff    *float64 `json:"chg_eff"`  // %
	InvLossW  *float64 `json:"inv_loss_w"`
}

func modeOf(ws float64) int { // 2 battery, 4 grid, 0 other
	switch int(ws) {
	case 2:
		return 2
	case 3, 4, 6:
		return 4
	}
	return 0
}

func r3(x float64) float64 { return math.Round(x*1000) / 1000 }

func computeEnergy(from, to string) energyReport {
	inv := readRangeP("data", from, to)
	bms := readRangeP("bms", from, to)
	rep := energyReport{From: from, To: to}
	bucket := func(m int) *modeEnergy {
		switch m {
		case 2:
			return &rep.Batt
		case 4:
			return &rep.Grid
		}
		return nil
	}
	near := func(rows []row, t int64) (row, bool) { // reading within maxGap at or before t
		i := sort.Search(len(rows), func(i int) bool { return rows[i].t > t }) - 1
		if i < 0 || t-rows[i].t > maxGap {
			return row{}, false
		}
		return rows[i], true
	}

	// per-minute sums for the inverter model (see invmodel.go)
	acc := map[int64]*minuteAcc{}
	minute := func(t int64) *minuteAcc {
		m := acc[t/60]
		if m == nil {
			m = &minuteAcc{}
			acc[t/60] = m
		}
		return m
	}

	// --- inverter ---
	counters := []string{"e_load", "e_buy", "e_discharge", "e_grid_charge"}
	first, last := map[string]float64{}, map[string]float64{}
	for i, r := range inv {
		if m := minute(r.t); modeOf(r.vals["work_state"]) == 2 {
			m.loadSum += r.vals["load_w"]
			m.ln++
		} else {
			m.dirty = true
		}
		for _, c := range counters {
			if v, ok := r.vals[c]; ok && v > 0 {
				if _, ok := first[c]; !ok {
					first[c] = v
				}
				last[c] = v
			}
		}
		if i == 0 {
			continue
		}
		p := inv[i-1]
		b := bucket(modeOf(r.vals["work_state"]))
		inc := func(c string) float64 {
			a, ok1 := p.vals[c]
			z, ok2 := r.vals[c]
			if !ok1 || !ok2 || a <= 0 || z < a || z-a > 50 {
				return 0
			}
			return z - a
		}
		if b != nil {
			b.CLoad += inc("e_load")
			b.CBuy += inc("e_buy")
			b.CDischarge += inc("e_discharge")
			b.CGridCharge += inc("e_grid_charge")
		}
		dt := float64(r.t - p.t)
		if dt <= 0 || dt > maxGap || b == nil {
			continue
		}
		h := dt / 3600
		b.Hours += h
		rep.Hours += h
		load := p.vals["load_w"] * h / 1000
		gridIn := math.Max(0, -p.vals["grid_w"]) * h / 1000
		b.LoadAll += load
		b.GridInAll += gridIn
		if _, ok := near(bms, r.t); ok {
			b.PairedHours += h
			b.Load += load
			b.GridIn += gridIn
			b.InvOut += math.Max(0, p.vals["inv_w"]) * h / 1000
			b.BattInv += math.Abs(p.vals["batt_w"]) * h / 1000
		}
	}
	diff := func(c string) float64 { return math.Max(0, last[c]-first[c]) }
	rep.TotLoad, rep.TotBuy, rep.TotDischarge, rep.TotGridCharge =
		r3(diff("e_load")), r3(diff("e_buy")), r3(diff("e_discharge")), r3(diff("e_grid_charge"))

	// --- BMS ---
	var vSum float64
	var vN int
	for i, r := range bms {
		if m := minute(r.t); r.vals["current"] > -0.3 {
			m.dirty = true // idle or charging: not a clean discharge minute
		} else {
			m.battSum += -r.vals["power"]
			m.bn++
		}
		if v, ok := r.vals["voltage"]; ok {
			vSum += v
			vN++
		}
		if s, ok := r.vals["soc"]; ok {
			if rep.SocStart == nil {
				x := s
				rep.SocStart = &x
			}
			y := s
			rep.SocEnd = &y
		}
		if a, ok := r.vals["remaining_ah"]; ok {
			if rep.AhStart == nil {
				x := a
				rep.AhStart = &x
			}
			y := a
			rep.AhEnd = &y
		}
		if i == 0 {
			continue
		}
		p := bms[i-1]
		dt := float64(r.t - p.t)
		if dt <= 0 || dt > maxGap {
			continue
		}
		h := dt / 3600
		w, a := p.vals["power"], p.vals["current"]
		in, out := math.Max(0, w)*h/1000, math.Max(0, -w)*h/1000
		rep.BmsInTotal += in
		rep.BmsOutTotal += out
		rep.AhInTotal += math.Max(0, a) * h
		rep.AhOutTotal += math.Max(0, -a) * h
		var b *modeEnergy
		ir, haveInv := near(inv, r.t)
		if haveInv {
			b = bucket(modeOf(ir.vals["work_state"]))
		}
		if b == nil {
			rep.UnBmsIn += in
			rep.UnBmsOut += out
			rep.UnHours += h
			continue
		}
		b.BmsIn += in
		b.BmsOut += out
		b.AhIn += math.Max(0, a) * h
		b.AhOut += math.Max(0, -a) * h
		if b == &rep.Batt && a > 0.5 {
			b.ExtHours += h
			b.ExtLoad += math.Max(0, ir.vals["load_w"]) * h / 1000
		}
	}
	rep.Inv, rep.acc = fitInvModel(acc), acc
	if vN > 0 {
		rep.VAvg = math.Round(vSum/float64(vN)*100) / 100
	}
	for _, m := range []*modeEnergy{&rep.Batt, &rep.Grid} {
		for _, p := range []*float64{&m.Hours, &m.PairedHours, &m.CLoad, &m.CBuy, &m.CDischarge, &m.CGridCharge,
			&m.Load, &m.InvOut, &m.GridIn, &m.BattInv, &m.LoadAll, &m.GridInAll, &m.BmsOut, &m.BmsIn, &m.AhOut, &m.AhIn,
			&m.ExtHours, &m.ExtLoad} {
			*p = r3(*p)
		}
	}
	for _, p := range []*float64{&rep.Hours, &rep.UnBmsIn, &rep.UnBmsOut, &rep.UnHours, &rep.BmsInTotal, &rep.BmsOutTotal,
		&rep.AhInTotal, &rep.AhOutTotal} {
		*p = r3(*p)
	}
	return rep
}

// modelInfo says where the inverter model came from.
type modelInfo struct {
	From    string   `json:"from"`
	To      string   `json:"to"`
	Minutes int      `json:"minutes"`
	IdleW   *float64 `json:"idle_w"`
	ConvEff *float64 `json:"conv_eff"`
	R2      *float64 `json:"r2"`
}

const modelDays = 30

// inverterModel fits the model on the last modelDays days of data, not on the shown period: the model is a property
// of the inverter, and one day rarely has the load range to fit it. Falls back to the period's own fit.
func inverterModel(period energyReport) modelInfo {
	all := days()
	if len(all) > modelDays {
		all = all[len(all)-modelDays:]
	}
	if len(all) > 0 {
		var g invModel
		if all[0] == period.From && all[len(all)-1] == period.To {
			g = period.Inv
		} else {
			g = computeEnergy(all[0], all[len(all)-1]).Inv
		}
		if g.ConvEff != nil {
			return modelInfo{From: all[0], To: all[len(all)-1], Minutes: g.Minutes, IdleW: g.IdleW, ConvEff: g.ConvEff, R2: g.R2}
		}
	}
	p := period.Inv
	return modelInfo{From: period.From, To: period.To, Minutes: p.Minutes, IdleW: p.IdleW, ConvEff: p.ConvEff, R2: p.R2}
}

// applyModel sets the period's idle draw at the model's conversion efficiency and the external source estimate.
func (rep *energyReport) applyModel(mi modelInfo) {
	rep.Model = mi
	if mi.ConvEff == nil {
		return
	}
	rep.Inv.ConvEff, rep.Inv.R2 = mi.ConvEff, mi.R2
	rep.Inv.IdleW = idleWith(rep.acc, *mi.ConvEff)
	rep.Batt.setExternal(invModel{IdleW: mi.IdleW, ConvEff: mi.ConvEff})
}

// setExternal estimates, with the inverter model, what the inverter drew while an external source charged the
// battery, and so what that source really delivered.
func (m *modeEnergy) setExternal(mod invModel) {
	m.ExtInv, m.ExtGross = nil, nil
	if m.ExtHours < 0.05 {
		return
	}
	if d := mod.inverterDrawKWh(m.ExtHours, m.ExtLoad); d != nil {
		m.ExtInv = d
		m.ExtGross = fptr(m.BmsIn+*d, 3)
	}
}

func pct(a, b float64) *float64 {
	if b < 0.05 || a < 0 { // under 50 Wh the ratio is noise
		return nil
	}
	x := math.Round(a/b*1000) / 10
	return &x
}

func registerEnergyAPI(mux *http.ServeMux) {
	mux.HandleFunc("/api/energy", func(w http.ResponseWriter, r *http.Request) {
		from, to := rangeParams(r)
		rep := computeEnergy(from, to)
		gm := inverterModel(rep)
		rep.applyModel(gm)
		for _, d := range days() {
			if d < from || d > to {
				continue
			}
			e := computeEnergy(d, d)
			e.applyModel(gm)
			de := dayEnergy{Day: d, BattHours: e.Batt.Hours, GridHours: e.Grid.Hours, Load: r3(e.Batt.CLoad),
				BmsOut: r3(e.Batt.BmsOut), GridIn: r3(e.Grid.GridIn), BmsIn: r3(e.Grid.BmsIn),
				ExtIn: r3(e.Batt.BmsIn), ExtHours: e.Batt.ExtHours, ExtGross: e.Batt.ExtGross,
				IdleW: e.Inv.IdleW, InvMin: e.Inv.Minutes}
			if e.Inv.Minutes >= 30 { // clean minutes only: external charging no longer distorts it
				de.InvEff, de.InvLossW = e.Inv.AvgEff, e.Inv.AvgLossW
			}
			de.ChgEff = pct(e.Grid.BmsIn, e.Grid.GridIn)
			rep.Days = append(rep.Days, de)
		}
		writeJSON(w, rep)
	})
}
