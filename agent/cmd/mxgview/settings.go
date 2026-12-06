package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mxg/internal/jkbms"
	"mxg/internal/must"
)

// Settings go through the agent: the viewer sends the command over the agent's HTTP channel (or, as the fallback,
// drops a command file into /data/mxg/cmd over adb) and waits for the agent's result. The agent re-checks every
// value against its own whitelist and limits.

var cmdMu sync.Mutex // one command at a time

type settingsFile struct {
	Time   string             `json:"time"`
	Raw    map[string]uint16  `json:"raw"`
	Values map[string]float64 `json:"values"`
}

func loadSettings() (settingsFile, error) {
	var f settingsFile
	b, err := os.ReadFile(filepath.Join(*dataDir, "settings.json"))
	if err != nil {
		return f, err
	}
	return f, json.Unmarshal(b, &f)
}

func newID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return time.Now().Format("150405") + "-" + hex.EncodeToString(b)
}

// runCommand pushes a command to the box and waits for the agent's result.
func runCommand(cmd map[string]any) (map[string]any, error) {
	cmdMu.Lock()
	defer cmdMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	id := newID()
	cmd["id"] = id
	cmd["expires"] = time.Now().Add(2 * time.Minute).Unix()

	// HTTP channel first: if the agent answers its status, the command goes there and nowhere else (never twice)
	if c := apiClient(); c != nil {
		var err error
		for i := 0; i < 3; i++ { // the link drops for seconds: a few short tries before giving up on HTTP
			sctx, scancel := context.WithTimeout(ctx, 15*time.Second)
			_, err = c.Status(sctx)
			scancel()
			if err == nil {
				break
			}
		}
		recent := time.Since(time.Unix(lastHTTPOK.Load(), 0)) < 15*time.Minute
		if err == nil || recent { // HTTP worked a moment ago: stay on it rather than open adb sessions
			hctx, hcancel := context.WithTimeout(ctx, 110*time.Second)
			defer hcancel()
			r, err := c.Command(hctx, cmd)
			if err != nil {
				return nil, err
			}
			fctx, fcancel := context.WithTimeout(ctx, 60*time.Second)
			snap := "settings.json"
			if op, _ := cmd["op"].(string); strings.HasPrefix(op, "bms_") {
				snap = "bms_settings.json"
			}
			c.FetchWhole(fctx, snap, filepath.Join(*dataDir, snap)) // fresh snapshot
			fcancel()
			return r, nil
		}
		log.Printf("command over http: %v — using adb", err)
	}

	b, _ := json.Marshal(cmd)
	tmp := filepath.Join(os.TempDir(), "mxg-"+id+".json")
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return nil, err
	}
	defer os.Remove(tmp)

	bx := boxAddr()
	if bx == "" {
		return nil, fmt.Errorf("адрес приставки не задан (Настройки → Адрес приставки)")
	}
	devs, _ := adb(ctx, "devices")
	if !strings.Contains(devs, bx+"\tdevice") {
		adb(ctx, "connect", bx)
	}
	remoteTmp := "/data/mxg/cmd/" + id + ".tmp"
	pushed := false
	for i := 0; i < 5 && !pushed; i++ {
		if _, err := adb(ctx, "-s", bx, "push", tmp, remoteTmp); err == nil {
			if out, err := adb(ctx, "-s", bx, "shell", "mv "+remoteTmp+" /data/mxg/cmd/"+id+".json && echo ok"); err == nil && strings.Contains(out, "ok") {
				pushed = true
			}
		}
		if !pushed {
			time.Sleep(3 * time.Second)
		}
	}
	if !pushed {
		return nil, fmt.Errorf("не удалось передать команду на приставку (связь)")
	}
	res := "/data/mxg/cmd/" + id + ".result.json"
	deadline := time.Now().Add(100 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		out, err := adb(ctx, "-s", bx, "shell", "cat "+res+" 2>/dev/null")
		out = strings.TrimSpace(out)
		if err != nil || !strings.HasPrefix(out, "{") {
			continue
		}
		var r map[string]any
		if json.Unmarshal([]byte(out), &r) != nil {
			continue
		}
		adb(ctx, "-s", bx, "shell", "rm -f "+res)
		// fresh settings.json
		snap := "settings.json"
		if op, _ := cmd["op"].(string); strings.HasPrefix(op, "bms_") {
			snap = "bms_settings.json"
		}
		adb(ctx, "-s", bx, "pull", "/data/mxg/"+snap, filepath.Join(*dataDir, snap))
		return r, nil
	}
	return nil, fmt.Errorf("агент не ответил за 100 с (команда могла выполниться позже — проверьте журнал событий)")
}

