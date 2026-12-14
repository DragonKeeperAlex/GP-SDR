package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestTransientDecoderIQIsNotRetained(t *testing.T) {
	path, cleanup, err := writeTransientDecoderIQ([]byte{0, 1, 2, 3}, ComplexSigned8)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Ext(path) != ".cs8" {
		t.Fatalf("unexpected transient extension %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, []byte{0, 1, 2, 3}) {
		t.Fatalf("transient IQ mismatch: %v %v", data, err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("transient IQ survived cleanup: %v", err)
	}
}

func TestDecoderNeedsIQ(t *testing.T) {
	for _, decoderID := range []string{"rtl-433", "dump1090", "dump978", "ais"} {
		if !decoderNeedsIQ(decoderID) {
			t.Fatalf("%s should require IQ", decoderID)
		}
	}
	for _, decoderID := range []string{"multimon-ng", "dsd-fme", "acarsdec"} {
		if decoderNeedsIQ(decoderID) {
			t.Fatalf("%s should not require IQ", decoderID)
		}
	}
}

func TestParseTextDecoderOutputRequiresARealProtocolLine(t *testing.T) {
	messages := parseTextDecoderOutput("multimon-ng", "startup banner\nPOCSAG1200: Address: 123456 Function: 3 Alpha: TEST\n")
	if len(messages) != 1 || messages[0].Protocol != "POCSAG1200" || messages[0].Confidence < .9 {
		t.Fatalf("unexpected decoded messages: %#v", messages)
	}
}

func TestParseDMRMetadata(t *testing.T) {
	messages := parseTextDecoderOutput("dsd-fme", "2026-08-24 DMR Voice Slot 2 CC: 7 TGT: 1949001 SRC: 50\n")
	if len(messages) != 1 {
		t.Fatalf("expected one DMR message, got %#v", messages)
	}
	message := messages[0]
	if message.Protocol != "DMR" || message.TimeSlot != 2 || message.ColorCode != 7 || message.Talkgroup != 1949001 || message.SourceID != 50 {
		t.Fatalf("unexpected DMR metadata: %#v", message)
	}
}

func TestDSDStatusBannerIsNotAReceivedFrame(t *testing.T) {
	messages := parseTextDecoderOutput("dsd-fme", "Decoding AUTO P25, YSF, DSTAR, X2-TDMA, and DMR\n")
	if len(messages) != 0 {
		t.Fatalf("status banner was accepted as RF evidence: %#v", messages)
	}
}

func TestDSDModeFlags(t *testing.T) {
	for mode, expected := range map[string]string{"dmr": "-fs", "p25": "-ft", "p25 phase 1": "-f1", "nxdn48": "-fi", "nxdn": "-fn", "d-star": "-fd", "ysf": "-fy", "m17": "-fz", "digital": "-fa"} {
		if actual := dsdModeFlag(mode); actual != expected {
			t.Fatalf("%s: expected %s, got %s", mode, expected, actual)
		}
	}
}

func TestReadPCM16WAV(t *testing.T) {
	path := filepath.Join(t.TempDir(), "voice.wav")
	original := []int16{100, -200, 300, -400}
	if err := WriteMonoWAV(path, original, 8_000); err != nil {
		t.Fatal(err)
	}
	decoded, rate, err := readPCM16WAV(path)
	if err != nil || rate != 8_000 || len(decoded) != len(original) {
		t.Fatalf("unexpected WAV result: rate=%d samples=%d err=%v", rate, len(decoded), err)
	}
	for i, sample := range original {
		if decoded[i] != sample {
			t.Fatalf("sample %d: got %d, want %d", i, decoded[i], sample)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := decodePCM16WAV(data[:len(data)-1]); err == nil {
		t.Fatal("truncated PCM WAV accepted")
	}
}

func TestInstalledOptionalDecoderBridgesSmoke(t *testing.T) {
	if os.Getenv("GPSDR_DECODER_SMOKE") != "1" {
		t.Skip("set GPSDR_DECODER_SMOKE=1 to exercise installed external decoders")
	}
	directory := t.TempDir()
	iqPath := filepath.Join(directory, "silence.cs8")
	if err := os.WriteFile(iqPath, make([]byte, 200_000), 0o600); err != nil {
		t.Fatal(err)
	}
	audio := make([]int16, 24_000)
	for _, decoderID := range []string{"dmr", "rtl-433", "dump1090", "multimon-ng", "acarsdec", "ais"} {
		messages, err := runCandidateDecoder(context.Background(), decoderID, audio, 48_000, iqPath, 1090e6,
			CaptureSpec{CenterFrequencyHz: 1090125000, SampleRateHz: 1_000_000})
		if err != nil && (strings.Contains(strings.ToLower(err.Error()), "not installed") || strings.Contains(strings.ToLower(err.Error()), "not implemented")) {
			t.Fatalf("%s bridge unavailable: %v", decoderID, err)
		}
		if decoderID == "dmr" && len(messages) != 0 {
			t.Fatalf("DSD-FME treated silence/status output as received frames: %#v", messages)
		}
	}
}

func TestParseRTL433JSONOutput(t *testing.T) {
	messages := parseRTL433Output([]byte("noise\n{\"model\":\"Acurite-Tower\",\"id\":42,\"temperature_C\":21.2}\n"))
	if len(messages) != 1 || messages[0].Protocol != "ISM sensor" || messages[0].Summary != "Acurite-Tower · ID 42" {
		t.Fatalf("unexpected rtl_433 result: %#v", messages)
	}
}

func TestParseRTL433IgnoresNullIdentityFields(t *testing.T) {
	messages := parseRTL433Output([]byte(`{"model":null,"id":null,"temperature_C":21.2}` + "\n"))
	if len(messages) != 1 || messages[0].Summary != "Decoded ISM sensor frame" {
		t.Fatalf("null identity fields leaked into sensor summary: %#v", messages)
	}
}

func TestResamplePCMProducesExpectedDuration(t *testing.T) {
	input := make([]int16, 16_000)
	if output := resamplePCM(input, 16_000, 48_000); len(output) != 48_000 {
		t.Fatalf("expected one second at 48 kHz, got %d samples", len(output))
	}
}

func TestParseDump1090Frames(t *testing.T) {
	messages := parseDump1090Output([]byte("banner\n*8D40621D58C382D690C8AC2863A7;\n"))
	if len(messages) != 1 || messages[0].Protocol != "ADS-B / Mode S" || messages[0].Summary != "Mode S frame · ICAO 40621D" {
		t.Fatalf("unexpected dump1090 messages: %#v", messages)
	}
}

func TestParseDump978Frames(t *testing.T) {
	messages := parseDump978Output([]byte("uat startup\n-00123456789abcdef0000000000000000000;rs=2;\n"))
	if len(messages) != 1 || messages[0].Protocol != "UAT / ADS-B" {
		t.Fatalf("unexpected UAT messages: %#v", messages)
	}
}

func TestParseDirewolfFrames(t *testing.T) {
	messages := parseDirewolfOutput([]byte("Dire Wolf version 1.7\nN0CALL>APRS,WIDE1-1:!3745.12N/12225.45W-Test\n"))
	if len(messages) != 1 || messages[0].Protocol != "APRS / AX.25" || len(messages[0].Callsigns) == 0 {
		t.Fatalf("unexpected Dire Wolf messages: %#v", messages)
	}
}

func TestDirewolfUsesPrivateReceiveConfiguration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("decoder stub uses a POSIX shell")
	}
	helpers := t.TempDir()
	receivedConfig := filepath.Join(helpers, "invoked.conf")
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relativeHelpers, err := filepath.Rel(workingDirectory, helpers)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GPSDR_HELPERS", relativeHelpers)
	t.Setenv("GPSDR_TEST_DIREWOLF_CONFIG", receivedConfig)
	script := `#!/bin/sh
set -eu
test "$1" = -c
test "$2" != direwolf.conf
/bin/pwd > "$GPSDR_TEST_DIREWOLF_CONFIG"
/bin/cat "$2" >> "$GPSDR_TEST_DIREWOLF_CONFIG"
shift 2
test "$*" = "-q h -q d -r 48000 -n 1 -t 0 -"
test "$(/usr/bin/wc -c | /usr/bin/tr -d ' ')" = 8
printf 'N0CALL>APRS,WIDE1-1:!3745.12N/12225.45W-Test\n'
`
	if err := os.WriteFile(filepath.Join(helpers, "direwolf"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	messages, err := runCandidateDecoder(context.Background(), "direwolf", []int16{1, 2, 3, 4}, 48_000, "", 144.390e6, CaptureSpec{})
	if err != nil || len(messages) != 1 || messages[0].DecoderID != "direwolf" {
		t.Fatalf("receive-only decoder failed: %+v, %v", messages, err)
	}
	data, err := os.ReadFile(receivedConfig)
	if err != nil {
		t.Fatal(err)
	}
	directory, config, _ := strings.Cut(string(data), "\n")
	if config != "ADEVICE stdin null\nAGWPORT 0\nKISSPORT 0\nDNSSD 0\n" {
		t.Fatalf("unexpected Dire Wolf configuration: %q", config)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("private decoder directory survived completion: %v", err)
	}
}

func TestHeadlessSSTVDiscoveryAndExecutionAgree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell and symlink")
	}
	helpers := t.TempDir()
	t.Setenv("GPSDR_HELPERS", helpers)
	marker := filepath.Join(helpers, "launched")
	t.Setenv("GPSDR_TEST_QSSTV_MARKER", marker)
	desktop := filepath.Join(helpers, "qsstv.exe")
	if err := os.WriteFile(desktop, []byte("#!/bin/sh\nprintf launched > \"$GPSDR_TEST_QSSTV_MARKER\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(helpers, "open-sstv-decode")
	headless := filepath.Join(helpers, "sstv-decode")
	for _, path := range []string{alias, headless} {
		if err := os.Symlink(desktop, path); err != nil {
			t.Fatal(err)
		}
	}
	sstvDescriptor := func() DecoderDescriptor {
		for _, decoder := range DiscoverDecoders() {
			if decoder.ID == "sstv" {
				return decoder
			}
		}
		t.Fatal("SSTV descriptor is missing")
		return DecoderDescriptor{}
	}

	decoder := sstvDescriptor()
	if !decoder.Installed || decoder.Supported || decoder.State != "unsupported" {
		t.Fatalf("incorrect desktop SSTV status: %+v", decoder)
	}
	for _, recipe := range setupRecipes() {
		if recipe.component.ID == "sstv" && recipeReady(recipe) {
			t.Fatal("setup marked desktop SSTV ready")
		}
	}
	if _, err := runCandidateDecoder(context.Background(), "sstv", []int16{1, 2}, 48000, "", 0, CaptureSpec{}); !errors.Is(err, errHeadlessQSSTV) {
		t.Fatalf("headless adapter did not reject QSSTV: %v", err)
	}
	if _, err := runImageAudioDecoder(context.Background(), alias, "sstv", []int16{1, 2}, 48000, "-o"); !errors.Is(err, errHeadlessQSSTV) {
		t.Fatalf("image runner did not reject QSSTV alias: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("desktop program was invoked or marker check failed: %v", err)
	}

	if err := os.Remove(headless); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(headless, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	decoder = sstvDescriptor()
	if !decoder.Installed || !decoder.Supported || decoder.State != "ready" || decoder.Executable == nil || *decoder.Executable != headless {
		t.Fatalf("incorrect headless SSTV status: %+v", decoder)
	}
}

func TestDump1090FiniteNoFrameExitIsNotDecoderFailure(t *testing.T) {
	output := []byte("dump1090-fa starting up\nWaiting for receive thread termination\nAbnormal exit.\n")
	if !dump1090ReachedEOF(output) {
		t.Fatal("expected finite no-frame dump1090 output to be recognized")
	}
	if dump1090ReachedEOF([]byte("ERROR: unable to open input\nWaiting for receive thread termination\n")) {
		t.Fatal("input errors must remain visible")
	}
}

func TestParseACARSOutput(t *testing.T) {
	for _, fixture := range []struct {
		name string
		line string
	}{
		// Level header and field spacing from the upstream test.wav replay.
		{"native signed levels", "#1 (L:-21.8/-85.5 E:0)   N000ZZ ZZ0000 2 H1 0000 TEST"},
		{"explicit positive second level", "#12 (L: +9.8/+77 E:1)   N000ZZ ZZ0000 2 H1 0000 TEST"},
		{"legacy single level", "#2 (L: -5 E:0) .N000ZZ ZZ123 H1 TEST"},
		{"legacy unsigned second level", "#2 (L: -5.1/3.0 E:0) .N000ZZ ZZ123 H1 TEST"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			output := "Starting, decoding 1 channels\n" + fixture.line + "\nexiting ...\n"
			messages := parseACARSOutput([]byte(output))
			if len(messages) != 1 {
				t.Fatalf("expected one ACARS message, got %d", len(messages))
			}
			message := messages[0]
			if message.DecoderID != "acarsdec" || message.Protocol != "ACARS" ||
				message.Summary != fixture.line || message.RawText != fixture.line {
				t.Fatal("ACARS message identity or text changed")
			}
		})
	}
}

func TestParseACARSOutputRejectsDiagnosticsAndMalformedLines(t *testing.T) {
	output := strings.Join([]string{
		// Actual decoder diagnostics from silent and unreadable input.
		"Starting, decoding 1 channels",
		"exiting ...",
		"ERROR: SNDFILE: could not open 'missing.wav'",
		"acarsdec: Unable to init input",
		"# Starting ACARS output",
		"#1 (L:-21.8/-85.5 E:0)",
		"#1 (L:-21.8/- E:0) TEST",
		"#1 (L:-21.8/--85.5 E:0) TEST",
		"#1 (L:-21.8/-85.5 E:-1) TEST",
		"#1 (L:-21.8/-85.5 E:0)TEST",
		"status: #1 (L:-21.8/-85.5 E:0) TEST",
	}, "\n")
	if messages := parseACARSOutput([]byte(output)); len(messages) != 0 {
		t.Fatalf("expected zero ACARS messages, got %d", len(messages))
	}
}

func TestParseAISOutput(t *testing.T) {
	ais := parseAISOutput([]byte("{\"mmsi\":367123456,\"shipname\":\"TEST VESSEL\",\"callsign\":\"WDF1234\"}\n"))
	if len(ais) != 1 || ais[0].Protocol != "AIS" || len(ais[0].Callsigns) != 1 {
		t.Fatalf("unexpected AIS result: %#v", ais)
	}
}

func TestParseAISAlternateFieldNames(t *testing.T) {
	ais := parseAISOutput([]byte(`{"MMSI":367123456,"VesselName":"TEST VESSEL","callSign":"WDF1234"}` + "\n"))
	if len(ais) != 1 || !strings.Contains(ais[0].Summary, "MMSI 367123456") || !strings.Contains(ais[0].Summary, "TEST VESSEL") || len(ais[0].Callsigns) != 1 {
		t.Fatalf("alternate AIS field names were not extracted: %#v", ais)
	}
}

func TestPrepareUC8DecoderIQCentersAndResamples(t *testing.T) {
	const sourceRate = 1_000_000
	const offset = -125_000.0
	samples := make([]byte, sourceRate/100*2)
	for index := 0; index < len(samples)/2; index++ {
		phase := 2 * math.Pi * offset * float64(index) / sourceRate
		samples[index*2] = byte(int8(math.Round(80 * math.Cos(phase))))
		samples[index*2+1] = byte(int8(math.Round(80 * math.Sin(phase))))
	}
	input := filepath.Join(t.TempDir(), "capture.cs8")
	if err := os.WriteFile(input, samples, 0o600); err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := prepareUC8DecoderIQ(input, 1090e6, CaptureSpec{CenterFrequencyHz: 1090125000, SampleRateHz: sourceRate}, 2_400_000)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	output, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(output) != (len(samples)/2)*2_400_000/sourceRate*2 {
		t.Fatalf("unexpected prepared length: %d", len(output))
	}
	qMagnitude := 0.0
	for index := 0; index < len(output)/2; index++ {
		qMagnitude += math.Abs(float64(output[index*2+1]) - 128)
	}
	if qMagnitude/float64(len(output)/2) > 4 {
		t.Fatalf("frequency shift did not center the carrier: mean Q %.2f", qMagnitude/float64(len(output)/2))
	}
}

func TestDecoderDiagnosticsDoNotBecomeFrames(t *testing.T) {
	for _, line := range []string{
		"multimon-ng 1.6.0 Enabled demodulators: POCSAG1200 FLEX AFSK1200",
		"FLEX: Sync Code not found, defaulting to 1600bps 2FSK",
		"POCSAG1200: Address: - Function: -",
		"AFSK1200: unrecognized packet",
	} {
		if messages := parseTextDecoderOutput("multimon-ng", line); len(messages) != 0 {
			t.Fatalf("diagnostics promoted to multimon payload: %+v", messages)
		}
	}
	for _, line := range []string{"DMR voice sync", "P25 NAC: 293", "TDMA (DMR and P2) Slot Voice Preference is Slot 2"} {
		if messages := parseTextDecoderOutput("dsd-fme", line); len(messages) != 0 {
			t.Fatalf("diagnostics promoted to DSD-FME payload: %+v", messages)
		}
	}
	if len(parseAISOutput([]byte(`{"device":"file","status":"ready"}`))) != 0 ||
		len(parseRTL433Output([]byte(`{"frames":0,"status":"idle"}`))) != 0 ||
		len(parseACARSOutput([]byte("# Starting ACARS output"))) != 0 ||
		len(parseDump1090Output([]byte("startup *8D40621D58C382D690C8AC2863A7;"))) != 0 ||
		len(parseDump978Output([]byte("+8D40621D58C382D690C8AC2863A7;"))) != 0 {
		t.Fatal("non-frame diagnostics promoted to decoder output")
	}
}

func TestDecoderCapabilityMatchesCommandContract(t *testing.T) {
	for _, decoder := range DiscoverDecoders() {
		if len(decoder.ModeFixtures) == 0 || decoder.AdapterStatus == "" || decoder.RFAcceptance == "" || decoder.AudioAcceptance == "" {
			t.Fatalf("capability lacks evidence scope: %+v", decoder)
		}
		if decoder.ID == "multimon-ng" && strings.Join(decoder.Standards, ",") != "POCSAG512,POCSAG1200,POCSAG2400,FLEX,AFSK1200" {
			t.Fatalf("catalog and multimon contract disagree: %+v", decoder)
		}
		if decoder.ID == "ais" && (decoder.ModeFixtures[0].Level != "Message import fixture" || decoder.ModeFixtures[1].Level != "Finite input only") {
			t.Fatalf("AIS import inflated IQ acceptance: %+v", decoder)
		}
		if decoder.State == "ready" && decoder.Executable != nil && decoder.ID == "dsd-fme" &&
			strings.TrimSuffix(filepath.Base(*decoder.Executable), ".exe") != "dsd-fme" {
			t.Fatalf("DSD-FME advertised an incompatible executable: %s", *decoder.Executable)
		}
	}
	r := &Runtime{decoders: []DecoderDescriptor{{ID: "multimon-ng", State: "ready"}}}
	for _, mode := range []string{"dtmf", "mdc1200"} {
		if r.decoderReady(mode) {
			t.Fatalf("unsupported multimon mode %s appears ready", mode)
		}
		if _, err := runCandidateDecoder(context.Background(), mode, nil, 0, "", 0, CaptureSpec{}); err == nil {
			t.Fatalf("unsupported multimon mode %s was allowed to run", mode)
		}
	}
	if mode, ok := decoderCandidate(145e6, "afsk1200"); !ok || mode.DecoderID != "afsk1200" {
		t.Fatalf("explicit multimon mode replaced by all modes: %+v", mode)
	}
}

func TestInstalledMultimonContractOffline(t *testing.T) {
	if os.Getenv("GPSDR_DECODER_SMOKE") != "1" {
		t.Skip("set GPSDR_DECODER_SMOKE=1 for file-only external decoder fixtures")
	}
	generator, err := findTool("gen-ng")
	if err != nil {
		t.Skip("installed multimon-ng fixture generator unavailable")
	}
	for _, fixture := range []struct {
		mode string
		args []string
	}{
		{"POCSAG512", []string{"-P", "GP-SDR FIXTURE", "-A", "1234567", "-B", "512"}},
		{"POCSAG1200", []string{"-P", "GP-SDR FIXTURE", "-A", "1234567", "-B", "1200"}},
		{"POCSAG2400", []string{"-P", "GP-SDR FIXTURE", "-A", "1234567", "-B", "2400"}},
		{"AFSK1200", []string{"-p", "GP-SDR PACKET"}},
		{"FLEX", []string{"-f", "GP-SDR FLEX"}},
	} {
		t.Run(fixture.mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "generated.raw")
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			args := append([]string{"-t", "raw"}, fixture.args...)
			cmd := exec.CommandContext(ctx, generator, append(args, path)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("fixture generation: %v %s", err, out)
			}
			raw, err := os.ReadFile(path)
			if err != nil || len(raw)%2 != 0 || len(raw) < 2 {
				t.Fatalf("invalid fixture PCM: %d bytes, %v", len(raw), err)
			}
			audio := make([]int16, len(raw)/2)
			if err := binary.Read(bytes.NewReader(raw), binary.LittleEndian, audio); err != nil {
				t.Fatal(err)
			}
			messages, err := runCandidateDecoder(ctx, fixture.mode, audio, 22050, "", 146e6, CaptureSpec{})
			if err != nil || len(messages) == 0 || messages[0].Protocol != fixture.mode {
				t.Fatalf("application did not decode %s: %+v %v", fixture.mode, messages, err)
			}
			expected := "GP-SDR"
			if fixture.mode == "AFSK1200" {
				expected = "fm AE4WA-0 to HB9JNX-0"
			}
			if !strings.Contains(messages[0].RawText, expected) {
				t.Fatalf("missing fixture payload: %+v", messages)
			}
		})
	}
}
