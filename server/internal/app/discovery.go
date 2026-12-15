package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func DiscoverDevices(includeSimulator bool) []SDRDevice {
	if host := platformHost(); host != nil {
		devices, err := host.Devices()
		if err != nil {
			return []SDRDevice{}
		}
		for i := range devices {
			applyNominalFrequencyRange(&devices[i])
		}
		return devices
	}
	devices := make([]SDRDevice, 0)
	if includeSimulator {
		limit := 20e6
		devices = append(devices, SDRDevice{ID: "simulator-0", Name: "Demo Receiver A", Kind: "Simulator",
			Driver: "built-in", Connected: true, Available: true, SampleRateLimit: &limit,
			Note: ptr("Generates clearly marked sample activity for concurrent Mapper testing.")},
			SDRDevice{ID: "simulator-1", Name: "Demo Receiver B", Kind: "Simulator",
				Driver: "built-in", Connected: true, Available: true, SampleRateLimit: &limit,
				Note: ptr("Second simulated receiver for simultaneous Discovery and Identify testing.")})
	}
	devices = append(devices, discoverPhysicalDevices()...)
	devices = uniquePhysicalDevices(devices)
	applyUSBIdentities(devices)
	for index := range devices {
		applyNominalFrequencyRange(&devices[index])
	}
	return devices
}

var discoverPhysicalDevices = func() []SDRDevice {
	devices := discoverHackRF()
	devices = append(devices, discoverRTLSDR()...)
	soapy := discoverSoapy()
	devices = append(devices, soapy...)
	hasPluto := false
	for _, device := range soapy {
		hasPluto = hasPluto || device.Kind == "PlutoSDR"
	}
	if !hasPluto {
		limit := 20e6
		available := soapyFactoryAvailable("plutosdr")
		note := "Install libiio and the SoapyPlutoSDR module, connect the board's data USB or Ethernet interface, then refresh."
		if available {
			note = "PlutoSDR driver ready; no compatible board is currently detected."
		}
		devices = append(devices, SDRDevice{ID: "plutosdr-driver", Name: "PlutoSDR / AD936x", Kind: "PlutoSDR", Driver: "SoapySDR:plutosdr", Available: available, Connected: false, SampleRateLimit: &limit, Note: ptr(note)})
	}
	attachPlutoTransportChoices(devices)
	return devices
}

// applyNominalFrequencyRange reports the commonly supported tuning range for
// known receiver families. It is intentionally labelled nominal: RTL-SDR and
// SoapySDR limits can vary with the fitted tuner, firmware, and driver.
func applyNominalFrequencyRange(device *SDRDevice) {
	switch device.Kind {
	case "HackRF":
		device.SampleRateMinimumHz = max(device.SampleRateMinimumHz, minimumHackRFSampleRate)
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 1e6, 6e9
		device.FrequencyRangeNote = "Nominal HackRF One tuning range"
	case "RTL-SDR", "RTL-TCP":
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 24e6, 1.766e9
		device.FrequencyRangeNote = "Typical R820T/R860 range; tuner variants may differ"
	case "Airspy":
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 24e6, 1.8e9
		device.FrequencyRangeNote = "Nominal family range; verify the exact model"
	case "SDRplay":
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 1e3, 2e9
		device.FrequencyRangeNote = "Nominal family range; verify the exact model"
	case "LimeSDR":
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 100e3, 3.8e9
		device.FrequencyRangeNote = "Nominal family range; verify the exact model"
	case "bladeRF":
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 47e6, 6e9
		device.FrequencyRangeNote = "Nominal family range; verify the exact model"
	case "PlutoSDR":
		if device.FrequencyMinimumHz == 0 || device.FrequencyMaximumHz == 0 {
			device.FrequencyMinimumHz, device.FrequencyMaximumHz = 325e6, 3.8e9
			device.FrequencyRangeNote = "Stock nominal range; firmware variants may differ"
		}
	case "Simulator":
		device.FrequencyMinimumHz, device.FrequencyMaximumHz = 1e6, 6e9
		device.FrequencyRangeNote = "Simulated wideband test range"
	}
}

