package jkbms

import "testing"

func TestWriteFrame(t *testing.T) {
	// UVP 3.5 V = 3500 = 0x0DAC on register 0x02 (example from esphome-jk-bms number/__init__.py)
	f := WriteFrame(0x02, 3500)
	want := []byte{0xAA, 0x55, 0x90, 0xEB, 0x02, 0x04, 0xAC, 0x0D, 0x00, 0x00}
	for i, b := range want {
		if f[i] != b {
			t.Fatalf("byte %d = %#x, want %#x (frame % x)", i, f[i], b, f)
		}
	}
	for i := 10; i < 19; i++ {
		if f[i] != 0 {
			t.Fatalf("padding byte %d = %#x", i, f[i])
		}
	}
	var sum byte
	for i := 0; i < 19; i++ {
		sum += f[i]
	}
	if f[19] != sum {
		t.Fatalf("checksum %#x, want %#x", f[19], sum)
	}
}

func TestRegistersMatchSettingsFrame(t *testing.T) {
	// a settings frame keeps register N at byte offset 2 + 4*N; check that the writable registers point at the
	// same fields DecodeSettings reads
	s, err := DecodeSettings(load(t, "frame_01.hex"))
	if err != nil {
		t.Fatal(err)
	}
	b := load(t, "frame_01.hex")
	for _, w := range WritableSettings {
		off := 2 + 4*int(w.Reg)
		raw := uint32(b[off]) | uint32(b[off+1])<<8 | uint32(b[off+2])<<16 | uint32(b[off+3])<<24
		if got := float64(raw) / w.Factor; got != w.Get(s) {
			t.Fatalf("%s: register %#x reads %v at offset %d, DecodeSettings says %v", w.Key, w.Reg, got, off, w.Get(s))
		}
	}
}

func TestCheck(t *testing.T) {
	cur := Settings{CellUVP: 2.65, CellOVP: 3.65, SOC100V: 3.5, SOC0V: 2.7}
	soc100, _ := FindWritable("soc100_v")
	soc0, _ := FindWritable("soc0_v")
	if err := soc100.Check(3.40, cur); err != nil {
		t.Fatal(err)
	}
	if soc100.Check(3.62, cur) == nil {
		t.Fatal("3.62 V accepted (above limit / too close to OVP)")
	}
	if soc0.Check(2.66, cur) == nil {
		t.Fatal("0 % calibration right at UVP accepted")
	}
	if soc0.Check(2.70, cur) != nil {
		t.Fatal("2.70 V rejected")
	}
	if soc100.Raw(3.40) != 3400 || !soc100.Same(Settings{SOC100V: 3.4}, 3.40) {
		t.Fatal("raw/same")
	}
}
