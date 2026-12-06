// Package replica keeps a copy of the agent's data files on a network disk (the router's USB disk over SMB).
//
// The box is the source of truth; the copy is best effort and never blocks recording or the bot. Nothing about
// what was copied is remembered on the box: every pass looks at what the disk really holds, so reboots, broken
// links and a replaced disk need no special handling.
//
//   - Append-only CSVs (whole lines only) are copied by byte offset: the copy's size says how much is there, the
//     rest is appended in chunks. Before appending, the last up to 4 KB of the copy are compared with the box's
//     bytes at the same place; a mismatch (copy damaged or edited) restarts that file.
//   - A closed day (date before today) is verified once by SHA-256 of the whole copy and then recorded in
//     manifest.json; later passes only compare its size. A year of history costs one stat per file.
//   - settings.json and bms_settings.json are rewritten whole when they changed.
//   - Nothing is deleted from the copy, so days cleaned from the box later stay on the disk.
//   - The folder carries a marker file .mxg-replica with this box's id; the agent writes only into its own marked
//     folder (an empty folder gets marked, a foreign or unmarked non-empty one is refused).
//   - A byte budget per pass keeps a big catch-up (new disk, long outage) from hogging the box's slow Wi-Fi.
package replica

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"mxg/internal/fileapi"
)

// FS is the destination folder.
type FS interface {
	Size(name string) (int64, error) // fs.ErrNotExist when missing
	ReadAt(name string, off, n int64) ([]byte, error)
	Append(name string, data []byte) error // creates the file when missing
	WriteFile(name string, data []byte) error
	ReadFile(name string) ([]byte, error)
	Remove(name string) error
	List() ([]string, error)
}

const (
	Marker   = ".mxg-replica"
	Manifest = "manifest.json"
	window   = 4096
	chunk    = 256 << 10
)

type entry struct {
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
	Verified string `json:"verified"`
}

type manifest struct {
	ID      string           `json:"id"`
	Updated string           `json:"updated"`
	Files   map[string]entry `json:"files"`
}

// Result of one pass.
type Result struct {
	Copied   int64  // bytes written to the copy
	Behind   int64  // bytes still missing on the copy
	Verified int    // closed days verified in this pass
	Refused  string // set when the folder is not ours
}

// Replicator copies Src (the agent's directory) to an FS.
type Replicator struct {
	Src    string
	ID     string           // written into the marker
	Budget int64            // bytes per pass (copy + verification reads); 0 = 4 MB
	Now    func() time.Time // for tests
}

var dayRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)

func (r *Replicator) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// closed: a dated file of a day before today; the agent no longer writes to it.
func (r *Replicator) closed(name string) bool {
	d := dayRe.FindString(name)
	return d != "" && d < r.now().Format("2006-01-02")
}

// checkMarker makes sure the folder is ours.
func (r *Replicator) checkMarker(dst FS) error {
	b, err := dst.ReadFile(Marker)
	if err == nil {
		if id := strings.TrimSpace(string(b)); id != r.ID {
			return fmt.Errorf("папка помечена другой приставкой (%s)", id)
		}
		return nil
	}
	names, lerr := dst.List()
	if lerr != nil {
		return lerr
	}
	for _, n := range names {
		if fileapi.Files.MatchString(n) || n == Manifest {
			return fmt.Errorf("в папке уже есть данные без метки %s — не пишу туда", Marker)
		}
	}
	return dst.WriteFile(Marker, []byte(r.ID+"\n"))
}

func readManifest(dst FS) manifest {
	m := manifest{Files: map[string]entry{}}
	if b, err := dst.ReadFile(Manifest); err == nil {
		json.Unmarshal(b, &m)
	}
	if m.Files == nil {
		m.Files = map[string]entry{}
	}
	return m
}