func uniquePhysicalDevices(devices []SDRDevice) []SDRDevice {
	nativeConnected := make(map[string]int)
	for _, device := range devices {
		if device.Connected && !strings.HasPrefix(device.Driver, "SoapySDR:") {
			nativeConnected[strings.ToLower(device.Kind)]++
		}
	}
	soapySeen := make(map[string]int)
	seen := make(map[string]int)
	unique := devices[:0]
	for _, device := range devices {
		kind := strings.ToLower(device.Kind)
		if strings.HasPrefix(device.Driver, "SoapySDR:") {
			ordinal := soapySeen[kind]
			soapySeen[kind]++
			if ordinal < nativeConnected[kind] {
				continue
			}
		}
		key := device.ID
		if device.Serial != nil && strings.TrimSpace(*device.Serial) != "" {
			key = strings.ToLower(device.Kind) + ":" + strings.ToLower(strings.TrimSpace(*device.Serial))
		}
		if previous, exists := seen[key]; exists {
			// The Tezuka driver moves complex 8-bit samples on the wire. Its
			// standard Pluto counterpart expands them only after transfer.
			if kind == "plutosdr" && device.Driver == "SoapySDR:tezuka" {
				unique[previous] = device
			}
		} else {
			seen[key] = len(unique)
			unique = append(unique, device)
		}
	}
	return unique
}

func discoverHackRF() []SDRDevice {
	tool, err := findTool("hackrf_info")
	limit := 20e6
	if err != nil {
		return []SDRDevice{{ID: "hackrf-driver", Name: "HackRF", Kind: "HackRF", Driver: "libhackrf", Available: false, SampleRateLimit: &limit, Note: ptr("Install HackRF host tools to enable this driver.")}}
	}
	output, _ := runTool(tool, nil, 4*time.Second)
	probes := parseHackRFInfoOutput(output)
	if len(probes) == 0 {
		return []SDRDevice{{ID: "hackrf-driver", Name: "HackRF", Kind: "HackRF", Driver: tool, Available: true, Connected: false, SampleRateLimit: &limit, HelperArchitecture: ptr(runtime.GOARCH), Note: ptr("Driver ready; no HackRF is currently detected.")}}
	}
	items := make([]SDRDevice, 0, len(probes))
	for index, probe := range probes {
		items = append(items, hackRFDevice(probe, index, tool, limit))
	}
	return items
}

// Firmware diagnostics are advisory: a warning does not establish that USB
// streaming or reception failed. Keep the radio selectable and report capture
// failures at the point of use instead of silently removing it from every UI.
func hackRFDevice(probe hackRFProbe, index int, tool string, limit float64) SDRDevice {
	serial := probe.Serial
	s := serial
	id := fmt.Sprintf("hackrf-%d", index)
	var serialPointer *string
	if serial != "" {
		id, serialPointer = "hackrf-"+serial, &s
	}
	device := SDRDevice{ID: id, Name: fmt.Sprintf("HackRF One %d", index+1), Kind: "HackRF", Serial: serialPointer, Driver: tool, Connected: true, Available: true, SampleRateLimit: &limit, ReceiveChannels: 1, TransmitChannels: 1, FullDuplex: false, HelperArchitecture: ptr(runtime.GOARCH)}
	// Some third-party HackRF/PortaPack firmware reports an advisory self-test
	// result even while sustained receive streaming is healthy. Do not turn that
	// firmware diagnostic into a permanent receiver warning. Retain the
	// diagnostic as passive hardware information.
	device.FirmwareSelfTestWarning = probe.SelfTestFailed
	return device
}

type hackRFProbe struct {
	Serial         string
	SelfTestFailed bool
}

// parseHackRFInfoOutput keeps the self-test result attached to the device that
// produced it. hackrf_info prints one "Found HackRF" block per radio; parsing
// the entire output as a flat list loses that association when two radios are
// attached. Invalid/placeholder serials are retained as index-based entries so
// the hardware page still reports every detected USB device.
func parseHackRFInfoOutput(output string) []hackRFProbe {
	blocks := strings.Split(output, "Found HackRF")
	probes := make([]hackRFProbe, 0, len(blocks)-1)
	for _, block := range blocks[1:] {
		serial := validHackRFSerial(firstValue("Serial number:", block))
		if serial == "" {
			serial = validHackRFSerial(firstValue("Serial No:", block))
		}
		failed := regexp.MustCompile(`(?im)^\s*Self-test\s+FAIL\s*:`).MatchString(block)
		probes = append(probes, hackRFProbe{Serial: serial, SelfTestFailed: failed})
	}
	return probes
}

