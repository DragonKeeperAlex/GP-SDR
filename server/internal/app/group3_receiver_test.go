package app

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func group3Device(id string) SDRDevice {
	return SDRDevice{ID: id, Name: id, Kind: "HackRF", Serial: ptr(id), Connected: true, Available: true, FrequencyMinimumHz: 1e6, FrequencyMaximumHz: 6e9}
}
func group3Runtime(t *testing.T) *Runtime {
	t.Helper()
	t.Setenv("GPSDR_SECURITY_DIR", t.TempDir())
	for _, k := range []string{"GPSDR_RR_USERNAME", "GPSDR_RR_PASSWORD", "GPSDR_RR_APP_KEY"} {
		t.Setenv(k, "dummy")
	}
	r, e := NewRuntime(t.TempDir(), "http://127.0.0.1:8073", true)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { r.ShutdownRecordings() })
	return r
}
func TestGroup3AtomicOwnershipAndGeneration(t *testing.T) {
	var book receiverOwnership
	device := group3Device("a447")
	start := make(chan struct{})
	releaseWinner := make(chan struct{})
	var winners atomic.Int32
	var attempts atomic.Int32
	var wg sync.WaitGroup
	owners := []string{"Tuner", "Band Monitor", "P25", "Mapper", "Analyzer", "Characterization", "FPV", "Auto calibration"}
	for _, owner := range owners {
		wg.Add(1)
		go func(owner string) {
			defer wg.Done()
			<-start
			release, err := book.acquire(owner, []SDRDevice{device})
			if err == nil {
				winners.Add(1)
			}
			attempts.Add(1)
			if err == nil {
				<-releaseWinner
				release()
			}
		}(owner)
	}
	close(start)
	deadline := time.Now().Add(time.Second)
	for attempts.Load() < int32(len(owners)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if winners.Load() != 1 || attempts.Load() != int32(len(owners)) {
		t.Fatalf("reservation contest had %d winners after %d attempts", winners.Load(), attempts.Load())
	}
	close(releaseWinner)
	wg.Wait()
	// Repeat with a retained barrier so later contenders cannot win after release.
	release, err := book.acquire("held", []SDRDevice{device})
	if err != nil {
		t.Fatal(err)
	}
	alias := device
	alias.ID = "other-transport"
	if _, err = book.acquire("alias", []SDRDevice{alias}); err == nil {
		t.Fatal("physical alias bypassed ownership")
	}
	other := group3Device("rtl")
	if _, err = book.acquire("batch", []SDRDevice{other, device}); err == nil {
		t.Fatal("conflicting batch acquired")
	}
	if book.owner(other) != "" {
		t.Fatal("batch leaked a partial reservation")
	}
	release()
	next, err := book.acquire("next", []SDRDevice{device})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if book.owner(device) != "next" {
		t.Fatal("stale release removed new owner")
	}
	next()
	if !book.idle() {
		t.Fatal("ownership leaked")
	}
}
func TestGroup3EveryRuntimeEntryRejectsBusyReceiver(t *testing.T) {
	r := group3Runtime(t)
	d := group3Device("a447")
	r.devices = []SDRDevice{d}
	profile, err := r.Profiles.Save(ScanProfile{SchemaVersion: 1, ID: "group3-bank", Name: "fixture", Channels: []ChannelDefinition{{ID: "ch", Name: "fixture", FrequencyHz: 145e6, BandwidthHz: 12500, Mode: "nfm", Enabled: true}}, DeviceAssignments: []DeviceAssignment{{ID: "assignment", Role: "channelBank"}}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := r.mapper.SaveJob(MapperJob{Name: "fixture", Config: MapperConfig{DeviceID: d.ID, StartHz: 144e6, EndHz: 146e6, StepHz: 1e6, DwellMilliseconds: 100, Mode: "discovery"}})
	if err != nil {
		t.Fatal(err)
	}
	release, err := r.reserveReceivers("fixture owner", []SDRDevice{d})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	checks := map[string]func() error{
		"Tuner":               func() error { return r.Tune(TunerRequest{DeviceID: d.ID, FrequencyHz: 145e6, Mode: "am"}) },
		"Band Monitor":        func() error { return r.StartOnDevice(profile.ID, d.ID, &BandReceiverSettings{SampleRateHz: 8e6}) },
		"Profile/P25 gateway": func() error { return r.Start(profile.ID) },
		"P25": func() error {
			return r.startProfile(ScanProfile{ID: "p25-fixture", DeviceAssignments: []DeviceAssignment{{ID: "control", Role: "control", DeviceID: ptr(d.ID)}}, P25Systems: []P25SystemConfig{{ID: "site", Name: "site", ControlChannelsHz: []float64{770e6}, Enabled: true}}}, nil)
		},
		"Mapper": func() error { _, e := r.StartMapperJob(job.ID); return e },
		"Analyzer": func() error {
			_, e := r.StartSpectrumAnalyzer(SpectrumAnalyzerRequest{DeviceIDs: []string{d.ID}, StartHz: 144e6, EndHz: 146e6})
			return e
		},
		"Characterization": func() error {
			_, e := r.StartCharacterization(CharacterizationRequest{DeviceIDs: []string{d.ID}})
			return e
		},
		"Auto calibration": func() error {
			_, e := r.AutoCalibrate(CalibrationRequest{DeviceID: d.ID, ReferenceHz: 145e6})
			return e
		},
		"FPV": func() error { _, e := r.StartFPV(FPVReceiverRequest{DeviceID: d.ID, FrequencyHz: 145e6}); return e },
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			if e := check(); e == nil || !strings.Contains(e.Error(), "reserved") {
				t.Fatalf("shared owner check bypassed: %v", e)
			}
		})
	}
	r.Refresh()
	if len(r.Devices()) != 1 || r.Devices()[0].ID != d.ID {
		t.Fatal("refresh probed/replaced inventory while reserved")
	}
}
func TestGroup3RuntimeStartRaceAndConfirmedStop(t *testing.T) {
	r := group3Runtime(t)
	d := SDRDevice{ID: "demo-fixture", Name: "fixture", Kind: "Simulator", Connected: true, Available: true}
	r.devices = []SDRDevice{d}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners atomic.Int32
	for _, startWork := range []func() error{func() error { return r.Tune(TunerRequest{DeviceID: d.ID, FrequencyHz: 145e6, Mode: "am"}) }, func() error {
		_, e := r.StartSpectrumAnalyzer(SpectrumAnalyzerRequest{DeviceIDs: []string{d.ID}, StartHz: 144e6, EndHz: 146e6})
		return e
	}} {
		wg.Add(1)
		go func(f func() error) {
			defer wg.Done()
			<-start
			if f() == nil {
				winners.Add(1)
			}
		}(startWork)
	}
	close(start)
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("%d competing workflows started", winners.Load())
	}
	r.Stop()
	r.StopSpectrumAnalyzer()
	if !r.receiverOwnership.idle() {
		t.Fatal("Stop returned before confirmed release")
	}
	if err := r.Tune(TunerRequest{DeviceID: d.ID, FrequencyHz: 145e6, Mode: "am"}); err != nil {
		t.Fatal("restart failed after confirmed release", err)
	}
	r.Stop()
}
func TestGroup3ExcludedReceiverCannotBeSelected(t *testing.T) {
	r := group3Runtime(t)
	bad := group3Device("hackrf-c5cb")
	r.devices = []SDRDevice{bad, group3Device("a447")}
	if r.Devices()[0].Available || r.Devices()[0].ExclusionReason == "" {
		t.Fatal("excluded receiver advertised usable")
	}
	if _, e := StartIQStream(bad, CaptureSpec{}); e == nil {
		t.Fatal("direct capture bypass")
	}
	if _, e := BuildCaptureCommand(bad, CaptureSpec{}); e == nil {
		t.Fatal("capture builder bypass")
	}
	if e := r.Tune(TunerRequest{DeviceID: bad.ID, FrequencyHz: 145e6, Mode: "am"}); e == nil {
		t.Fatal("explicit Tuner accepted exclusion")
	}
	plan := r.buildPlan(ScanProfile{DeviceAssignments: []DeviceAssignment{{ID: "automatic", Role: "automatic"}}})
	if plan[0].DeviceID == nil || *plan[0].DeviceID != "a447" {
		t.Fatal("automatic assignment chose damaged receiver", plan)
	}
	if _, e := BuildOP25Configuration(ScanProfile{P25Systems: []P25SystemConfig{{ID: "sys", Name: "sys", Enabled: true}}}, []SDRDevice{bad}, t.TempDir()); e == nil {
		t.Fatal("OP25 config accepted excluded receiver")
	}
}
func TestGroup3AuthoritativeBandWindow(t *testing.T) {
	channels := []ChannelDefinition{{ID: "center", FrequencyHz: 145e6, BandwidthHz: 12500, Mode: "nfm", Enabled: true}, {ID: "outside", FrequencyHz: 149e6, BandwidthHz: 12500, Mode: "nfm", Enabled: true}}
	for _, d := range []SDRDevice{{ID: "rtl", Kind: "RTL-SDR", SampleRateLimit: ptr(3_200_000.0)}, {ID: "hackrf", Kind: "HackRF"}, {ID: "pluto", Kind: "PlutoSDR", SampleRateLimit: ptr(10_000_000.0)}} {
		requested := 20_000_000
		if d.Kind == "HackRF" {
			requested = 8_000_000
		}
		w, selected, e := deriveBandWindow(channels, 145e6, requested, d)
		if e != nil {
			t.Fatal(e)
		}
		if len(selected) != 1 || w.SelectedChannels != 1 {
			t.Fatal("out-of-window memory included", w)
		}
		if d.Kind == "RTL-SDR" && w.AppliedRateHz != 3_200_000 || d.Kind == "HackRF" && w.AppliedRateHz != 8_000_000 {
			t.Fatal("rate expanded or limit bypassed", w)
		}
		p := ScanProfile{Channels: selected, Settings: SurveySettings{BandWindow: &w, SampleRateHz: w.AppliedRateHz}}
		spec, got, ok := widebandSpec(p, d)
		if !ok || len(got) != 1 || spec.SampleRateHz != w.AppliedRateHz || spec.CenterFrequencyHz != int64(w.CenterHz) || spec.GainDB != 0 {
			t.Fatal("selection/capture controls diverged", spec, w)
		}
	}
	if _, _, e := deriveBandWindow(channels, 200e6, 3_200_000, SDRDevice{Kind: "RTL-SDR"}); e == nil {
		t.Fatal("empty window accepted")
	}
	if _, _, e := deriveBandWindow(nil, 0, 0, SDRDevice{}); e == nil {
		t.Fatal("empty bank accepted")
	}
}
func TestGroup3SingleChannelContinuousSavedTransmission(t *testing.T) {
	const rate = 225000
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Close()
	data := syntheticIQ(rate, 1.25, func(n int) (float64, float64) {
		at := float64(n) / rate
		amp := .5 + .25*math.Sin(2*math.Pi*1000*at)
		return amp * math.Cos(2*math.Pi*2000*at), amp * math.Sin(2*math.Pi*2000*at)
	})
	for i := range data {
		data[i] = byte(int(data[i]) + 128)
	}
	go func() {
		c, e := listener.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		header := make([]byte, 12)
		copy(header, "RTL0")
		c.Write(header)
		io.ReadFull(c, make([]byte, 20))
		c.Write(data)
	}()
	d := SDRDevice{ID: "loopback-fixture", Name: "fixture", Kind: "RTL-TCP", Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Connected: true, Available: true, SampleRateLimit: ptr(float64(rate))}
	ch := ChannelDefinition{ID: "am", Name: "fixture", Mode: "am", FrequencyHz: 100002000, BandwidthHz: 12000, Enabled: true}
	w, chs, e := deriveBandWindow([]ChannelDefinition{ch}, 100e6, rate, d)
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	events, e := NewEventStore(filepath.Join(root, "Data"))
	if e != nil {
		t.Fatal(e)
	}
	r := &Runtime{Events: events, dataDirectory: root, devices: []SDRDevice{d}}
	p := ScanProfile{ID: "continuous-fixture", Channels: chs, DeviceAssignments: []DeviceAssignment{{ID: "a", Role: "channelBank", DeviceID: ptr(d.ID)}}, Settings: SurveySettings{BandWindow: &w, SampleRateHz: rate, GainDB: 20, RecordAudio: true, NoiseMarginDB: -100}}
	if e := r.startProfile(p, nil); e != nil {
		t.Fatal(e)
	}
	r.mu.RLock()
	done := r.receiverDone
	r.mu.RUnlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		r.Stop()
		t.Fatal("fixture receiver did not finish")
	}
	r.Stop()
	all := events.Recent(10)
	if len(all) != 1 || all[0].AudioPath == nil {
		t.Fatalf("continuous transmission split or lost: %+v", all)
	}
	pcm, audioRate, e := readPCM16WAV(*all[0].AudioPath)
	if e != nil || float64(len(pcm))/float64(audioRate) < 1.2 || all[0].DurationSeconds < 1.2 {
		t.Fatalf("full transmission truncated to survey dwell: %d samples / %d: %v", len(pcm), audioRate, e)
	}
}
func TestGroup3P25OverlappingSystemsKeepIdentityAndMixer(t *testing.T) {
	profile := ScanProfile{P25Systems: []P25SystemConfig{{ID: "site-a", Name: "System A site 1", NAC: "0x123", Enabled: true, Talkgroups: []TalkgroupDefinition{{ID: 100, Name: "A", Enabled: true}}}, {ID: "site-b", Name: "System B site 2", NAC: "0x124", Enabled: true, Talkgroups: []TalkgroupDefinition{{ID: 100, Name: "B", Enabled: true}}}}}
	root := t.TempDir()
	events, e := NewEventStore(filepath.Join(root, "Data"))
	if e != nil {
		t.Fatal(e)
	}
	hub := NewAudioHub()
	frames, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	m := &OP25Manager{engine: "OP25", profile: &profile, audioHub: hub, audioSystems: map[int]P25SystemConfig{0: profile.P25Systems[0], 1: profile.P25Systems[1]}, audioSession: "transport", taggedTalkgroupAudio: true}
	r := &Runtime{dataDirectory: root, Events: events, active: &profile, op25: m, mixer: p25ProfileMixer(profile)}
	profile.Settings.P25ArchiveCalls = true
	recorder := newP25PCMRecorder(r, profile, make(chan struct{}))
	recorder.requireNative = true
	calls := []P25ActiveCall{}
	for i, system := range profile.P25Systems {
		calls = append(calls, P25ActiveCall{StreamIndex: i, TDMASlot: ptr(i), Following: true, StartedAt: pcmFixtureTime(), LastHeardAt: pcmFixtureTime(), DeviceSerial: fmt.Sprint("receiver", i), Identity: p25ConfiguredIdentity(system), Grant: p25GrantState{System: system.Name, GroupID: 100, SourceID: 200, FrequencyHz: 770e6}})
	}
	for i := range calls {
		calls[i].Identity.WACN = ptr(uint32(0xabcde))
		calls[i].Identity.SystemID = ptr(uint32(0x123))
		calls[i].Identity.RFSS = ptr(1)
		calls[i].Identity.Site = ptr(i + 1)
	}
	recorder.setCalls(calls)
	ids := []string{}
	for i, call := range calls {
		packet, _ := hex.DecodeString(nativeAudioFixture)
		binary.LittleEndian.PutUint16(packet[28:30], call.Identity.NAC)
		packet[30] = byte(i)
		frame, e := decodeP25NativeAudio(packet, i, fmt.Sprint("native", i))
		if e != nil {
			t.Fatal(e)
		}
		frame.ReceivedAt = pcmFixtureTime()
		frame.TransportSession = "transport"
		m.publishOP25Audio("transport", frame, true, false)
		select {
		case frame = <-frames:
		case <-time.After(time.Second):
			t.Fatal("native publisher lost matching system packet")
		}
		ids = append(ids, r.liveAudioIdentifier(frame))
		recorder.accept(frame)
	}
	if ids[0] == ids[1] || !strings.HasPrefix(ids[0], p25ScopedMixerID(profile, "site-a", 100)+":") {
		t.Fatal("browser identity collided", ids)
	}
	recorder.finishAll()
	all := events.Recent(10)
	if len(all) != 2 {
		t.Fatal("overlapping recordings merged", all)
	}
	paths := map[string]bool{}
	keys := map[string]bool{}
	for _, event := range all {
		if event.P25Identity == nil || event.P25TDMASlot == nil || event.P25NativeCallID == "" || event.AudioPath == nil {
			t.Fatal("call/slot/site identity lost", event)
		}
		if event.P25Identity.Site == nil || event.P25Identity.RFSS == nil || event.P25Identity.WACN == nil || event.P25Identity.SystemID == nil || *event.P25Identity.WACN != 0xabcde || *event.P25Identity.SystemID != 0x123 {
			t.Fatal("observed network/site facts lost from saved event", event.P25Identity)
		}
		keys[event.P25Identity.ProfileSystemID] = true
		paths[*event.AudioPath] = true
	}
	if len(keys) != 2 || len(paths) != 2 {
		t.Fatal("cross-system archive collision")
	}
	r.syncP25Mixer(profile, nil, calls)
	a, b := p25ScopedMixerID(profile, "site-a", 100), p25ScopedMixerID(profile, "site-b", 100)
	if _, e = r.UpdateMixer(a, ptr(true), ptr(true), ptr(.2), ptr(-.5)); e != nil {
		t.Fatal(e)
	}
	for _, item := range r.Mixer() {
		if item.ID == b && (item.Muted || item.Solo || item.Volume != .8 || item.Pan != 0) {
			t.Fatal("mixer controls crossed systems", item)
		}
	}
	// Same TG/source/slot at the wrong NAC/site cannot reuse the preceding call.
	bad := pcmPacket(0, 2, 1)
	bad.Native = &P25NativeAudio{CallID: "wrong", GroupID: 100, SourceID: 200, Slot: 0, Algorithm: 0x80, Valid: true, CryptoKnown: true, NAC: 0x124, Identity: calls[1].Identity}
	recorder.accept(bad)
	if len(recorder.recordings) != 0 {
		t.Fatal("wrong-system native audio accepted")
	}
}