// ---------- BMS settings (JK, through the agent and the bridge app) ----------

func registerBMSSettingsAPI(mux *http.ServeMux) {
	// the agent's own charge counter (counter.json, synced like the other files)
	mux.HandleFunc("/api/counter", func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile(filepath.Join(*dataDir, "counter.json"))
		if err != nil {
			http.Error(w, "no counter", http.StatusNotFound)
			return
		}
		var st map[string]any
		if json.Unmarshal(b, &st) != nil {
			http.Error(w, "bad counter", http.StatusInternalServerError)
			return
		}
		pct := 0.0
		if ah, ok := st["ah"].(float64); ok {
			if c, ok := st["capacity_ah"].(float64); ok && c > 0 {
				pct = math.Max(0, math.Min(100, ah/c*100))
			}
		}
		writeJSON(w, map[string]any{"state": st, "percent": pct})
	})
	mux.HandleFunc("/api/bms_settings", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{"defs": jkbms.WritableSettings}
		var snap map[string]any
		if b, err := os.ReadFile(filepath.Join(*dataDir, "bms_settings.json")); err == nil && json.Unmarshal(b, &snap) == nil {
			resp["snapshot"] = snap
		} else {
			resp["error"] = "настройки BMS ещё не получены с приставки (нужен агент 0.6+)"
		}
		writeJSON(w, resp)
	})
	mux.HandleFunc("/api/bms_settings/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		res, err := runCommand(map[string]any{"op": "bms_read"})
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("/api/bms_settings/set", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Key   string  `json:"key"`
			Value float64 `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": "bad request"})
			return
		}
		def, ok := jkbms.FindWritable(req.Key)
		if !ok {
			writeJSON(w, map[string]any{"ok": false, "error": "эту настройку BMS менять нельзя"})
			return
		}
		if req.Value < def.Min-1e-9 || req.Value > def.Max+1e-9 { // the agent checks again, with the current BMS values
			writeJSON(w, map[string]any{"ok": false, "error": fmt.Sprintf("допустимо %.*f…%.*f %s", def.Dec, def.Min, def.Dec, def.Max, def.Unit)})
			return
		}
		log.Printf("bms_settings/set %s = %v: request", req.Key, req.Value)
		res, err := runCommand(map[string]any{"op": "bms_set", "key": req.Key, "value": req.Value})
		if err != nil {
			log.Printf("bms_settings/set %s = %v: %v", req.Key, req.Value, err)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		log.Printf("bms_settings/set %s = %v: %v", req.Key, req.Value, res)
		writeJSON(w, res)
	})
}

func registerSettingsAPI(mux *http.ServeMux) {
	registerBMSSettingsAPI(mux)
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		f, err := loadSettings()
		resp := map[string]any{"defs": must.Settings}
		if err == nil {
			resp["time"], resp["values"] = f.Time, f.Values
		} else {
			resp["error"] = "настройки ещё не считаны с приставки"
		}
		writeJSON(w, resp)
	})
	mux.HandleFunc("/api/settings/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		res, err := runCommand(map[string]any{"op": "read_settings"})
		if err != nil {
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, res)
	})
	mux.HandleFunc("/api/settings/set", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Key   string  `json:"key"`
			Value float64 `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			log.Printf("settings/set: bad request: %v", err)
			writeJSON(w, map[string]any{"ok": false, "error": "bad request"})
			return
		}
		log.Printf("settings/set %s = %v: request", req.Key, req.Value)
		s, ok := must.FindSetting(req.Key)
		if !ok {
			writeJSON(w, map[string]any{"ok": false, "error": "нет такой настройки"})
			return
		}
		if s.Kind != "bit" { // bits need the current register; the agent checks them
			if _, err := s.Encode(req.Value, 0); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
		}
		res, err := runCommand(map[string]any{"op": "set", "key": req.Key, "value": req.Value})
		if err != nil {
			log.Printf("settings/set %s = %v: %v", req.Key, req.Value, err)
			writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		log.Printf("settings/set %s = %v: %v", req.Key, req.Value, res)
		writeJSON(w, res)
	})
}