func discoverRTLSDR() []SDRDevice {
	tool, err := findTool("rtl_test")
	limit := 3.2e6
	if err != nil {
		return []SDRDevice{{ID: "rtlsdr-driver", Name: "RTL-SDR", Kind: "RTL-SDR", Driver: "librtlsdr", Available: false, SampleRateLimit: &limit, Note: ptr("Install RTL-SDR host tools to enable this driver.")}}
	}
	// Enumeration must not run rtl_test's tuner benchmark or claim a device
	// merely to populate a menu. A successful USB inventory is authoritative,
	// including an empty result after a dongle disconnects.
	if output, inventoryErr := readUSBInventory(); inventoryErr == nil {
		return rtlDevicesFromUSBInventory(output, tool)
	}
	output, _ := runTool(tool, []string{"-t"}, 4*time.Second)
	re := regexp.MustCompile(`(?i)found\s+(\d+)\s+device`)
	count := 0
	if match := re.FindStringSubmatch(output); len(match) > 1 {
		count, _ = strconv.Atoi(match[1])
	}
	if count < 1 {
		return []SDRDevice{{ID: "rtlsdr-driver", Name: "RTL-SDR", Kind: "RTL-SDR", Driver: tool, Available: true, Connected: false, SampleRateLimit: &limit, HelperArchitecture: ptr(runtime.GOARCH), Note: ptr("Driver ready; no RTL-SDR is currently detected.")}}
	}
	items := make([]SDRDevice, 0, count)
	for i := 0; i < count; i++ {
		serial := rtlSDRSerial(i)
		var serialPointer *string
		if serial != "" {
			serialPointer = &serial
		}
		items = append(items, SDRDevice{ID: fmt.Sprintf("rtlsdr-%d", i), Name: fmt.Sprintf("RTL-SDR %d", i+1), Kind: "RTL-SDR", Driver: tool, Connected: true, Available: true, SampleRateLimit: &limit, ReceiveChannels: 1, HelperArchitecture: ptr(runtime.GOARCH)})
		items[len(items)-1].Serial = serialPointer
	}
	return items
}

