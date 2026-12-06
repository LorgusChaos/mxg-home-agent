package fileapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// Client talks to a Server. Base is "http://IP:PORT".
type Client struct {
	Base  string
	Token string
	HTTP  *http.Client // nil: a client without an overall timeout (callers pass contexts)
}

// ErrOffset means the remote file is shorter than the requested offset (rewritten or replaced): start over.
var ErrOffset = errors.New("remote file is shorter than the local copy")

func (c *Client) hc() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) get(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	u := c.Base + path
	if q != nil {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(TokenHeader, c.Token)
	// Go's transport asks for gzip and unpacks it transparently when we do not set Accept-Encoding ourselves
	return c.hc().Do(req)
}

func decode(resp *http.Response, v any) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("неверный токен (http_token в config.json приставки)")
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("http %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// Status returns /v1/status.
func (c *Client) Status(ctx context.Context) (map[string]any, error) {
	resp, err := c.get(ctx, "/v1/status", nil)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	return m, decode(resp, &m)
}

// Files lists the remote files.
func (c *Client) Files(ctx context.Context) ([]FileInfo, error) {
	resp, err := c.get(ctx, "/v1/files", nil)
	if err != nil {
		return nil, err
	}
	var l []FileInfo
	return l, decode(resp, &l)
}

// Read returns bytes [off, off+n) of a remote file (n < 0: to the end) and the remote size.
func (c *Client) Read(ctx context.Context, name string, off, n int64) ([]byte, int64, error) {
	q := url.Values{"name": {name}, "offset": {strconv.FormatInt(off, 10)}}
	if n >= 0 {
		q.Set("len", strconv.FormatInt(n, 10))
	}
	resp, err := c.get(ctx, "/v1/file", q)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	size, _ := strconv.ParseInt(resp.Header.Get("X-File-Size"), 10, 64)
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusRequestedRangeNotSatisfiable:
		return nil, size, ErrOffset
	case http.StatusUnauthorized:
		return nil, 0, fmt.Errorf("неверный токен")
	default:
		return nil, size, fmt.Errorf("http %d", resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	return b, size, err
}

// AppendTail appends to the local file what the remote has beyond the local size, whole lines only, and
// returns the number of bytes written. A remote file shorter than the local copy means it was replaced: the
// local copy is cut to zero and the next call fetches it from the start.
// Before appending, the last up to 4 KB of the local copy are compared with the remote bytes at the same place;
// a mismatch (local copy damaged or remote replaced) also restarts the file.
func (c *Client) AppendTail(ctx context.Context, name, local string) (int64, error) {
	var have int64
	if fi, err := os.Stat(local); err == nil {
		have = fi.Size()
	}
	if have > 0 {
		w := int64(4096)
		if w > have {
			w = have
		}
		remote, _, err := c.Read(ctx, name, have-w, w)
		if errors.Is(err, ErrOffset) {
			return 0, os.Truncate(local, 0)
		}
		if err != nil {
			return 0, err
		}
		mine := make([]byte, w)
		f, err := os.Open(local)
		if err != nil {
			return 0, err
		}
		_, rerr := f.ReadAt(mine, have-w)
		f.Close()
		if rerr != nil && rerr != io.EOF {
			return 0, rerr
		}
		if !bytes.Equal(mine, remote) {
			return 0, os.Truncate(local, 0)
		}
	}
	b, _, err := c.Read(ctx, name, have, -1)
	if errors.Is(err, ErrOffset) {
		return 0, os.Truncate(local, 0)
	}
	if err != nil && len(b) == 0 {
		return 0, err
	}
	i := bytes.LastIndexByte(b, '\n')
	if i < 0 {
		return 0, err
	}
	f, ferr := os.OpenFile(local, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if ferr != nil {
		return 0, ferr
	}
	defer f.Close()
	nw, werr := f.Write(b[:i+1])
	if werr != nil {
		return int64(nw), werr
	}
	return int64(nw), nil
}

// FetchWhole downloads a whole remote file into local via local.part + rename.
func (c *Client) FetchWhole(ctx context.Context, name, local string) error {
	b, _, err := c.Read(ctx, name, 0, -1)
	if err != nil {
		return err
	}
	tmp := local + ".part"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, local); err != nil {
		os.Remove(local)
		return os.Rename(tmp, local)
	}
	return nil
}

// Command submits a command and waits for the agent's result (polls every 2 s until ctx ends).
func (c *Client) Command(ctx context.Context, cmd map[string]any) (map[string]any, error) {
	b, _ := json.Marshal(cmd)
	var sub struct {
		ID string `json:"id"`
	}
	// The submit is retried on network errors. If a lost response hid a successful submit, the same id is sent
	// again; the commands are "read settings" and "set key = value", so running one twice changes nothing.
	var err error
	for try := 0; try < 4; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(3 * time.Second):
			}
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		req, rerr := http.NewRequestWithContext(sctx, "POST", c.Base+"/v1/cmd", bytes.NewReader(b))
		if rerr != nil {
			cancel()
			return nil, rerr
		}
		req.Header.Set(TokenHeader, c.Token)
		req.Header.Set("Content-Type", "application/json")
		var resp *http.Response
		resp, err = c.hc().Do(req)
		if err != nil {
			cancel()
			continue
		}
		err = decode(resp, &sub)
		cancel()
		if err != nil {
			return nil, err // the agent answered with an error: do not retry
		}
		break
	}
	if sub.ID == "" {
		return nil, fmt.Errorf("не удалось передать команду (связь): %v", err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("агент не ответил вовремя (команда могла выполниться позже — проверьте журнал событий)")
		case <-time.After(2 * time.Second):
		}
		pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		resp, err := c.get(pctx, "/v1/cmd/result", url.Values{"id": {sub.ID}})
		if err != nil {
			cancel()
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			cancel()
			continue
		}
		var r map[string]any
		err = decode(resp, &r)
		cancel()
		if err != nil {
			return nil, err
		}
		return r, nil
	}
}
