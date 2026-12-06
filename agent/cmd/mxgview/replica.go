package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// The agent keeps a copy of its files on a network disk (internal/replica). The viewer reads that copy first —
// it is on the LAN, not behind the box's weak Wi-Fi — and then asks the box only for the minutes the copy does
// not have yet. The viewer never writes to the copy: the agent is its only writer.
// mxg.ini: replica=\\router\share\folder (empty = not used).

var (
	repMu   sync.Mutex
	repPath string
	repMsg  string
)

func replicaPath() string {
	repMu.Lock()
	defer repMu.Unlock()
	return repPath
}

func setReplica(p string) {
	repMu.Lock()
	repPath = p
	repMu.Unlock()
}

func setReplicaMsg(m string) {
	repMu.Lock()
	repMsg = m
	repMu.Unlock()
}

func replicaMsg() string {
	repMu.Lock()
	defer repMu.Unlock()
	return repMsg
}

func readAtFile(path string, off, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b := make([]byte, n)
	got, err := f.ReadAt(b, off)
	if err == io.EOF && int64(got) == n {
		err = nil
	}
	return b[:got], err
}

// copyTail brings local up to src: same checks as over HTTP (the last 4 KB of the local copy must match src at
// the same place, otherwise the file starts over), whole lines only.
func copyTail(src, local string, srcSize int64) (int64, error) {
	var have int64
	if fi, err := os.Stat(local); err == nil {
		have = fi.Size()
	}
	if have > srcSize {
		have = 0
		if err := os.Truncate(local, 0); err != nil {
			return 0, err
		}
	}
	if have > 0 {
		w := int64(4096)
		if w > have {
			w = have
		}
		a, err := readAtFile(src, have-w, w)
		if err != nil {
			return 0, err
		}
		b, err := readAtFile(local, have-w, w)
		if err != nil {
			return 0, err
		}
		if !bytes.Equal(a, b) {
			have = 0
			if err := os.Truncate(local, 0); err != nil {
				return 0, err
			}
		}
	}
	if have >= srcSize {
		return 0, nil
	}
	data, err := readAtFile(src, have, srcSize-have)
	if err != nil && len(data) == 0 {
		return 0, err
	}
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return 0, nil
	}
	f, err := os.OpenFile(local, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := f.Write(data[:i+1])
	return int64(n), err
}

// syncReplica copies from the network copy whatever the local folder lacks. Returns files updated; an error
// means the copy is not reachable (or not an agent's copy).
func syncReplica() (int, error) {
	dir := replicaPath()
	if dir == "" {
		return 0, nil
	}
	if _, err := os.Stat(filepath.Join(dir, ".mxg-replica")); err != nil {
		return 0, fmt.Errorf("нет копии в %s (нет метки .mxg-replica или диск недоступен)", dir)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !remoteFile.MatchString(name) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		src, local := filepath.Join(dir, name), filepath.Join(*dataDir, name)
		if appendOnly.MatchString(name) {
			lfi, lerr := os.Stat(local)
			if lerr == nil && lfi.Size() >= fi.Size() {
				continue // the box's newer bytes may already be here; never cut them
			}
			w, err := copyTail(src, local, fi.Size())
			if err != nil {
				log.Printf("replica %s: %v", name, err)
				continue
			}
			if w > 0 {
				n++
			}
			continue
		}
		// settings.json: take the copy only when it is newer than ours
		if lfi, err := os.Stat(local); err == nil && !fi.ModTime().After(lfi.ModTime()) {
			continue
		}
		b, err := os.ReadFile(src)
		if err != nil {
			continue
		}
		if os.WriteFile(local+".part", b, 0644) == nil && os.Rename(local+".part", local) == nil {
			n++
		}
	}
	return n, nil
}
