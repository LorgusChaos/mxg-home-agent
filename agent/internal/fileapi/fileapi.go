// Package fileapi is the HTTP data channel between the agent on the box and the viewer on a PC.
//
// Why not adb: adbd on the box serves one TCP connection at a time and keeps a dead one until a watchdog kills it,
// which also cuts every working session; transfers are uncompressed over a ~20 KB/s Wi-Fi link. HTTP here is
// stateless short requests, any number of clients, gzip, and resumable reads by byte offset.
//
// The agent's files are append-only CSVs (whole lines) plus settings.json, so a client keeps a local copy and asks
// only for the bytes after its local size. Commands to the inverter use the same files the agent already reads
// (cmd/<id>.json -> cmd/<id>.result.json), so the agent's whitelist and limits stay the single check.
//
// Every request needs the token (header X-Mxg-Token). The server listens on the LAN only (no port forwarding).
package fileapi

import (
	"compress/gzip"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Files is what the API serves from the agent's directory.
var Files = regexp.MustCompile(`^((data|bms|raw)-\d{4}-\d{2}-\d{2}(\.v\d+)?\.csv|events\.csv|settings\.json|bms_settings\.json|counter\.json)$`)

// AppendOnly are the files the agent only appends whole lines to.
var AppendOnly = regexp.MustCompile(`^((data|bms|raw)-\d{4}-\d{2}-\d{2}(\.v\d+)?\.csv|events\.csv)$`)

var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const TokenHeader = "X-Mxg-Token"

// FileInfo is one entry of /v1/files.
type FileInfo struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix seconds
}

// Server serves Dir. Status adds fields to /v1/status (version, last readings...).
type Server struct {
	Dir    string
	Token  string
	Status func() map[string]any
}

func (s *Server) authorized(r *http.Request) bool {
	t := r.Header.Get(TokenHeader)
	return s.Token != "" && len(t) == len(s.Token) && subtle.ConstantTimeCompare([]byte(t), []byte(s.Token)) == 1
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// Handler returns the API mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", s.status)
	mux.HandleFunc("/v1/files", s.files)
	mux.HandleFunc("/v1/file", s.file)
	mux.HandleFunc("/v1/cmd", s.cmd)
	mux.HandleFunc("/v1/cmd/result", s.result)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			time.Sleep(500 * time.Millisecond) // slows down guessing
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "token"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	m := map[string]any{"time": time.Now().Format("2006-01-02 15:04:05")}
	if s.Status != nil {
		for k, v := range s.Status() {
			m[k] = v
		}
	}
	writeJSON(w, http.StatusOK, m)
}

// List returns the served files of dir, sorted by name.
func List(dir string) ([]FileInfo, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := []FileInfo{}
	for _, e := range ents {
		if e.IsDir() || !Files.MatchString(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, FileInfo{Name: e.Name(), Size: fi.Size(), MTime: fi.ModTime().Unix()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (s *Server) files(w http.ResponseWriter, r *http.Request) {
	l, err := List(s.Dir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// file: GET /v1/file?name=N&offset=O[&len=L] -> bytes [O, O+L) (to the end without len). X-File-Size is the size
// when the file was opened; offset past the end -> 416 with X-File-Size, so the client starts the file over.
func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("name")
	if !Files.MatchString(name) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such file"})
		return
	}
	off, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	n := int64(-1)
	if v := q.Get("len"); v != "" {
		n, _ = strconv.ParseInt(v, 10, 64)
	}
	f, err := os.Open(filepath.Join(s.Dir, name))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such file"})
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	size := fi.Size()
	w.Header().Set("X-File-Size", strconv.FormatInt(size, 10))
	if off < 0 || off > size {
		writeJSON(w, http.StatusRequestedRangeNotSatisfiable, map[string]any{"error": "offset", "size": size})
		return
	}
	if n < 0 || off+n > size {
		n = size - off
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	src := io.LimitReader(f, n)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && n > 512 {
		w.Header().Set("Content-Encoding", "gzip")
		zw, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		io.Copy(zw, src)
		zw.Close()
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
	io.Copy(w, src)
}

// cmd: POST /v1/cmd with the command JSON (op, key, value, expires) -> {"id"}. Written as cmd/<id>.json via .tmp,
// exactly like the adb path, so the agent's poll loop picks it up.
func (s *Server) cmd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	var c map[string]any
	if err := json.Unmarshal(body, &c); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	id, _ := c["id"].(string)
	if !safeID.MatchString(id) {
		id = fmt.Sprintf("h%d", time.Now().UnixNano())
		c["id"] = id
	}
	dir := filepath.Join(s.Dir, "cmd")
	os.MkdirAll(dir, 0755)
	b, _ := json.Marshal(c)
	tmp := filepath.Join(dir, id+".tmp")
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := os.Rename(tmp, filepath.Join(dir, id+".json")); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

// result: GET /v1/cmd/result?id=ID -> the agent's result (and deletes it), or 404 while pending.
func (s *Server) result(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if !safeID.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id"})
		return
	}
	name := filepath.Join(s.Dir, "cmd", id+".result.json")
	b, err := os.ReadFile(name)
	if err != nil || !json.Valid(b) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "pending"})
		return
	}
	os.Remove(name)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(b)
}
