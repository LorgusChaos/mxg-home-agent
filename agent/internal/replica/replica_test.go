package replica

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixed(day string) func() time.Time {
	return func() time.Time { t, _ := time.Parse("2006-01-02 15:04", day+" 12:00"); return t }
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestPass(t *testing.T) {
	src, dstDir := t.TempDir(), t.TempDir()
	dst := DirFS(dstDir)
	old := "time,x\n" + strings.Repeat("a,1\n", 3000) // closed day, 12 KB
	write(t, filepath.Join(src, "bms-2026-11-28.csv"), old)
	write(t, filepath.Join(src, "bms-2026-11-29.csv"), "time,x\nb,1\nb,2") // today, last line incomplete
	write(t, filepath.Join(src, "settings.json"), `{"a":1}`)
	write(t, filepath.Join(src, "config.json"), `{"secret":1}`)
	r := &Replicator{Src: src, ID: "box1", Budget: 5000, Now: fixed("2026-11-29")}

	// budget 5000: today's tail and settings first, the old day only partly
	res, err := r.Pass(dst)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dstDir, "bms-2026-11-29.csv")); string(b) != "time,x\nb,1\n" {
		t.Fatalf("today: %q (whole lines only)", b)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "config.json")); err == nil {
		t.Fatal("config.json copied")
	}
	if res.Behind == 0 {
		t.Fatal("expected the old day to be behind after a small budget")
	}
	// more passes finish and verify the closed day
	r.Budget = 0
	for i := 0; i < 3; i++ {
		if res, err = r.Pass(dst); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dstDir, "bms-2026-11-28.csv")); string(b) != old {
		t.Fatal("closed day not copied exactly")
	}
	m := readManifest(dst)
	if m.Files["bms-2026-11-28.csv"].Verified == "" {
		t.Fatalf("closed day not verified: %+v", m.Files)
	}
	// the agent finishes the line and appends
	f, _ := os.OpenFile(filepath.Join(src, "bms-2026-11-29.csv"), os.O_APPEND|os.O_WRONLY, 0644)
	f.WriteString("\nb,3\n")
	f.Close()
	r.Pass(dst)
	if b, _ := os.ReadFile(filepath.Join(dstDir, "bms-2026-11-29.csv")); string(b) != "time,x\nb,1\nb,2\nb,3\n" {
		t.Fatalf("today after append: %q", b)
	}
	// damaged copy is restarted and copied again
	write(t, filepath.Join(dstDir, "bms-2026-11-29.csv"), "time,x\nXXX\n")
	r.Pass(dst)
	r.Pass(dst)
	if b, _ := os.ReadFile(filepath.Join(dstDir, "bms-2026-11-29.csv")); string(b) != "time,x\nb,1\nb,2\nb,3\n" {
		t.Fatalf("damaged copy not repaired: %q", b)
	}
	// days removed from the box stay on the copy
	os.Remove(filepath.Join(src, "bms-2026-11-28.csv"))
	r.Pass(dst)
	if _, err := os.Stat(filepath.Join(dstDir, "bms-2026-11-28.csv")); err != nil {
		t.Fatal("copy of a day deleted on the box was removed")
	}
}

func TestMarker(t *testing.T) {
	src, dstDir := t.TempDir(), t.TempDir()
	write(t, filepath.Join(src, "events.csv"), "a\n")
	// foreign data without a marker
	write(t, filepath.Join(dstDir, "events.csv"), "other\n")
	r := &Replicator{Src: src, ID: "box1"}
	if res, err := r.Pass(DirFS(dstDir)); err == nil || res.Refused == "" {
		t.Fatal("wrote into an unmarked folder with data")
	}
	// another box's marker
	d2 := t.TempDir()
	write(t, filepath.Join(d2, Marker), "box2\n")
	if _, err := r.Pass(DirFS(d2)); err == nil {
		t.Fatal("wrote into another box's folder")
	}
	// empty folder gets marked
	d3 := t.TempDir()
	if _, err := r.Pass(DirFS(d3)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(d3, Marker)); strings.TrimSpace(string(b)) != "box1" {
		t.Fatalf("marker %q", b)
	}
}
