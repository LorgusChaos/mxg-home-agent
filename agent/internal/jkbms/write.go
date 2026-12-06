package jkbms

import (
	"fmt"
	"math"
)

// Writing JK BMS settings (JK02_32S, per github.com/syssi/esphome-jk-bms, jk_bms_ble.cpp build_frame and
// number/__init__.py): a 20-byte frame AA 55 90 EB, byte 4 = register, byte 5 = value length (4), bytes 6..9 =
// value little-endian, the rest zero, byte 19 = low byte of the sum of bytes 0..18. Volts go as millivolts,
// capacity as mAh. The BMS answers with a short frame (register 0xC8); the agent checks the result by re-reading
// the settings frame (0x01), which the bridge requests with 0x96 after each write.
//
// Only a short whitelist is writable, with limits tighter than the BMS allows. Protection thresholds (cell UVP/OVP,
// power-off voltage) and currents are shown but never written: a mistake there can damage the battery.

// Writable is one setting the viewer may change.
type Writable struct {
	Key    string  `json:"key"`
	Name   string  `json:"name"`
	Unit   string  `json:"unit"`
	Reg    byte    `json:"reg"`
	Factor float64 `json:"factor"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Step   float64 `json:"step"`
	Dec    int     `json:"dec"`
	Help   string  `json:"help"`
	get    func(Settings) float64
}

// Get returns the setting's value in s.
func (w Writable) Get(s Settings) float64 { return w.get(s) }

var WritableSettings = []Writable{
	{Key: "soc100_v", Name: "Калибровка «100 %» (напряжение ячейки)", Unit: "В", Reg: 0x07, Factor: 1000, Min: 3.30, Max: 3.55, Step: 0.005, Dec: 3,
		Help: "Когда ячейка доходит до этого напряжения, счётчик заряда ставится на 100 %. Под остановку заряда инвертора 27,2 В — 3,40 В.",
		get:  func(s Settings) float64 { return s.SOC100V }},
	{Key: "soc0_v", Name: "Калибровка «0 %» (напряжение ячейки)", Unit: "В", Reg: 0x08, Factor: 1000, Min: 2.60, Max: 3.10, Step: 0.005, Dec: 3,
		Help: "Когда ячейка опускается до этого напряжения, счётчик заряда ставится на 0 %. Не ниже защиты от переразряда.",
		get:  func(s Settings) float64 { return s.SOC0V }},
	{Key: "balance_start_v", Name: "Начало балансировки", Unit: "В", Reg: 0x22, Factor: 1000, Min: 3.30, Max: 3.50, Step: 0.005, Dec: 3,
		Help: "Балансировщик работает, только когда ячейки выше этого напряжения.",
		get:  func(s Settings) float64 { return s.BalanceStartV }},
	{Key: "balance_trigger_v", Name: "Порог разброса для балансировки", Unit: "В", Reg: 0x06, Factor: 1000, Min: 0.005, Max: 0.050, Step: 0.001, Dec: 3,
		Help: "Балансировка включается, когда разница между ячейками больше порога.",
		get:  func(s Settings) float64 { return s.BalanceTrigger }},
	{Key: "capacity_ah", Name: "Ёмкость батареи", Unit: "А·ч", Reg: 0x20, Factor: 1000, Min: 250, Max: 330, Step: 1, Dec: 0,
		Help: "По ней BMS считает проценты. Менять, только если измерена реальная ёмкость.",
		get:  func(s Settings) float64 { return s.CapacityAh }},
}

// FindWritable looks a writable setting up by key.
func FindWritable(key string) (Writable, bool) {
	for _, w := range WritableSettings {
		if w.Key == key {
			return w, true
		}
	}
	return Writable{}, false
}

// Check validates v for w against its limits and against the current settings (cross-checks).
func (w Writable) Check(v float64, cur Settings) error {
	if math.IsNaN(v) || v < w.Min-1e-9 || v > w.Max+1e-9 {
		return fmt.Errorf("%s: допустимо %.*f…%.*f %s", w.Name, w.Dec, w.Min, w.Dec, w.Max, w.Unit)
	}
	switch w.Key {
	case "soc0_v":
		if cur.CellUVP > 0 && v < cur.CellUVP+0.02 {
			return fmt.Errorf("калибровка «0 %%» должна быть выше защиты ячейки (%.3f В) хотя бы на 0,02 В", cur.CellUVP)
		}
		if cur.SOC100V > 0 && v >= cur.SOC100V-0.3 {
			return fmt.Errorf("калибровка «0 %%» слишком близко к «100 %%» (%.3f В)", cur.SOC100V)
		}
	case "soc100_v":
		if cur.CellOVP > 0 && v > cur.CellOVP-0.05 {
			return fmt.Errorf("калибровка «100 %%» должна быть ниже защиты ячейки (%.3f В) хотя бы на 0,05 В", cur.CellOVP)
		}
		if cur.SOC0V > 0 && v <= cur.SOC0V+0.3 {
			return fmt.Errorf("калибровка «100 %%» слишком близко к «0 %%» (%.3f В)", cur.SOC0V)
		}
	case "balance_start_v":
		if cur.CellOVP > 0 && v > cur.CellOVP-0.1 {
			return fmt.Errorf("начало балансировки слишком близко к защите ячейки (%.3f В)", cur.CellOVP)
		}
	}
	return nil
}

// Raw is the register value for v (millivolts or mAh).
func (w Writable) Raw(v float64) uint32 { return uint32(math.Round(v * w.Factor)) }

// Same says whether the BMS now holds v (within half a raw unit).
func (w Writable) Same(s Settings, v float64) bool {
	return math.Abs(w.Get(s)-v) < 0.5/w.Factor+1e-9
}

// WriteFrame builds the 20-byte register write.
func WriteFrame(reg byte, value uint32) [20]byte {
	var f [20]byte
	f[0], f[1], f[2], f[3] = 0xAA, 0x55, 0x90, 0xEB
	f[4], f[5] = reg, 4
	f[6], f[7], f[8], f[9] = byte(value), byte(value>>8), byte(value>>16), byte(value>>24)
	var sum byte
	for i := 0; i < 19; i++ {
		sum += f[i]
	}
	f[19] = sum
	return f
}

// ReadOnly lists the settings that are shown but never written.
func ReadOnly(s Settings) []map[string]any {
	row := func(name string, v float64, unit string, dec int) map[string]any {
		return map[string]any{"name": name, "value": v, "unit": unit, "dec": dec}
	}
	return []map[string]any{
		row("Защита ячейки снизу (UVP)", s.CellUVP, "В", 3), row("Восстановление после UVP", s.CellUVPRecovery, "В", 3),
		row("Защита ячейки сверху (OVP)", s.CellOVP, "В", 3), row("Восстановление после OVP", s.CellOVPRecovery, "В", 3),
		row("Отключение BMS", s.PowerOffV, "В", 3), row("Ток заряда макс.", s.MaxChargeA, "А", 0),
		row("Ток разряда макс.", s.MaxDischargeA, "А", 0), row("Ток балансировки макс.", s.MaxBalanceA, "А", 1),
	}
}