func rtlSDRSerial(index int) string {
	tool, err := findTool("rtl_eeprom")
	if err != nil {
		return ""
	}
	output, _ := runTool(tool, []string{"-d", strconv.Itoa(index)}, 3*time.Second)
	values := valuesAfter("Serial number:", output)
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

func discoverSoapy() []SDRDevice {
	tool, err := findTool("SoapySDRUtil")
	if err != nil {
		return nil
	}
	// Tezuka network discovery may take several seconds while mDNS and libiio
	// settle, especially when the same board also advertises a USB URI.
	output, _ := runTool(tool, []string{"--find"}, 12*time.Second)
	return soapyDevices(output, func(args string) (string, error) {
		return runTool(tool, []string{"--probe=" + args}, 15*time.Second)
	})
}

// Direct probing is opt-in. Discovery broadcasts can miss an Ethernet
// receiver even when its configured address is reachable.
func soapyDevices(output string, probeDevice func(string) (string, error)) []SDRDevice {
	blocks := strings.Split(output, "Found device")[1:]
	pinned := preferredPlutoURI() != "" && os.Getenv("GPSDR_PLUTO_DRIVER") == "tezuka"
	if pinned {
		blocks = append([]string{"driver = tezuka"}, blocks...)
	}
	probed := make(map[string]bool)
	items := make([]SDRDevice, 0)
	for index, block := range blocks {
		driver := firstValue("driver =", block)
		if driver == "" {
			driver = "soapy"
		}
		label := firstValue("label =", block)
		if label == "" {
			label = "SoapySDR " + driver
		}
		serial := firstValue("serial =", block)
		uri := firstValue("uri =", block)
		minimumHz, maximumHz, capabilityNote := 0.0, 0.0, ""
		hardwareModel, firmwareVersion, transport := "", "", ""
		receiveChannels, transmitChannels := 0, 0
		fullDuplex, supportsAGC := false, false
		minimumRateHz, maximumRateHz, maximumBandwidthHz := 0.0, 0.0, 0.0
		if isPlutoSoapyDriver(driver) {
			// A Pluto connected over USB also exposes a USB-network interface.  A
			// pinned network URI lets a Pi keep its RF transport on Ethernet while
			// USB is used only for board power.  This is intentionally opt-in: a
			// malformed preference falls back to the driver-discovered URI.
			if preferred := preferredPlutoURI(); preferred != "" {
				uri = preferred
			}
			probeArgs := "driver=" + driver
			if uri != "" {
				probeArgs += ",uri=" + uri
			}
			// USB and mDNS can both advertise the same pinned Ethernet device.
			if uri != "" && probed[probeArgs] {
				continue
			}
			if pinned && index > 0 {
				continue
			}
			probe, probeErr := probeDevice(probeArgs)
			if pinned {
				serial = firstValue("hw_serial=", probe)
				rx, _ := parseSoapyChannelCounts(probe)
				if probeErr != nil || serial == "" || rx < 1 {
					continue
				}
			}
			if !strings.Contains(probe, "Device identification") {
				continue
			}
			if serial == "" {
				serial = firstValue("hw_serial=", probe)
			}
			probed[probeArgs] = true
			hardwareModel = firstValue("hw_model=", probe)
			firmwareVersion = firstValue("fw_version=", probe)
			transport = uri
			receiveChannels, transmitChannels = parseSoapyChannelCounts(probe)
			fullDuplex = strings.Contains(probe, "Full-duplex: YES")
			supportsAGC = strings.Contains(probe, "Supports AGC: YES")
			minimumRateHz, maximumRateHz = parseSoapySampleRateRange(probe)
			maximumBandwidthHz = parseSoapyMaximumBandwidth(probe)
			minimumHz, maximumHz = parseSoapyFrequencyRange(probe)
			if minimumHz > 0 && maximumHz > minimumHz {
				capabilityNote = "Driver-reported tuning range and sample-rate ceiling; usable sustained rate depends on transport"
			}
		}
		if strings.EqualFold(driver, "hackrf") {
			serial = validHackRFSerial(serial)
		}
		id := fmt.Sprintf("soapy-%s-%d", driver, index)
		var serialPtr *string
		if serial != "" {
			id = "soapy-" + driver + "-" + serial
			serialPtr = &serial
		}
		arguments := "driver=" + driver
		if uri != "" {
			arguments += ",uri=" + uri
		} else if serial != "" {
			arguments += ",serial=" + serial
		}
		if strings.EqualFold(driver, "tezuka") {
			arguments += ",tezuka_format=CS8"
		}
		limit := soapySampleRateLimit(driver)
		if isPlutoSoapyDriver(driver) && maximumRateHz > 20e6 {
			// Tezuka and other alternate firmware can advertise rates beyond the
			// stock 20 MS/s GP-SDR ceiling. Preserve the driver's actual limit;
			// failed streams remain visible errors rather than silent clamping.
			reportedLimit := maximumRateHz
			limit = &reportedLimit
		}
		if hardwareModel != "" {
			label = hardwareModel
		}
		items = append(items, SDRDevice{ID: id, Name: label, Kind: kindForDriver(driver), Serial: serialPtr, Driver: "SoapySDR:" + driver, DeviceArguments: arguments, Connected: true, Available: true, SampleRateLimit: limit, FrequencyMinimumHz: minimumHz, FrequencyMaximumHz: maximumHz, FrequencyRangeNote: capabilityNote, HardwareModel: hardwareModel, FirmwareVersion: firmwareVersion, Transport: transport, ReceiveChannels: receiveChannels, TransmitChannels: transmitChannels, FullDuplex: fullDuplex, SupportsAGC: supportsAGC, SampleRateMinimumHz: minimumRateHz, DriverSampleRateMaximumHz: maximumRateHz, FilterBandwidthLimitHz: maximumBandwidthHz, HelperArchitecture: ptr(runtime.GOARCH)})
	}
	return items
}

func preferredPlutoURI() string {
	uri := strings.TrimSpace(os.Getenv("GPSDR_PLUTO_URI"))
	if strings.HasPrefix(uri, "ip:") {
		return uri
	}
	return ""
}

func isPlutoSoapyDriver(driver string) bool {
	value := strings.ToLower(driver)
	return strings.Contains(value, "pluto") || value == "tezuka"
}

func parseSoapyChannelCounts(output string) (int, int) {
	match := regexp.MustCompile(`(?im)^\s*Channels:\s*(\d+)\s*Rx,\s*(\d+)\s*Tx`).FindStringSubmatch(output)
	if len(match) != 3 {
		return 0, 0
	}
	rx, _ := strconv.Atoi(match[1])
	tx, _ := strconv.Atoi(match[2])
	return rx, tx
}

func parseSoapySampleRateRange(output string) (float64, float64) {
	match := regexp.MustCompile(`(?im)^\s*Sample rates:\s*\[\s*([0-9.]+)\s*,\s*([0-9.]+)\s*\]\s*MSps`).FindStringSubmatch(output)
	if len(match) != 3 {
		return 0, 0
	}
	minimum, _ := strconv.ParseFloat(match[1], 64)
	maximum, _ := strconv.ParseFloat(match[2], 64)
	return minimum * 1e6, maximum * 1e6
}

func parseSoapyMaximumBandwidth(output string) float64 {
	match := regexp.MustCompile(`(?im)^\s*Filter bandwidths:\s*([^\n]+)`).FindStringSubmatch(output)
	if len(match) != 2 {
		return 0
	}
	maximum := 0.0
	for _, value := range regexp.MustCompile(`[0-9.]+`).FindAllString(match[1], -1) {
		parsed, _ := strconv.ParseFloat(value, 64)
		if parsed > maximum {
			maximum = parsed
		}
	}
	return maximum * 1e6
}

func parseSoapyFrequencyRange(output string) (float64, float64) {
	match := regexp.MustCompile(`(?im)^\s*(?:RF )?freq range:\s*\[\s*([0-9.]+)\s*,\s*([0-9.]+)\s*\]\s*MHz`).FindStringSubmatch(output)
	if len(match) != 3 {
		return 0, 0
	}
	minimum, _ := strconv.ParseFloat(match[1], 64)
	maximum, _ := strconv.ParseFloat(match[2], 64)
	return minimum * 1e6, maximum * 1e6
}

func soapySampleRateLimit(driver string) *float64 {
	if isPlutoSoapyDriver(driver) {
		limit := 20e6
		return &limit
	}
	return nil
}

func soapyFactoryAvailable(factory string) bool {
	tool, err := findTool("SoapySDRUtil")
	if err != nil {
		return false
	}
	output, _ := runTool(tool, []string{"--info"}, 4*time.Second)
	return regexp.MustCompile(`(?i)(^|[=,\s])` + regexp.QuoteMeta(factory) + `($|[,\s])`).MatchString(output)
}

func validHackRFSerial(value string) string {
	value = strings.TrimSpace(value)
	if matched, _ := regexp.MatchString(`(?i)^[0-9a-f]{32}$`, value); !matched || strings.Trim(value, "0") == "" {
		return ""
	}
	return strings.ToLower(value)
}

func DiscoverDecoders() []DecoderDescriptor {
	items := []DecoderDescriptor{{ID: "analog", Name: "Analog Receiver", Standards: []string{"AM", "NFM", "WFM"}, State: "ready", Note: "Built-in activity classification and demodulator foundation."}}
	definitions := []struct {
		id, name            string
		standards, commands []string
		missing             string
	}{
		{"p25", "P25 trunking", []string{"P25 Phase 1", "P25 Phase 2", "P25 Trunking"}, []string{"sdr-trunk", "sdr-trunk.bat"}, "Install the complete GP-SDR P25 components."},
		{"dsd-fme", "DSD-FME", []string{"P25", "DMR", "NXDN", "D-STAR", "YSF", "M17"}, []string{"dsd-fme"}, "Optional digital voice decoder is not installed."},
		{"rtl-433", "rtl_433", []string{"ISM Sensors", "Weather Sensors", "TPMS"}, []string{"rtl_433"}, "Install rtl_433 to decode supported sensor protocols."},
		{"dump1090", "dump1090", []string{"ADS-B", "Mode S"}, []string{"dump1090", "dump1090-fa"}, "Install dump1090 to decode ADS-B."},
		{"multimon-ng", "multimon-ng", multimonDemodulators, []string{"multimon-ng"}, "Install multimon-ng to enable pager and signaling decoders."},
		{"acarsdec", "acarsdec", []string{"ACARS"}, []string{"acarsdec"}, "Install acarsdec to decode ACARS."},
		{"ais", "AIS-catcher", []string{"AIS"}, []string{"AIS-catcher", "ais-catcher"}, "Install AIS-catcher to decode marine AIS."},
		{"direwolf", "Dire Wolf APRS/AX.25", []string{"APRS", "AX.25", "Packet Radio"}, []string{"direwolf"}, "Install Dire Wolf to decode APRS and AX.25 packet radio."},
		{"dump978", "dump978 UAT", []string{"UAT", "978 MHz ADS-B"}, []string{"dump978"}, "Install dump978 to decode 978 MHz UAT aircraft messages."},
		{"noaa-apt", "NOAA APT", []string{"NOAA APT", "Weather Images"}, []string{"noaa-apt-console", "noaa-apt"}, "Install a NOAA APT decoder to produce satellite weather images from WAV audio."},
		{"sstv", "SSTV", []string{"Robot", "PD120", "PD180", "Slow-Scan TV"}, nil, "Install a receive-side SSTV decoder to produce images from WAV audio."},
	}
	for _, def := range definitions {
		item := DecoderDescriptor{ID: def.id, Name: def.name, Standards: def.standards, State: "optional", Note: def.missing}
		if def.id == "p25" {
			sdrTrunkPath, sdrTrunkErr := findSDRTrunk()
			op25Path, op25Err := findOP25()
			if sdrTrunkErr == nil {
				item.State, item.Executable, item.Note = "ready", &sdrTrunkPath, "SDRTrunk launcher found for native HackRF and RTL-SDR input."
			}
			if op25Err == nil {
				item.State, item.Executable = "ready", &op25Path
				if sdrTrunkErr == nil {
					item.Note = "SDRTrunk and OP25 launchers found. PlutoSDR and other Soapy receivers use OP25."
				} else {
					item.Note = "OP25 launcher found for Soapy, HackRF, and RTL-SDR input."
				}
			}
			items = append(items, item)
			continue
		}
		if def.id == "sstv" {
			if path, err := findSSTVDecoder(); err == nil {
				item.State, item.Executable, item.Note = "ready", &path, "Available through "+filepath.Base(path)+"."
			} else if err == errHeadlessQSSTV {
				item.State, item.Executable, item.Note = "unsupported", &path, err.Error()+". Install a supported command-line decoder for headless SSTV."
			}
		}
		for _, command := range def.commands {
			if path, err := findTool(command); err == nil {
				item.State = "ready"
				item.Executable = &path
				item.Note = "Found " + filepath.Base(path) + "."
				break
			}
		}
		if item.Executable == nil {
			// Distinguish discovery from the application's file/command contract.
			switch def.id {
			case "dsd-fme":
				if path, err := findTool("dsd"); err == nil {
					item.State, item.Executable, item.Note = "unsupported", &path, "Legacy dsd found. This adapter requires dsd-fme."
				}
			case "dump978":
				if path, err := findTool("dump978-fa"); err == nil {
					item.State, item.Executable, item.Note = "unsupported", &path, "dump978-fa found. This adapter requires the legacy dump978 stdin utility."
				}
			}
		}
		items = append(items, item)
	}
	for i := range items {
		d := &items[i]
		d.Installed = d.ID == "analog" || d.Executable != nil
		d.Supported = d.State != "unsupported"
		setDecoderQualification(d)
	}

	return items
}

func runTool(path string, args []string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, path, args...)
	output, err := command.CombinedOutput()
	if ctx.Err() != nil {
		return string(output), ctx.Err()
	}
	return string(output), err
}
func valuesAfter(marker, text string) []string {
	var values []string
	for _, line := range strings.Split(text, "\n") {
		if index := strings.Index(strings.ToLower(line), strings.ToLower(marker)); index >= 0 {
			value := strings.TrimSpace(line[index+len(marker):])
			if value != "" {
				values = append(values, value)
			}
		}
	}
	return values
}
func firstValue(marker, text string) string {
	values := valuesAfter(marker, text)
	if len(values) > 0 {
		return values[0]
	}
	return ""
}
func kindForDriver(driver string) string {
	value := strings.ToLower(driver)
	switch {
	case strings.Contains(value, "rtl"):
		return "RTL-SDR"
	case strings.Contains(value, "hackrf"):
		return "HackRF"
	case strings.Contains(value, "airspy"):
		return "Airspy"
	case strings.Contains(value, "sdrplay"):
		return "SDRplay"
	case strings.Contains(value, "lime"):
		return "LimeSDR"
	case strings.Contains(value, "blade"):
		return "bladeRF"
	case isPlutoSoapyDriver(value):
		return "PlutoSDR"
	case strings.Contains(value, "uhd") || strings.Contains(value, "usrp"):
		return "USRP"
	case strings.Contains(value, "remote"):
		return "Remote"
	default:
		return "Other"
	}
}