// wholeLines returns the size of the local file up to and including its last newline.
func wholeLines(path string, size int64) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for end := size; end > 0; {
		start := end - 64<<10
		if start < 0 {
			start = 0
		}
		buf := make([]byte, end-start)
		if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
			return 0, err
		}
		if i := bytes.LastIndexByte(buf, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

func readLocal(path string, off, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	got, err := f.ReadAt(buf, off)
	if err == io.EOF && int64(got) == n {
		err = nil
	}
	return buf[:got], err
}

func hashLocal(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type job struct {
	fileapi.FileInfo
	need int64
}

// Pass brings the copy up to date as far as the budget allows.
func (r *Replicator) Pass(dst FS) (Result, error) {
	var res Result
	if err := r.checkMarker(dst); err != nil {
		res.Refused = err.Error()
		return res, err
	}
	budget := r.Budget
	if budget <= 0 {
		budget = 4 << 20
	}
	local, err := fileapi.List(r.Src)
	if err != nil {
		return res, err
	}
	man := readManifest(dst)
	man.ID = r.ID
	changed := false

	// work out what each file needs; small updates (today's tails) go first
	var jobs []job
	for _, f := range local {
		rs, err := dst.Size(f.Name)
		if errors.Is(err, fs.ErrNotExist) {
			rs = 0
		} else if err != nil {
			return res, err
		}
		e, ok := man.Files[f.Name]
		if r.closed(f.Name) && ok && e.Verified != "" && e.Size == f.Size && rs == f.Size {
			continue // verified closed day
		}
		need := f.Size - rs
		if need < 0 {
			need = f.Size
		}
		if need == 0 && !(r.closed(f.Name) && fileapi.AppendOnly.MatchString(f.Name)) && fileapi.AppendOnly.MatchString(f.Name) {
			continue
		}
		jobs = append(jobs, job{f, need})
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].need < jobs[j].need })

	for _, j := range jobs {
		path := filepath.Join(r.Src, j.Name)
		if !fileapi.AppendOnly.MatchString(j.Name) { // settings.json, bms_settings.json: rewritten whole
			h, err := hashLocal(path)
			if err != nil {
				continue
			}
			if e, ok := man.Files[j.Name]; ok && e.SHA256 == h {
				if rs, err := dst.Size(j.Name); err == nil && rs == j.Size {
					continue
				}
			}
			if budget < j.Size {
				res.Behind += j.Size
				continue
			}
			b, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if err := dst.WriteFile(j.Name, b); err != nil {
				return res, err
			}
			budget -= int64(len(b))
			res.Copied += int64(len(b))
			man.Files[j.Name] = entry{Size: int64(len(b)), SHA256: h}
			changed = true
			continue
		}
		if !fileapi.AppendOnly.MatchString(j.Name) {
			continue
		}
		upto, err := wholeLines(path, j.Size)
		if err != nil {
			continue
		}
		rs, err := dst.Size(j.Name)
		if errors.Is(err, fs.ErrNotExist) {
			rs = 0
		} else if err != nil {
			return res, err
		}
		if rs > upto { // the copy is longer than the box's file: not the same file
			if err := dst.Remove(j.Name); err != nil {
				return res, err
			}
			rs = 0
		}
		if rs > 0 {
			w := int64(window)
			if w > rs {
				w = rs
			}
			theirs, err := dst.ReadAt(j.Name, rs-w, w)
			if err != nil {
				return res, err
			}
			mine, err := readLocal(path, rs-w, w)
			if err != nil {
				continue
			}
			budget -= w
			if !bytes.Equal(theirs, mine) {
				if err := dst.Remove(j.Name); err != nil {
					return res, err
				}
				delete(man.Files, j.Name)
				changed = true
				rs = 0
			}
		}
		for rs < upto && budget > 0 {
			n := upto - rs
			if n > chunk {
				n = chunk
			}
			if n > budget {
				n = budget
			}
			b, err := readLocal(path, rs, n)
			if err != nil || len(b) == 0 {
				break
			}
			if err := dst.Append(j.Name, b); err != nil {
				return res, err
			}
			rs += int64(len(b))
			budget -= int64(len(b))
			res.Copied += int64(len(b))
		}
		res.Behind += upto - rs
		// a complete closed day: verify the whole copy once
		if r.closed(j.Name) && rs == j.Size && rs == upto && budget >= rs {
			theirs, err := dst.ReadAt(j.Name, 0, rs)
			if err != nil {
				return res, err
			}
			budget -= rs
			mine, err := hashLocal(path)
			if err != nil {
				continue
			}
			sum := sha256.Sum256(theirs)
			if hex.EncodeToString(sum[:]) == mine {
				man.Files[j.Name] = entry{Size: rs, SHA256: mine, Verified: r.now().Format("2006-01-02 15:04:05")}
				res.Verified++
			} else {
				dst.Remove(j.Name) // copied again on the next pass
				delete(man.Files, j.Name)
			}
			changed = true
		}
	}
	if changed {
		man.Updated = r.now().Format("2006-01-02 15:04:05")
		b, _ := json.MarshalIndent(man, "", " ")
		if err := dst.WriteFile(Manifest, b); err != nil {
			return res, err
		}
	}
	return res, nil
}

// DirFS is a local folder (tests, or a disk mounted on the same machine).
type DirFS string

func (d DirFS) p(n string) string { return filepath.Join(string(d), n) }

func (d DirFS) Size(n string) (int64, error) {
	fi, err := os.Stat(d.p(n))
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

func (d DirFS) ReadAt(n string, off, size int64) ([]byte, error) { return readLocal(d.p(n), off, size) }

func (d DirFS) Append(n string, b []byte) error {
	f, err := os.OpenFile(d.p(n), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (d DirFS) WriteFile(n string, b []byte) error {
	tmp := d.p(n + ".tmp")
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	os.Remove(d.p(n))
	return os.Rename(tmp, d.p(n))
}

func (d DirFS) ReadFile(n string) ([]byte, error) { return os.ReadFile(d.p(n)) }
func (d DirFS) Remove(n string) error            { return os.Remove(d.p(n)) }

func (d DirFS) List() ([]string, error) {
	ents, err := os.ReadDir(string(d))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, nil
}
