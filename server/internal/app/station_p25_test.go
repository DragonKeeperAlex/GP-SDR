package app

import (
	"context"
	"math"
	"os"
	"testing"
	"time"
)

func TestStationP25Output(t *testing.T) {
	header := "17:38:31 Sync: +P25p1 \x1b[36mNAC/CC: 293; \x1b[0m LDU1  "
	group := "\x1b[33m Group Voice Channel User - Group 1234 Source 5678"
	decoded := parseTextDecoderOutput("dsd-fme", header+"\r\n"+group)
	if len(decoded) != 1 || decoded[0].Protocol != "P25" || decoded[0].Talkgroup != 1234 || decoded[0].SourceID != 5678 || len(validDecoderMessages(decoded)) != 1 {
		t.Fatal(decoded)
	}
	for _, bad := range []string{"", header, group, header + "\nCRC fail\n" + group, header + "\n" + group + " ERR", header + "\nGroup Voice Channel User - Group 99999 Source 1", "P25 NAC: 293 DUID: invalid", "P25 Phase 1 TG: 123 SRC: 123 CRC failure"} {
		if got := parseTextDecoderOutput("dsd-fme", bad); len(got) != 0 {
			t.Fatal("accepted false P25 frame", got)
		}
	}
	for _, mode := range []string{"p25p1", "p25p2"} {
		cfg, err := validateMapperScanConfig(MapperConfig{Mode: "discovery", DeviceID: "rx", PreferredDecoder: mode, DwellMilliseconds: 2500, Ranges: []MapperPlanRange{{145e6, 145e6, 12500}}})
		if err != nil || cfg.PreferredDecoder != mode {
			t.Fatal(mode, err)
		}
	}
}

// Optional receiver-free integration test. Input is a generated Phase 1
// fixture with one dibit per byte and five group link control records.
func TestStationP25Replay(t *testing.T) {
	path := os.Getenv("GPSDR_TEST_P25_DIBITS")
	if path == "" {
		t.Skip("requires the offline OP25 fixture and DSD-FME")
	}
	symbols, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const rate = 2400000
	const offset = 300000
	iq := make([]byte, rate/5, rate/5+len(symbols)*1000)
	phase := 0.0
	for _, v := range symbols {
		step := 2 * math.Pi * (offset + float64([]int{600, 1800, -600, -1800}[v])) / rate
		for n := 0; n < rate/4800; n++ {
			phase = math.Mod(phase+step, 2*math.Pi)
			iq = append(iq, byte(int8(95*math.Cos(phase))), byte(int8(95*math.Sin(phase))))
		}
	}
	iq = append(iq, make([]byte, rate/5)...)
	result, err := DemodulateIQ(iq, ComplexSigned8, rate, offset, "discriminator")
	if err != nil {
		t.Fatal(err)
	}
	if !p25Sync(result.Audio, result.AudioRateHz) {
		t.Fatal("missed P25 sync")
	}
	defs := []ChannelDefinition{{ID: "test", FrequencyHz: 145e6, BandwidthHz: 12500}}
	levels := map[string]ChannelSpectrumLevel{"test": {SignalDB: -40, NoiseDB: -75}}
	hints := stationHints(iq[rate/5:], ComplexSigned8, CaptureSpec{SampleRateHz: rate, CenterFrequencyHz: 145e6 - offset}, defs, levels, 0)
	if hints[0] != "P25 Phase 1 sync candidate" {
		t.Fatal("missing fast candidate", hints)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	for i, pcm := range [][]int16{result.Audio, make([]int16, len(result.Audio))} {
		messages, err := runCandidateDecoder(ctx, "p25p1", pcm, result.AudioRateHz, "", 145e6, CaptureSpec{})
		if err != nil {
			t.Fatal(err)
		}
		good := validDecoderMessages(messages)
		t.Logf("input %d: %d valid records", i, len(good))
		if (i == 0 && len(good) != 5) || (i == 1 && len(good) != 0) {
			t.Fatal(good)
		}
		for _, msg := range good {
			if msg.Protocol != "P25" || msg.Talkgroup != 1234 || msg.SourceID != 5678 {
				t.Fatal(msg)
			}
		}
	}
}

func TestStationP25SyncGate(t *testing.T) {
	// The sync is a candidate, never a substitute for decoded link control.
	flat := make([]int16, 4800)
	for _, base := range []int{0, 2000} {
		for i := range flat {
			flat[i] = int16(base)
		}
		if p25Sync(flat, 48000) {
			t.Fatal("DC or silence treated as sync")
		}
	}
	for i := range flat {
		flat[i] = int16(13000 * math.Sin(2*math.Pi*float64(i)*1000/48000))
	}
	if p25Sync(flat, 48000) {
		t.Fatal("tone treated as sync")
	}
	for i, s := range "111113113311333313133333" {
		level := int16(11000)
		if s == '3' {
			level = -11000
		}
		for j := 0; j < 10; j++ {
			flat[400+10*i+j] = level
		}
	}
	if !p25Sync(flat, 48000) {
		t.Fatal("clean sync missed")
	}
}
