package replica

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"time"

	"github.com/hirochachacha/go-smb2"
)

// SMBConfig points at a folder on an SMB2/3 share, e.g. the router's USB disk: Server "192.168.0.1", Share "usb",
// Dir "mxg-data". Empty User means guest access.
type SMBConfig struct {
	Server   string `json:"server"`
	Share    string `json:"share"`
	Dir      string `json:"dir"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// SMB is a connected share folder. Close it after the pass; a broken link shows up as errors from the methods.
type SMB struct {
	conn  net.Conn
	sess  *smb2.Session
	share *smb2.Share
	dir   string
}

// DialSMB connects, logs in and makes sure the folder exists. ctx bounds the whole session.
func DialSMB(ctx context.Context, c SMBConfig) (*SMB, error) {
	addr := c.Server
	if !strings.Contains(addr, ":") {
		addr += ":445"
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	user := c.User
	if user == "" {
		user = "guest"
	}
	dialer := &smb2.Dialer{Initiator: &smb2.NTLMInitiator{User: user, Password: c.Password}}
	sess, err := dialer.DialContext(ctx, conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("вход на %s: %w", c.Server, err)
	}
	host := c.Server
	if h, _, err := net.SplitHostPort(c.Server); err == nil {
		host = h
	}
	sh, err := sess.Mount(`\\` + host + `\` + c.Share)
	if err != nil {
		sess.Logoff()
		conn.Close()
		return nil, fmt.Errorf("диск %s: %w", c.Share, err)
	}
	sh = sh.WithContext(ctx)
	dir := strings.Trim(strings.ReplaceAll(c.Dir, "/", `\`), `\`)
	if dir != "" {
		if err := sh.MkdirAll(dir, 0755); err != nil {
			sh.Umount()
			sess.Logoff()
			conn.Close()
			return nil, fmt.Errorf("папка %s: %w", c.Dir, err)
		}
	}
	return &SMB{conn: conn, sess: sess, share: sh, dir: dir}, nil
}

func (s *SMB) Close() {
	s.share.Umount()
	s.sess.Logoff()
	s.conn.Close()
}

func (s *SMB) p(n string) string {
	if s.dir == "" {
		return n
	}
	return s.dir + `\` + n
}

func notExist(err error) error {
	if err != nil && (errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err)) {
		return fs.ErrNotExist
	}
	return err
}

func (s *SMB) Size(n string) (int64, error) {
	fi, err := s.share.Stat(s.p(n))
	if err != nil {
		return 0, notExist(err)
	}
	return fi.Size(), nil
}

func (s *SMB) ReadAt(n string, off, size int64) ([]byte, error) {
	f, err := s.share.Open(s.p(n))
	if err != nil {
		return nil, notExist(err)
	}
	defer f.Close()
	buf := make([]byte, size)
	got, err := f.ReadAt(buf, off)
	if err == io.EOF && int64(got) == size {
		err = nil
	}
	return buf[:got], err
}

func (s *SMB) Append(n string, b []byte) error {
	f, err := s.share.OpenFile(s.p(n), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (s *SMB) WriteFile(n string, b []byte) error {
	tmp := s.p(n + ".tmp")
	if err := s.share.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	s.share.Remove(s.p(n)) // SMB rename does not replace an existing file
	return s.share.Rename(tmp, s.p(n))
}

func (s *SMB) ReadFile(n string) ([]byte, error) {
	b, err := s.share.ReadFile(s.p(n))
	return b, notExist(err)
}

func (s *SMB) Remove(n string) error { return s.share.Remove(s.p(n)) }

func (s *SMB) List() ([]string, error) {
	d := s.dir
	if d == "" {
		d = "."
	}
	ents, err := s.share.ReadDir(d)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out, nil
}
