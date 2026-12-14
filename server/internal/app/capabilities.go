package app

// Fixture evidence is scoped to the mode and input actually exercised. The
// station handoff covers known builds; discovery does not attest this binary.
func setDecoderQualification(d *DecoderDescriptor) {
	d.RFAcceptance = "Open · controlled station RF acceptance pending"
	d.AudioAcceptance = "Not applicable to this adapter's output"
	switch d.State {
	case "ready":
		d.AdapterStatus = "Expected tool found · installed version unverified"
	case "unsupported":
		d.AdapterStatus = "Discovered tool is outside the GP-SDR adapter contract"
	default:
		d.AdapterStatus = "Adapter defined · required tool missing"
	}
	switch d.ID {
	case "analog":
		d.AdapterStatus = "Built into GP-SDR"
		d.InputContract = "Receiver IQ → demodulated audio"
		d.AudioAcceptance = "Open · known-station listening and intelligibility"
		d.ModeFixtures = []DecoderFixture{{"AM / NFM / WFM", "DSP and WAV fixtures", "Synthetic demodulation and bounded recording."}}
	case "p25":
		d.InputContract = "Long-running SDRTrunk or OP25 receiver session"
		d.AudioAcceptance = "Open · clear Phase 1 and Phase 2 speech"
		d.ModeFixtures = []DecoderFixture{{"OP25 tagged call audio", "Transport fixture", "Native emitter to three GP-SDR audio streams, with encrypted-frame exclusion."},
			{"SDRTrunk Phase 1 / Phase 2", "Codec startup", "SDRTrunk 0.6.1 and JMBE 1.0.9 codecs instantiated on Intel macOS."}}
		d.Limitations = "Station control lock, grant following, and clear voice each require separate acceptance."
	case "dsd-fme":
		d.InputContract = "48 kHz PCM WAV → DSD-FME CLI; optional decoded WAV"
		d.AudioAcceptance = "Open · positive voice frames and intelligibility by mode"
		d.ModeFixtures = []DecoderFixture{{"P25 candidate clip", "Finite input / startup only", "DSD-FME consumed the saved discriminator audio; no positive voice payload was established."},
			{"DMR", "Output parser fixture", "Slot, color code, talkgroup and source fields checked on a structured line."}}
		d.Limitations = "P25, DMR, NXDN, D-STAR, YSF and M17 each require positive payload and audio checks. Sync and banners are insufficient."
	case "rtl-433":
		d.InputContract = "Channel-centered UC8 IQ file → sensor JSON"
		d.ModeFixtures = []DecoderFixture{{"Supported sensor families", "Output parser fixture", "Sensor JSON parsed. Positive station IQ-to-payload remains open."}}
	case "dump1090":
		d.InputContract = "2.4 MS/s UC8 file → FlightAware dump1090 raw frames"
		d.ModeFixtures = []DecoderFixture{{"1090 MHz ADS-B", "Positive IQ file fixture", "FlightAware file-input build decoded a known CRC-valid DF17 message on Mac Pro."}}
		d.Limitations = "Current station sweep ranges exclude 1090 MHz."
	case "dump978":
		d.InputContract = "2.083334 MS/s UC8 on stdin → legacy dump978 UAT frames"
		d.ModeFixtures = []DecoderFixture{{"UAT", "Unit tests and finite input", "98 upstream error-correction cases and quiet-IQ EOF passed on Mac Pro."}}
		d.Limitations = "Positive UAT waveform remains open. Station sweep ranges exclude 978 MHz. dump978-fa uses a different interface."
	case "multimon-ng":
		d.InputContract = "22,050 Hz mono signed 16-bit PCM on stdin"
		d.ModeFixtures = []DecoderFixture{{"POCSAG1200 / AFSK1200", "Positive audio file fixtures", "Known pager and AX.25 payloads decoded on Mac Pro."},
			{"POCSAG512 / POCSAG2400 / FLEX", "Positive synthetic audio file fixtures", "Decoded known payloads through GP-SDR on the development Mac with multimon-ng 1.6.0."}}
		d.Limitations = "MDC1200 and DTMF are outside this adapter's enabled modes."
	case "acarsdec":
		d.InputContract = "48 kHz mono WAV → acarsdec oneline output"
		d.ModeFixtures = []DecoderFixture{{"VHF ACARS", "Positive audio file fixture", "The upstream reference WAV decoded a known message after conversion to 48 kHz mono on Mac Pro."}}
	case "ais":
		d.InputContract = "Finite UC8 IQ → AIS-catcher JSON"
		d.ModeFixtures = []DecoderFixture{{"NMEA", "Message import fixture", "Known NMEA decoded to an expected MMSI and coordinates."},
			{"AIS IQ", "Finite input only", "Quiet IQ passed. Positive IQ-to-message demodulation remains open."}}
	case "direwolf":
		d.InputContract = "48 kHz mono PCM on stdin with a private receive-only configuration"
		d.ModeFixtures = []DecoderFixture{{"APRS / AX.25 AFSK1200", "Positive audio file fixture", "A known packet decoded through the station's finite-input bridge."}}
	case "noaa-apt":
		d.InputContract = "48 kHz mono WAV → headless decoder PNG"
		d.ModeFixtures = []DecoderFixture{{"NOAA APT", "Positive audio file fixture", "Reference WAV produced an image and 1,644 sync frames on Mac Pro."}}
		d.Limitations = "Short survey clips do not contain a complete satellite image."
	case "sstv":
		d.InputContract = "48 kHz mono WAV → headless decoder PNG"
		d.ModeFixtures = []DecoderFixture{{"Robot 36", "Positive offline audio file fixture", "Open-SSTV reconstructed a 320 × 240 test image."}}
		d.Limitations = "PD120, PD180 and other SSTV modes remain unqualified. QSSTV requires a desktop."
	}
	if len(d.ModeFixtures) > 0 {
		d.FixtureEvidence = d.ModeFixtures[0].Level + " · " + d.ModeFixtures[0].Mode
	}
}

func measurementCapabilities() []DecoderDescriptor {
	return []DecoderDescriptor{
		{ID: "ctcss", Name: "CTCSS tone detection", Installed: true, Supported: true, FixtureEvidence: "Synthetic standard-tone and voice-only negative fixtures.", RFAcceptance: "Pending Group 6 tone/reference checks."},
		{ID: "dcs", Name: "DCS decoding", Supported: false, FixtureEvidence: "No DCS decoder implemented; CTCSS tests do not cover DCS.", RFAcceptance: "Unsupported."},
		{ID: "calibrated-power", Name: "Calibrated power/sensitivity", Supported: false, FixtureEvidence: "Ambient levels and comparisons only; no calibrated power or sensitivity acceptance.", RFAcceptance: "Requires reference source, calibrated chain and Group 6 measurements."},
		{ID: "pluto-expanded", Name: "Pluto frequency expansion", Supported: false, FixtureEvidence: "Only driver-reported receive bounds are supported; no expansion acceptance.", RFAcceptance: "Unaccepted hardware/firmware expansion stays deferred."},
	}
}
