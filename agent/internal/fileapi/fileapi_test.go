package fileapi

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setup(t *testing.T) (dir string, c *Client) {
	dir = t.TempDir()
	srv := httptest.NewServer((&Server{Dir: dir, Token: "secret", Status: func() map[string]any {
		return map[string]any{"version": "test"}
	}}).Handler())
	t.Cleanup(srv.Close)
	return dir, &Client{Base: srv.URL, Token: "secret"}
}

func TestTokenRequired(t *testing.T) {
	_, c := setup(t)
	c.Token = "wrong"
	if _, err := c.Files(context.Background()); err == nil {
		t.Fatal("wrong token accepted")
	}
}

func TestFilesAndAppendTail(t *testing.T) {
	dir, c := setup(t)
	ctx := context.Background()
	remote := filepath.Join(dir, "bms-2026-11-29.csv")
	os.WriteFile(remote, []byte("time,soc\n10:00,50\n10:01,5"), 0644) // last line incomplete
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"http_token":"x"}`), 0600)

	l, err := c.Files(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(l) != 1 || l[0].Name != "bms-2026-11-29.csv" {
		t.Fatalf("files %+v (config.json must not be listed)", l)
	}
	local := filepath.Join(t.TempDir(), "bms.csv")
	if _, err := c.AppendTail(ctx, "bms-2026-11-29.csv", local); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(local); string(b) != "time,soc\n10:00,50\n" {
		t.Fatalf("first pass %q (whole lines only)", b)
	}
	// the agent finishes the line and appends more, with enough data for gzip
	more := "1\n" + strings.Repeat("10:02,49\n", 200)
	f, _ := os.OpenFile(remote, os.O_APPEND|os.O_WRONLY, 0644)
	f.WriteString(more)
	f.Close()
	if _, err := c.AppendTail(ctx, "bms-2026-11-29.csv", local); err != nil {
		t.Fatal(err)
	}
	want, _ := os.ReadFile(remote)
	if got, _ := os.ReadFile(local); string(got) != string(want) {
		t.Fatalf("after second pass local differs (%d vs %d bytes)", len(got), len(want))
	}
	// local copy damaged in its tail -> restarted, then fetched again whole
	damaged := append(append([]byte{}, want[:len(want)-5]...), []byte("XXXX\n")...) // copy: do not touch want
	os.WriteFile(local, damaged, 0644)
	c.AppendTail(ctx, "bms-2026-11-29.csv", local)
	c.AppendTail(ctx, "bms-2026-11-29.csv", local)
	if got, _ := os.ReadFile(local); string(got) != string(want) {
		t.Fatal("damaged local copy not repaired")
	}
	// remote replaced by a shorter file -> restart
	os.WriteFile(remote, []byte("time,soc\n"), 0644)
	c.AppendTail(ctx, "bms-2026-11-29.csv", local)
	c.AppendTail(ctx, "bms-2026-11-29.csv", local)
	if got, _ := os.ReadFile(local); string(got) != "time,soc\n" {
		t.Fatalf("replaced remote: %q", got)
	}
}

func TestNoPathEscape(t *testing.T) {
	_, c := setup(t)
	if _, _, err := c.Read(context.Background(), "../config.json", 0, -1); err == nil {
		t.Fatal("path outside the whitelist served")
	}
}

func TestCommand(t *testing.T) {
	dir, c := setup(t)
	go func() { // fake agent: answers the first command file
		for i := 0; i < 100; i++ {
			files, _ := filepath.Glob(filepath.Join(dir, "cmd", "*.json"))
			for _, f := range files {
				if strings.HasSuffix(f, ".result.json") {
					continue
				}
				b, _ := os.ReadFile(f)
				var cmd map[string]any
				json.Unmarshal(b, &cmd)
				os.Remove(f)
				id := cmd["id"].(string)
				os.WriteFile(filepath.Join(dir, "cmd", id+".result.json"), []byte(`{"ok":true,"id":"`+id+`"}`), 0644)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := c.Command(ctx, map[string]any{"id": "t1", "op": "read_settings"})
	if err != nil {
		t.Fatal(err)
	}
	if r["ok"] != true || r["id"] != "t1" {
		t.Fatalf("result %v", r)
	}
}
