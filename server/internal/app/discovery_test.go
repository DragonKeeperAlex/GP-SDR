package app

import (
	"strings"
	"testing"
)

func TestUniquePhysicalDevicesPrefersNativeDiscovery(t *testing.T) {
	serial := "abc123"
	devices := []SDRDevice{
		{ID: "hackrf-abc123", Kind: "HackRF", Serial: &serial, Driver: "/opt/homebrew/bin/hackrf_info"},
		{ID: "soapy-hackrf-abc123", Kind: "HackRF", Serial: &serial, Driver: "SoapySDR:hackrf"},
	}
	unique := uniquePhysicalDevices(devices)
	if len(unique) != 1 || unique[0].ID != "hackrf-abc123" {
		t.Fatalf("expected native hardware entry, got %#v", unique)
	}
}

func TestUniquePhysicalDevicesMatchesNativeAndSoapyHackRFByOrdinal(t *testing.T) {
	invalid, zero := "��", "00000000000000000000000000000000"
	devices := []SDRDevice{
		{ID: "hackrf-0", Kind: "HackRF", Serial: &invalid, Driver: "/opt/homebrew/bin/hackrf_info", Connected: true},
		{ID: "soapy-hackrf-0", Kind: "HackRF", Serial: &zero, Driver: "SoapySDR:hackrf", Connected: true},
	}
	unique := uniquePhysicalDevices(devices)
	if len(unique) != 1 || unique[0].ID != "hackrf-0" {
		t.Fatalf("same HackRF was exposed twice: %#v", unique)
	}
}

func TestValidHackRFSerialRejectsTransientProbeGarbage(t *testing.T) {
	if got := validHackRFSerial("��"); got != "" {
		t.Fatalf("accepted invalid serial %q", got)
	}
	if got := validHackRFSerial("00000000000000000000000000000000"); got != "" {
		t.Fatalf("accepted placeholder serial %q", got)
	}
	const serial = "000000000000000024B862DC3140C5CB"
	if got := validHackRFSerial(serial); got != strings.ToLower(serial) {
		t.Fatalf("rejected valid serial %q", got)
	}
}

func TestPlutoSoapyDiscoveryPreservesURIAndSafeLimit(t *testing.T) {
	// The parser-facing invariants are tested without opening physical RF hardware.
	device := SDRDevice{Driver: "SoapySDR:plutosdr", DeviceArguments: "driver=plutosdr,uri=usb:2.14.5"}
	if got := soapyDeviceArguments(device); got != device.DeviceArguments {
		t.Fatalf("Pluto URI was not preserved: %q", got)
	}
	if limit := soapySampleRateLimit("plutosdr"); limit == nil || *limit != 20e6 {
		t.Fatalf("unexpected Pluto capture limit: %v", limit)
	}
	minimum, maximum := parseSoapyFrequencyRange("  Full freq range: [70, 6000] MHz\n    RF freq range: [70, 6000] MHz")
	if minimum != 70e6 || maximum != 6e9 {
		t.Fatalf("unexpected driver-reported Pluto range: %.0f..%.0f", minimum, maximum)
	}
}

func TestTezukaReplacesStandardPlutoAndKeepsNativeCS8(t *testing.T) {
	serial := "ARTAXZBXHAFTNQYI"
	standard := SDRDevice{ID: "soapy-plutosdr-" + serial, Kind: "PlutoSDR", Serial: &serial, Driver: "SoapySDR:plutosdr", Connected: true}
	tezuka := SDRDevice{ID: "soapy-tezuka-" + serial, Kind: "PlutoSDR", Serial: &serial, Driver: "SoapySDR:tezuka", Connected: true}
	unique := uniquePhysicalDevices([]SDRDevice{standard, tezuka})
	if len(unique) != 1 || unique[0].Driver != "SoapySDR:tezuka" {
		t.Fatalf("expected Tezuka receive path, got %#v", unique)
	}
	if got := kindForDriver("tezuka"); got != "PlutoSDR" {
		t.Fatalf("unexpected Tezuka device kind %q", got)
	}
	if got := plutoSoapyArguments(tezuka, "ip:192.168.4.1"); got != "driver=tezuka,uri=ip:192.168.4.1,tezuka_format=CS8" {
		t.Fatalf("lost native Tezuka stream format: %q", got)
	}
}

func TestParsePlutoFirmwareCapabilities(t *testing.T) {
	probe := `Channels: 1 Rx, 1 Tx
Full-duplex: YES
Supports AGC: YES
Sample rates: [0.260417, 61.44] MSps
Filter bandwidths: 0.2, 1, 2, 3, 4, 6, 7, 8, 9, 10 MHz`
	rx, tx := parseSoapyChannelCounts(probe)
	if rx != 1 || tx != 1 {
		t.Fatalf("unexpected channels %d/%d", rx, tx)
	}
	minimum, maximum := parseSoapySampleRateRange(probe)
	if minimum != 260417 || maximum != 61440000 {
		t.Fatalf("unexpected rates %.0f..%.0f", minimum, maximum)
	}
	if bandwidth := parseSoapyMaximumBandwidth(probe); bandwidth != 10e6 {
		t.Fatalf("unexpected bandwidth %.0f", bandwidth)
	}
}

func TestPlutoReportedRateCanExceedLegacyCeiling(t *testing.T) {
	_, maximum := parseSoapySampleRateRange("Sample rates: [0.260417, 61.44] MSps")
	if maximum != 61_440_000 {
		t.Fatalf("unexpected maximum %.0f", maximum)
	}
}

func TestParseHackRFInfoOutputKeepsSelfTestPerDevice(t *testing.T) {
	output := `hackrf_info version: 2026.01.3
Found HackRF
Index: 0
Serial number: 000000000000000024b862dc3140c5cb
Board ID Number: 4 (HackRF One)
Found HackRF
Index: 1
Serial number: 0000000000000000922c63dc217ea447
Board ID Number: 4 (HackRF One)
Self-test FAIL:
Mixer: RFFC5072, ID: 4544, Rev: 2, Locks: 111 (PASS)
`
	probes := parseHackRFInfoOutput(output)
	if len(probes) != 2 {
		t.Fatalf("expected two HackRF probes, got %#v", probes)
	}
	if probes[0].Serial == probes[1].Serial || probes[0].SelfTestFailed || !probes[1].SelfTestFailed {
		t.Fatalf("self-test result was not kept with the correct radio: %#v", probes)
	}
	device := hackRFDevice(probes[1], 1, "hackrf_info", 20e6)
	if device.ReceiveChannels != 1 || device.TransmitChannels != 1 || device.FullDuplex {
		t.Fatalf("HackRF native capabilities are incorrect: %+v", device)
	}
	if !device.Connected || !device.Available || device.HealthWarning != "" || !device.FirmwareSelfTestWarning {
		t.Fatalf("firmware diagnostic should be hidden from receive status but retained internally: %+v", device)
	}
}
