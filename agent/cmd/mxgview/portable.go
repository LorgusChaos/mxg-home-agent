package main

// Portable mode and lifetime: everything the viewer needs sits next to the exe, so the folder can be copied anywhere
// (local disk, NAS, \\server\share) and started with a double click.
//
//	portable\
//	  MXG.exe     the viewer (this program, built with -H windowsgui: no console window)
//	  adb\        adb.exe + AdbWinApi.dll + AdbWinUsbApi.dll (from Android platform-tools)
//	  data\       created on first start: copies of the box's CSV files, mxgview.log
//	  mxg.ini     created on first start: box=IP:5555, port=8787
//
// Portable mode is on when adb\ or mxg.ini lies next to the exe; otherwise the old project layout is used
// (data\ and platform-tools\ two levels above agent\build\mxgview.exe, box address from -box / MXG_BOX).
//
// Lifetime: a second start only opens the page of the running copy. The page pings /api/ping every 30 s; with no
// ping for 5 minutes (page closed, or never opened) the program exits by itself. The page also has an «Выход» button.
// On exit the adb server is stopped if this program started it.

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mxg/internal/fileapi"
)

const idleExit = 5 * time.Minute

var (
	exeDir   string
	portable bool
	iniPath  string
	iniPort  = "8787" // port as written in mxg.ini; -port on the command line never changes the file
	adbPath  = "adb"

	boxMu  sync.Mutex
	boxVal string

	lastPing atomic.Int64 // unix seconds of the last page ping (or of the start)
	ownAdb   bool         // the adb server was not running before us: stop it on exit

	// HTTP data channel of the agent (0.5+): token and port live in mxg.ini; the token is taken from the box's
	// config.json over adb once, or typed in by hand
	apiMu      sync.Mutex
	apiTok     string
	apiPort    = 8788
	channelVal string // "HTTP" or "adb": what the last good sync used
)

func apiToken() string {
	apiMu.Lock()
	defer apiMu.Unlock()
	return apiTok
}

func setAPI(token string, port int) {
	apiMu.Lock()
	apiTok = strings.TrimSpace(token)
	if port > 0 {
		apiPort = port
	}
	apiMu.Unlock()
}

func apiPortNow() int {
	apiMu.Lock()
	defer apiMu.Unlock()
	return apiPort
}

func setChannel(c string) {
	apiMu.Lock()
	channelVal = c
	apiMu.Unlock()
}

func channel() string {
	apiMu.Lock()
	defer apiMu.Unlock()
	return channelVal
}

var apiHTTP = &http.Client{Transport: &http.Transport{
	DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	ResponseHeaderTimeout: 30 * time.Second,
	IdleConnTimeout:       60 * time.Second,
	MaxIdleConnsPerHost:   2,
}}

// apiClient is nil until the token is known. The host is the box address without the adb port.
func apiClient() *fileapi.Client {
	apiMu.Lock()
	tok, p := apiTok, apiPort
	apiMu.Unlock()
	host, _, err := net.SplitHostPort(boxAddr())
	if tok == "" || err != nil || host == "" {
		return nil
	}
	return &fileapi.Client{Base: fmt.Sprintf("http://%s:%d", host, p), Token: tok, HTTP: apiHTTP}
}

// boxAddr is the current box address (it can be changed from the page).
func boxAddr() string {
	boxMu.Lock()
	defer boxMu.Unlock()
	return boxVal
}

func setBox(b string) {
	boxMu.Lock()
	boxVal = b
	boxMu.Unlock()
}

// setupPaths decides portable vs project layout and fills dataDir, adbPath and the box address.
func setupPaths() {
	exe, _ := os.Executable()
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	exeDir = filepath.Dir(exe)
	iniPath = filepath.Join(exeDir, "mxg.ini")
	_, errA := os.Stat(filepath.Join(exeDir, "adb", "adb.exe"))
	_, errI := os.Stat(iniPath)
	portable = errA == nil || errI == nil

	ini := readINI(iniPath)
	if *dataDir == "" {
		if portable {
			*dataDir = filepath.Join(exeDir, "data")
		} else {
			*dataDir = filepath.Clean(filepath.Join(exeDir, "..", "..", "data"))
		}
	}
	for _, p := range []string{
		filepath.Join(exeDir, "adb", "adb.exe"),
		filepath.Join(exeDir, "..", "..", "platform-tools", "adb.exe"),
	} {
		if _, err := os.Stat(p); err == nil {
			adbPath = filepath.Clean(p)
			break
		}
	}
	b := *box // -box or MXG_BOX win
	if b == "" {
		b = ini["box"]
	}
	if b == "" && !portable { // old layout: box.txt in the project root
		if raw, err := os.ReadFile(filepath.Join(exeDir, "..", "..", "box.txt")); err == nil {
			b = strings.TrimSpace(string(raw))
		}
	}
	setBox(b)
	hp, _ := strconv.Atoi(ini["http_port"])
	setAPI(ini["token"], hp)
	setReplica(ini["replica"])
	if p, err := strconv.Atoi(ini["port"]); err == nil && p > 0 {
		iniPort = strconv.Itoa(p)
		if !portFlagSet() {
			*port = p
		}
	}
	if _, err := os.Stat(iniPath); err != nil && portable {
		saveINI() // first start: create mxg.ini, so the user sees where the settings live
	}
}

