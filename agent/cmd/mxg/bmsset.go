//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"mxg/internal/jkbms"
	"mxg/internal/rules"
)

// BMS settings: the viewer sends "bms_set" / "bms_read" commands (same cmd files as for the inverter). The agent
// checks the key and value (jkbms.WritableSettings), asks the bridge app to write the register, and confirms the
// write by a fresh settings frame (0x01) that shows the new value. bms_settings.json is the snapshot the viewer shows.

var (
	snapMu            sync.Mutex // the poll loop and BMS command goroutines both refresh the snapshot
	lastSettingsFrame time.Time
)

type bmsSettingsFile struct {
	Time     string             `json:"time"`  // when the BMS sent the frame
	Values   map[string]float64 `json:"values"` // writable settings by key
	ReadOnly []map[string]any   `json:"readonly"`
	Balancer bool               `json:"balancer"`
	Charge   bool               `json:"charge"`
	Disch    bool               `json:"discharge"`
}

// snapshotBMSSettings writes bms_settings.json when the bridge has a newer settings frame (called from pollBMS).
func (a *agent) snapshotBMSSettings() {
	snapMu.Lock()
	defer snapMu.Unlock()
	f, t, err := jkbms.ReadFrame(jkbms.BridgeDir, 0x01)
	if err != nil || !t.After(lastSettingsFrame) {
		return
	}
	s, err := jkbms.DecodeSettings(f)
	if err != nil {
		return
	}
	lastSettingsFrame = t
	out := bmsSettingsFile{Time: t.Format("2006-01-02 15:04:05"), Values: map[string]float64{}, ReadOnly: jkbms.ReadOnly(s),
		Balancer: s.BalancerSwitch, Charge: s.ChargeSwitch, Disch: s.DischargeSwitch}
	for _, w := range jkbms.WritableSettings {
		out.Values[w.Key] = w.Get(s)
	}
	b, _ := json.MarshalIndent(out, "", " ")
	tmp := filepath.Join(a.dir, "bms_settings.json.tmp")
	if os.WriteFile(tmp, b, 0644) == nil {
		os.Rename(tmp, filepath.Join(a.dir, "bms_settings.json"))
	}
}

func bridgeIntent(args ...string) error {
	a := append([]string{"/system/bin/am", "startservice", "-n", "com.mxg.bmsbridge/.BridgeService"}, args...)
	out, err := exec.Command("/system/bin/sh", a...).CombinedOutput()
	if err != nil || strings.Contains(string(out), "Error") {
		return fmt.Errorf("мост BMS: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// freshSettings waits for a settings frame sent after since.
func freshSettings(since time.Time, timeout time.Duration) (jkbms.Settings, time.Time, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		f, t, err := jkbms.ReadFrame(jkbms.BridgeDir, 0x01)
		if err != nil || !t.After(since) {
			continue
		}
		s, err := jkbms.DecodeSettings(f)
		if err != nil {
			continue
		}
		return s, t, nil
	}
	return jkbms.Settings{}, time.Time{}, fmt.Errorf("BMS не прислала настройки за %s (нет связи по Bluetooth?)", timeout)
}

// writeAck finds the BMS's answer to write id in the bridge log: the first "ack" line after "... id <id>: sent".
// Returns the status byte as hex ("01" taken, "00" refused).
func writeAck(id string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(jkbms.BridgeDir, "bridge.log"))
	if err != nil {
		return "", false
	}
	if len(b) > 16<<10 {
		b = b[len(b)-16<<10:]
	}
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		if !strings.Contains(l, "id "+id+": sent") {
			continue
		}
		for _, n := range lines[i+1:] {
			if j := strings.Index(n, " ack "); j >= 0 {
				hx := strings.TrimSpace(n[j+5:])
				if len(hx) >= 14 && strings.HasPrefix(hx, "aa5590ebc801") {
					return hx[12:14], true
				}
				return "", false
			}
		}
	}
	return "", false
}

// runBMSCommand runs in its own goroutine: a BMS write can take half a minute and must not hold up the inverter poll.
func (a *agent) runBMSCommand(c command) {
	res := cmdResult{ID: c.ID, Key: c.Key}
	defer func() {
		log.Printf("cmd %s %s %s=%v: ok=%v %s", c.ID, c.Op, c.Key, c.Value, res.OK, res.Error)
		a.writeResult(res)
		a.snapshotBMSSettings()
	}()
	switch c.Op {
	case "bms_read":
		t0 := time.Now()
		if err := bridgeIntent("--ez", "settings", "true"); err != nil {
			res.Error = err.Error()
			return
		}
		if _, _, err := freshSettings(t0, 30*time.Second); err != nil {
			res.Error = err.Error()
			return
		}
		res.OK = true
	case "bms_set":
		w, ok := jkbms.FindWritable(c.Key)
		if !ok {
			res.Error = "эту настройку BMS менять нельзя"
			return
		}
		f, _, err := jkbms.ReadFrame(jkbms.BridgeDir, 0x01)
		if err != nil {
			res.Error = "нет текущих настроек BMS: " + err.Error()
			return
		}
		cur, err := jkbms.DecodeSettings(f)
		if err != nil {
			res.Error = err.Error()
			return
		}
		if err := w.Check(c.Value, cur); err != nil {
			res.Error = err.Error()
			return
		}
		res.Before = w.Get(cur)
		if w.Same(cur, c.Value) {
			res.OK, res.After, res.Text = true, res.Before, "уже установлено"
			return
		}
		t0 := time.Now()
		raw := w.Raw(c.Value)
		if err := bridgeIntent("--ei", "reg", strconv.Itoa(int(w.Reg)), "--ei", "val", strconv.FormatUint(uint64(raw), 10),
			"--es", "id", c.ID); err != nil {
			res.Error = err.Error()
			return
		}
		// the BMS answers a write at once with AA 55 90 EB C8 01 <status>: 01 taken, 00 refused (01.12: 3.40 and
		// 3.45 V for the 100 % calibration were refused). The bridge logs it right after the write line.
		time.Sleep(3 * time.Second)
		if st, ok := writeAck(c.ID); ok && st == "00" {
			res.Error = "BMS отклонила значение (ответ c8 01 00): у неё свои ограничения на эту настройку"
			return
		}
		// two fresh frames at most: the first one may have been requested before the write took effect
		for i := 0; i < 2; i++ {
			s, t, err := freshSettings(t0, 30*time.Second)
			if err != nil {
				res.Error = err.Error()
				if b, e := os.ReadFile(filepath.Join(jkbms.BridgeDir, "write_"+c.ID+".txt")); e == nil {
					res.Error += "; мост: " + strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", " ")
				}
				return
			}
			res.After = w.Get(s)
			if w.Same(s, c.Value) {
				res.OK = true
				res.Text = fmt.Sprintf("%s: %.*f → %.*f %s", w.Name, w.Dec, res.Before, w.Dec, res.After, w.Unit)
				a.notify([]rules.Event{{Time: time.Now(), Kind: "bms_setting", Notify: true, Text: "⚙️ BMS: " + res.Text}})
				return
			}
			t0 = t
			bridgeIntent("--ez", "settings", "true")
		}
		res.Error = fmt.Sprintf("BMS не приняла значение: сейчас %.*f %s", w.Dec, res.After, w.Unit)
	}
}