func TestGroup3UnsupportedP25RoutingRejected(t *testing.T) {
	profile := ScanProfile{P25Systems: []P25SystemConfig{{ID: "a", Name: "A", Enabled: true}, {ID: "b", Name: "B", Enabled: true}}}
	for _, tc := range []struct {
		engine, tagged string
		supported      bool
	}{{"op25", "1", true}, {"auto", "1", true}, {"op25", "0", false}, {"sdrtrunk", "1", false}} {
		t.Run(tc.engine+tc.tagged, func(t *testing.T) {
			t.Setenv("GPSDR_P25_ENGINE", tc.engine)
			t.Setenv("GPSDR_P25_TAGGED_AUDIO", tc.tagged)
			if err := validateP25Routing(profile); (err == nil) != tc.supported {
				t.Fatalf("routing support mismatch: %v", err)
			}
		})
	}
}

func TestGroup3ExplicitZeroGainsReachCaptureDriver(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"gpsdr-soapy", "hackrf_transfer"} {
		if e := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0700); e != nil {
			t.Fatal(e)
		}
	}
	t.Setenv("PATH", dir)
	spec := CaptureSpec{CenterFrequencyHz: 145000000, SampleRateHz: 8000000, GainDB: 20, IndependentGains: true}
	cmd, e := BuildCaptureCommand(SDRDevice{Kind: "HackRF"}, spec)
	if e != nil || !strings.Contains(strings.Join(cmd.Arguments, " "), "-g 0 -l 0") {
		t.Fatal("zero HackRF gains replaced", cmd, e)
	}
	spec.GainDB = 0
	cmd, e = BuildCaptureCommand(SDRDevice{Kind: "PlutoSDR", Driver: "SoapySDR:plutosdr"}, spec)
	if e != nil || !strings.Contains(strings.Join(cmd.Arguments, " "), "--gain 0.0") {
		t.Fatal("zero manual Soapy gain omitted", cmd, e)
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	got := make(chan []byte, 1)
	go func() { buf := make([]byte, 20); io.ReadFull(b, buf); got <- buf }()
	if e := configureRTLTCPConnection(a, spec); e != nil {
		t.Fatal(e)
	}
	packet := <-got
	if packet[15] != 4 || binary.BigEndian.Uint32(packet[16:20]) != 0 {
		t.Fatal("zero RTL gain omitted", packet)
	}
}