func portFlagSet() bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			set = true
		}
	})
	return set
}

func readINI(path string) map[string]string {
	m := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return m
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			m[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return m
}

func saveINI() error {
	s := "# MXG viewer settings (also editable on the page: Настройки → Адрес приставки)\r\n" +
		"# box  - adb address of the TV box, IP:5555\r\n" +
		"# port - local page port, http://127.0.0.1:PORT/\r\n" +
		"# token, http_port - the agent's HTTP data channel (http_token / http_port in /data/mxg/config.json);\r\n" +
		"#   taken from the box over adb automatically, empty = adb only. Keep this file private.\r\n" +
		"box=" + boxAddr() + "\r\n" +
		"port=" + iniPort + "\r\n" +
		"token=" + apiToken() + "\r\n" +
		"http_port=" + strconv.Itoa(apiPortNow()) + "\r\n" +
		"# replica - the agent's copy of the data on a network disk (\\\\router\\share\\folder), read first; empty = not used\r\n" +
		"replica=" + replicaPath() + "\r\n"
	tmp := iniPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(s), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, iniPath)
}

// normalizeBox accepts "192.168.1.10" or "192.168.1.10:5555".
func normalizeBox(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("адрес пустой")
	}
	if !strings.Contains(s, ":") {
		s += ":5555"
	}
	h, p, err := net.SplitHostPort(s)
	if err != nil || h == "" {
		return "", fmt.Errorf("не понял адрес, пример: 192.168.1.10 или 192.168.1.10:5555")
	}
	if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("неверный порт")
	}
	if strings.ContainsAny(h, " \t;&|\"'") {
		return "", fmt.Errorf("недопустимые символы в адресе")
	}
	return net.JoinHostPort(h, p), nil
}

// alreadyRunning: the port is taken by another copy of this viewer → open its page and say so.
func alreadyRunning(addr string) bool {
	c := http.Client{Timeout: 3 * time.Second}
	r, err := c.Get("http://" + addr + "/api/status")
	if err != nil {
		return false
	}
	defer r.Body.Close()
	var s map[string]any
	return r.StatusCode == 200 && json.NewDecoder(r.Body).Decode(&s) == nil && s["data"] != nil
}

// adbServerUp: something already listens on the adb server port.
func adbServerUp() bool {
	c, err := net.DialTimeout("tcp", "127.0.0.1:5037", time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func quit(reason string) {
	log.Printf("exit: %s", reason)
	if ownAdb {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, adbPath, "kill-server")
		hideWindow(cmd)
		cmd.Run()
		cancel()
	}
	os.Exit(0)
}

// idleWatch exits when the page has not pinged for idleExit.
func idleWatch() {
	for {
		time.Sleep(15 * time.Second)
		if *stay {
			continue
		}
		if time.Since(time.Unix(lastPing.Load(), 0)) > idleExit {
			quit("страница закрыта более 5 мин")
		}
	}
}

func registerLifetimeAPI(mux *http.ServeMux) {
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		lastPing.Store(time.Now().Unix())
		writeJSON(w, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
		go func() {
			time.Sleep(300 * time.Millisecond) // let the answer reach the page
			quit("кнопка «Выход»")
		}()
	})
	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var req struct {
				Box string `json:"box"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": "плохой запрос"})
				return
			}
			b, err := normalizeBox(req.Box)
			if err != nil {
				writeJSON(w, map[string]any{"ok": false, "error": err.Error()})
				return
			}
			setBox(b)
			if portable {
				if err := saveINI(); err != nil {
					writeJSON(w, map[string]any{"ok": false, "error": "не удалось сохранить mxg.ini: " + err.Error()})
					return
				}
			}
			log.Printf("box address set: %s", b)
			go syncOnce()
			writeJSON(w, map[string]any{"ok": true, "box": b, "saved": portable})
			return
		}
		writeJSON(w, map[string]any{"box": boxAddr(), "portable": portable, "data": *dataDir, "adb": adbPath,
			"ini": iniPath, "idle_exit_min": int(idleExit / time.Minute), "stay": *stay,
			"since_ping_s": int(time.Since(time.Unix(lastPing.Load(), 0)).Seconds()),
			"channel": channel(), "http_token_set": apiToken() != "", "http_port": apiPortNow()})
	})
}
