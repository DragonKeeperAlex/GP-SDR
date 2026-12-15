package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type DecoderMessage struct {
	DecoderID    string   `json:"decoderID"`
	Protocol     string   `json:"protocol"`
	Summary      string   `json:"summary"`
	Callsigns    []string `json:"callsigns,omitempty"`
	TimeSlot     int      `json:"timeSlot,omitempty"`
	ColorCode    int      `json:"colorCode,omitempty"`
	Talkgroup    int      `json:"talkgroup,omitempty"`
	SourceID     int      `json:"sourceID,omitempty"`
	Encrypted    bool     `json:"encrypted,omitempty"`
	RawText      string   `json:"rawText,omitempty"`
	ArtifactPath string   `json:"artifactPath,omitempty"`
	ArtifactType string   `json:"artifactType,omitempty"`
	Confidence   float64  `json:"confidence"`
}

// decoderNeedsIQ reports whether a live decoder requires a finite complex-IQ
// input file. This is deliberately separate from retained evidence: a user
// may disable archival IQ while still expecting a live decoder to run.
func decoderNeedsIQ(decoderID string) bool {
	switch canonicalDecoderID(decoderID) {
	case "rtl-433", "dump1090", "dump978", "ais":
		return true
	default:
		return false
	}
}

// writeTransientDecoderIQ supplies a decoder with a short-lived capture when
// the profile's retention policy does not keep IQ. It always lives in the OS
// temporary area, is mode-tagged for the conversion helper, and is removed by
// the caller once the decoder exits. It is never linked from an event.
func writeTransientDecoderIQ(data []byte, format SampleFormat) (string, func(), error) {
	if len(data) < 2 {
		return "", func() {}, errors.New("decoder IQ input is empty")
	}
	directory, err := os.MkdirTemp("", "gpsdr-live-decoder-iq-*")
	if err != nil {
		return "", func() {}, err
	}
	extension := ".cs8"
	if format == ComplexUnsigned8 {
		extension = ".cu8"
	}
	path := filepath.Join(directory, "capture"+extension)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		_ = os.RemoveAll(directory)
		return "", func() {}, err
	}
	return path, func() { _ = os.RemoveAll(directory) }, nil
}

func runCandidateDecoder(parent context.Context, decoderID string, audio []int16, audioRate int, iqPath string, frequencyHz float64, spec CaptureSpec) ([]DecoderMessage, error) {
	requestedDecoder := strings.ToLower(strings.TrimSpace(decoderID))
	decoderID = canonicalDecoderID(decoderID)
	ctx, cancel := context.WithTimeout(parent, 35*time.Second)
	defer cancel()
	switch decoderID {
	case "multimon-ng":
		modes := multimonModes(requestedDecoder)
		if len(modes) == 0 {
			return nil, fmt.Errorf("%s is outside the multimon-ng audio adapter contract", requestedDecoder)
		}
		executable, err := findTool("multimon-ng")
		if err != nil {
			return nil, err
		}
		pcm := resamplePCM(audio, audioRate, 22_050)
		var input bytes.Buffer
		if err := binary.Write(&input, binary.LittleEndian, pcm); err != nil {
			return nil, err
		}
		args := []string{"-q", "-t", "raw"}
		for _, mode := range modes {
			args = append(args, "-a", mode)
		}
		command := exec.CommandContext(ctx, executable, append(args, "-")...)
		command.Stdin = &input
		output, err := command.CombinedOutput()
		return parseTextDecoderOutput(decoderID, string(output)), decoderCommandError(err, output)
	case "dsd-fme":
		result, err := runDSDFME(ctx, requestedDecoder, audio, audioRate)
		return result.Messages, err
	case "rtl-433":
		executable, err := findTool("rtl_433")
		if err != nil {
			return nil, err
		}
		if iqPath == "" {
			return nil, errors.New("rtl_433 requires saved IQ evidence")
		}
		prepared, cleanup, err := prepareUC8DecoderIQ(iqPath, frequencyHz, spec, spec.SampleRateHz)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		command := exec.CommandContext(ctx, executable, "-r", "cu8:"+prepared, "-s", strconv.Itoa(spec.SampleRateHz), "-f", strconv.FormatInt(int64(math.Round(frequencyHz)), 10), "-F", "json")
		output, err := command.CombinedOutput()
		return parseRTL433Output(output), decoderCommandError(err, output)
	case "dump1090":
		executable, err := findAnyTool("dump1090", "dump1090-fa")
		if err != nil {
			return nil, err
		}
		if iqPath == "" {
			return nil, errors.New("dump1090 requires saved IQ evidence")
		}
		prepared, cleanup, err := prepareUC8DecoderIQ(iqPath, frequencyHz, spec, 2_400_000)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		command := exec.CommandContext(ctx, executable, "--ifile", prepared, "--iformat", "UC8", "--raw", "--no-fix")
		output, err := command.CombinedOutput()
		messages := parseDump1090Output(output)
		// dump1090-fa returns status 1 after a finite --ifile reaches EOF, even
		// when it started normally and simply saw no aircraft frames. Treat that
		// bounded, no-frame condition as a valid empty observation; real startup
		// and input errors still propagate below.
		if err != nil && len(messages) == 0 && dump1090ReachedEOF(output) {
			err = nil
		}
		return messages, decoderCommandError(err, output)
	case "dump978":
		executable, err := findTool("dump978")
		if err != nil {
			return nil, err
		}
		if iqPath == "" {
			return nil, errors.New("dump978 requires saved IQ evidence")
		}
		prepared, cleanup, err := prepareUC8DecoderIQ(iqPath, frequencyHz, spec, 2_083_334)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		input, err := os.Open(prepared)
		if err != nil {
			return nil, err
		}
		defer input.Close()
		command := exec.CommandContext(ctx, executable)
		command.Stdin = input
		output, err := command.CombinedOutput()
		return parseDump978Output(output), decoderCommandError(err, output)
	case "direwolf":
		executable, err := findTool("direwolf")
		if err != nil {
			return nil, err
		}
		executable, err = filepath.Abs(executable)
		if err != nil {
			return nil, err
		}
		pcm := resamplePCM(audio, audioRate, 48_000)
		var input bytes.Buffer
		if err := binary.Write(&input, binary.LittleEndian, pcm); err != nil {
			return nil, err
		}
		directory, err := os.MkdirTemp("", "gpsdr-direwolf-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(directory)
		// Use a private configuration to avoid inheriting any hardware,
		// digipeating, or gateway settings from a user installation.
		const configName = "gpsdr-rx.conf"
		const config = "ADEVICE stdin null\nAGWPORT 0\nKISSPORT 0\nDNSSD 0\n"
		if err := os.WriteFile(filepath.Join(directory, configName), []byte(config), 0o600); err != nil {
			return nil, err
		}
		// A short relative config name also fits Dire Wolf's path buffer.
		command := exec.CommandContext(ctx, executable, "-c", configName, "-q", "h", "-q", "d", "-r", "48000", "-n", "1", "-t", "0", "-")
		command.Dir = directory
		command.Stdin = &input
		output, err := command.CombinedOutput()
		return parseDirewolfOutput(output), decoderCommandError(err, output)
	case "noaa-apt":
		executable, err := findAnyTool("noaa-apt-console", "noaa-apt")
		if err != nil {
			return nil, err
		}
		return runImageAudioDecoder(ctx, executable, "noaa-apt", audio, audioRate, "-o")
	case "sstv":
		executable, err := findSSTVDecoder()
		if err != nil {
			return nil, err
		}
		return runImageAudioDecoder(ctx, executable, "sstv", audio, audioRate, "-o")
	case "acarsdec":
		executable, err := findTool("acarsdec")
		if err != nil {
			return nil, err
		}
		directory, err := os.MkdirTemp("", "gpsdr-acars-*")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(directory)
		path := filepath.Join(directory, "acars.wav")
		if err := WriteMonoWAV(path, resamplePCM(audio, audioRate, 48_000), 48_000); err != nil {
			return nil, err
		}
		command := exec.CommandContext(ctx, executable, "--output", "oneline:file:path=-", "--sndfile", path)
		output, err := command.CombinedOutput()
		return parseACARSOutput(output), decoderCommandError(err, output)
	case "ais":
		executable, err := findAnyTool("AIS-catcher", "ais-catcher")
		if err != nil {
			return nil, err
		}
		if iqPath == "" {
			return nil, errors.New("AIS-catcher requires saved IQ evidence")
		}
		prepared, cleanup, err := prepareUC8DecoderIQ(iqPath, frequencyHz, spec, spec.SampleRateHz)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		command := exec.CommandContext(ctx, executable, "-r", "CU8", prepared, "-s", strconv.Itoa(spec.SampleRateHz), "-o", "5")
		output, err := command.CombinedOutput()
		return parseAISOutput(output), decoderCommandError(err, output)
	default:
		return nil, fmt.Errorf("live file bridge is not implemented for %s", decoderID)
	}
}

var errHeadlessQSSTV = errors.New("QSSTV requires an interactive desktop and is not supported by the headless bridge")

func isQSSTVName(path string) bool {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe") == "qsstv"
}

func isQSSTVExecutable(executable string) bool {
	if isQSSTVName(executable) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(executable)
	return err == nil && isQSSTVName(resolved)
}

func findSSTVDecoder() (string, error) {
	var desktopExecutable string
	for _, name := range []string{"open-sstv-decode", "sstv-decode"} {
		if executable, err := findTool(name); err == nil {
			if !isQSSTVExecutable(executable) {
				return executable, nil
			}
			desktopExecutable = executable
		}
	}
	if desktopExecutable == "" {
		desktopExecutable, _ = findAnyTool("qsstv", "qsstv.exe")
	}
	if desktopExecutable != "" {
		return desktopExecutable, errHeadlessQSSTV
	}
	return "", errors.New("open-sstv-decode or sstv-decode is not installed")
}

func runImageAudioDecoder(ctx context.Context, executable, decoderID string, audio []int16, audioRate int, outputFlag string) ([]DecoderMessage, error) {
	if isQSSTVExecutable(executable) {
		return nil, errHeadlessQSSTV
	}
	directory, err := os.MkdirTemp("", "gpsdr-image-decoder-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(directory)
	input := filepath.Join(directory, "capture.wav")
	output := filepath.Join(directory, "decoded.png")
	if err := WriteMonoWAV(input, resamplePCM(audio, audioRate, 48_000), 48_000); err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, executable, input, outputFlag, output)
	combined, err := command.CombinedOutput()
	if err != nil {
		return nil, decoderCommandError(err, combined)
	}
	if info, statErr := os.Stat(output); statErr == nil && info.Size() > 0 {
		if info.Size() > 32<<20 {
			return nil, errors.New("decoded image exceeds 32 MiB")
		}
		data, readErr := os.ReadFile(output)
		if readErr != nil {
			return nil, readErr
		}
		if err := checkedPNG(data); err != nil {
			return nil, err
		}
		artifact, err := os.CreateTemp("", "gpsdr-decoded-*.png")
		if err != nil {
			return nil, err
		}
		artifactPath := artifact.Name()
		if err := artifact.Close(); err != nil {
			return nil, err
		}
		if err := os.Remove(artifactPath); err != nil {
			return nil, err
		}
		if err := os.Rename(output, artifactPath); err != nil {
			return nil, err
		}
		return []DecoderMessage{{DecoderID: decoderID, Protocol: strings.ToUpper(decoderID), Summary: "Decoded image artifact", ArtifactPath: artifactPath, ArtifactType: "image/png", RawText: strings.TrimSpace(string(combined)), Confidence: .9}}, nil
	}
	return nil, errors.New("image decoder completed without producing a PNG artifact")
}

func dump1090ReachedEOF(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "waiting for receive thread termination") &&
		!strings.Contains(text, "failed to open") &&
		!strings.Contains(text, "cannot open") &&
		!strings.Contains(text, "error:")
}

type digitalVoiceDecodeResult struct {
	Messages   []DecoderMessage
	Audio      []int16
	SampleRate int
}

func runDSDFME(parent context.Context, protocolHint string, audio []int16, audioRate int) (digitalVoiceDecodeResult, error) {
	executable, err := findTool("dsd-fme")
	if err != nil {
		return digitalVoiceDecodeResult{}, err
	}
	directory, err := os.MkdirTemp("", "gpsdr-dsd-fme-*")
	if err != nil {
		return digitalVoiceDecodeResult{}, err
	}
	defer os.RemoveAll(directory)
	inputPath := filepath.Join(directory, "discriminator.wav")
	outputPath := filepath.Join(directory, "decoded.wav")
	if err := WriteMonoWAV(inputPath, resamplePCM(audio, audioRate, 48_000), 48_000); err != nil {
		return digitalVoiceDecodeResult{}, err
	}
	args := []string{dsdModeFlag(protocolHint), "-i", inputPath, "-o", "null", "-w", outputPath, "-V", "3"}
	command := exec.CommandContext(parent, executable, args...)
	output, commandErr := command.CombinedOutput()
	result := digitalVoiceDecodeResult{Messages: parseTextDecoderOutput("dsd-fme", string(output))}
	if decoded, sampleRate, readErr := readPCM16WAV(outputPath); readErr == nil {
		result.Audio, result.SampleRate = decoded, sampleRate
	}
	return result, decoderCommandError(commandErr, output)
}

func dsdModeFlag(protocolHint string) string {
	switch strings.ToLower(strings.TrimSpace(protocolHint)) {
	case "dmr":
		return "-fs"
	case "p25":
		return "-ft"
	case "p25 phase 1", "p25p1":
		return "-f1"
	case "p25 phase 2", "p25p2":
		return "-f2"
	case "d-star", "dstar":
		return "-fd"
	case "nxdn48":
		return "-fi"
	case "nxdn", "nxdn96":
		return "-fn"
	case "ysf":
		return "-fy"
	case "m17":
		return "-fz"
	default:
		return "-fa"
	}
}

// DSD-FME writes 16-bit PCM WAV output, commonly stereo at 8 kHz for DMR.
// Mix stereo to mono so decoded voice uses GP-SDR's normal audio controls.
func readPCM16WAV(path string) ([]int16, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	return decodePCM16WAV(data)
}

func decodePCM16WAV(data []byte) ([]int16, int, error) {
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, 0, errors.New("decoder did not produce a valid WAV file")
	}
	channels, rate, bits := 0, 0, 0
	var pcm []byte
	reader := bytes.NewReader(data[12:])
	for reader.Len() >= 8 {
		var header [8]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			break
		}
		size := int(binary.LittleEndian.Uint32(header[4:]))
		if size < 0 || size > reader.Len() {
			return nil, 0, errors.New("WAV chunk is truncated")
		}
		chunk := make([]byte, size)
		_, _ = io.ReadFull(reader, chunk)
		if size%2 == 1 && reader.Len() > 0 {
			_, _ = reader.ReadByte()
		}
		switch string(header[:4]) {
		case "fmt ":
			if len(chunk) >= 16 && binary.LittleEndian.Uint16(chunk[0:2]) == 1 {
				channels = int(binary.LittleEndian.Uint16(chunk[2:4]))
				rate = int(binary.LittleEndian.Uint32(chunk[4:8]))
				bits = int(binary.LittleEndian.Uint16(chunk[14:16]))
			}
		case "data":
			pcm = chunk
		}
	}
	if channels < 1 || channels > 2 || rate <= 0 || bits != 16 || len(pcm) < channels*2 {
		return nil, 0, errors.New("decoder WAV contains no PCM voice")
	}
	if len(pcm)%(channels*2) != 0 {
		return nil, 0, errors.New("WAV contains an incomplete PCM frame")
	}
	frames := len(pcm) / (channels * 2)
	samples := make([]int16, frames)
	for frame := 0; frame < frames; frame++ {
		total := 0
		for channel := 0; channel < channels; channel++ {
			offset := (frame*channels + channel) * 2
			total += int(int16(binary.LittleEndian.Uint16(pcm[offset : offset+2])))
		}
		samples[frame] = int16(total / channels)
	}
	return samples, rate, nil
}

func findAnyTool(names ...string) (string, error) {
	for _, name := range names {
		if executable, err := findTool(name); err == nil {
			return executable, nil
		}
	}
	return "", fmt.Errorf("%s is not installed", strings.Join(names, " or "))
}

// prepareUC8DecoderIQ shifts the observed channel from GP-SDR's intentional
// hardware-center offset to baseband, resamples when a decoder requires a
// fixed rate, and converts HackRF signed bytes to decoder-friendly UC8.
func prepareUC8DecoderIQ(path string, frequencyHz float64, spec CaptureSpec, targetRate int) (string, func(), error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", func() {}, err
	}
	if len(data) < 2 || spec.SampleRateHz <= 0 || targetRate <= 0 {
		return "", func() {}, errors.New("IQ evidence metadata is invalid")
	}
	format := ComplexSigned8
	if strings.EqualFold(filepath.Ext(path), ".cu8") {
		format = ComplexUnsigned8
	}
	outputCount := int(math.Floor(float64(len(data)/2) * float64(targetRate) / float64(spec.SampleRateHz)))
	if outputCount < 1 {
		return "", func() {}, errors.New("IQ evidence is too short")
	}
	output := make([]byte, outputCount*2)
	offsetHz := frequencyHz - float64(spec.CenterFrequencyHz)
	for index := 0; index < outputCount; index++ {
		position := float64(index) * float64(spec.SampleRateHz) / float64(targetRate)
		left := int(position)
		if left >= len(data)/2 {
			left = len(data)/2 - 1
		}
		next := left + 1
		if next >= len(data)/2 {
			next = left
		}
		fraction := position - float64(left)
		i0, q0 := decoderIQPair(data, left, format)
		i1, q1 := decoderIQPair(data, next, format)
		iValue, qValue := i0*(1-fraction)+i1*fraction, q0*(1-fraction)+q1*fraction
		phase := -2 * math.Pi * offsetHz * position / float64(spec.SampleRateHz)
		cosine, sine := math.Cos(phase), math.Sin(phase)
		shiftedI := iValue*cosine - qValue*sine
		shiftedQ := iValue*sine + qValue*cosine
		output[index*2] = byte(clampInt(int(math.Round(shiftedI+128)), 0, 255))
		output[index*2+1] = byte(clampInt(int(math.Round(shiftedQ+128)), 0, 255))
	}
	directory, err := os.MkdirTemp("", "gpsdr-decoder-iq-*")
	if err != nil {
		return "", func() {}, err
	}
	prepared := filepath.Join(directory, fmt.Sprintf("%.0fHz-%dsps.cu8", frequencyHz, targetRate))
	if err := os.WriteFile(prepared, output, 0o600); err != nil {
		_ = os.RemoveAll(directory)
		return "", func() {}, err
	}
	return prepared, func() { _ = os.RemoveAll(directory) }, nil
}

func decoderIQPair(data []byte, index int, format SampleFormat) (float64, float64) {
	iValue, qValue := float64(data[index*2]), float64(data[index*2+1])
	if format == ComplexSigned8 {
		return float64(int8(data[index*2])), float64(int8(data[index*2+1]))
	}
	return iValue - 127.5, qValue - 127.5
}

func clampInt(value, minimum, maximum int) int {
	if value < minimum {
		return minimum
	}
	if value > maximum {
		return maximum
	}
	return value
}

func decoderCommandError(err error, output []byte) error {
	if err == nil {
		return nil
	}
	message := strings.TrimSpace(string(output))
	if len(message) > 1200 {
		message = message[len(message)-1200:]
	}
	if message == "" {
		message = err.Error()
	}
	return errors.New(message)
}

func resamplePCM(samples []int16, sourceRate, targetRate int) []int16 {
	if len(samples) == 0 || sourceRate <= 0 || targetRate <= 0 || sourceRate == targetRate {
		return append([]int16(nil), samples...)
	}
	count := int(float64(len(samples)) * float64(targetRate) / float64(sourceRate))
	if count < 1 {
		return nil
	}
	result := make([]int16, count)
	for index := range result {
		position := float64(index) * float64(sourceRate) / float64(targetRate)
		left := int(position)
		if left >= len(samples)-1 {
			result[index] = samples[len(samples)-1]
			continue
		}
		fraction := position - float64(left)
		result[index] = int16(float64(samples[left])*(1-fraction) + float64(samples[left+1])*fraction)
	}
	return result
}

var decoderProtocolPattern = regexp.MustCompile(`(?i)\b(P25|DMR|NXDN|D-?STAR|YSF|M17|POCSAG(?:512|1200|2400)|FLEX|AFSK1200)\b`)
var multimonPOCSAG = regexp.MustCompile(`^POCSAG(512|1200|2400):\s+Address:\s+[0-9]{1,7}\s+Function:\s+[0-3](\s|$)`)
var multimonFLEX = regexp.MustCompile(`^FLEX:.*\[[0-9]{9}\] +(ALN|NUM|TON|HEX|BIN)(\s|$)`)
var multimonFLEXPipe = regexp.MustCompile(`^FLEX\|(?:[^|]+\|){2,3}[0-9]{9}\|(ALN|NUM|TON|HEX|BIN)(\||$)`)
var multimonAFSK = regexp.MustCompile(`^AFSK1200: fm (?:[A-Z0-9]{1,6}-[0-9]{1,2}|\?) to [A-Z0-9]{1,6}-[0-9]{1,2}\b`)
var dsdNAC = regexp.MustCompile(`(?i)\bNAC:\s*[0-9a-f]{3}\b`)
var decoderSlotPattern = regexp.MustCompile(`(?i)\b(?:slot|timeslot|ts)\s*[:=#-]?\s*([12])\b`)
var decoderColorCodePattern = regexp.MustCompile(`(?i)\b(?:color\s*code|cc)\s*[:=#-]?\s*(\d{1,2})\b`)
var decoderTalkgroupPattern = regexp.MustCompile(`(?i)\b(?:tgt|tg|talkgroup)\s*[:=#-]?\s*(\d{1,8})\b`)
var decoderSourcePattern = regexp.MustCompile(`(?i)\b(?:src|source)\s*[:=#-]?\s*(\d{1,8})\b`)

// DSD-FME AW reports P25 Phase 1 link control on the line after
// the colored sync header. Require both the header and a complete group
// voice record. A sync, NAC or unassociated group line alone proves nothing.
var dsdColor = regexp.MustCompile("\x1b" + `\[[0-9;]*m`)
var p25LinkHeader = regexp.MustCompile(`(?i)^(?:\d\d:\d\d:\d\d\s+)?Sync:\s*[+-]P25p1\s+NAC/CC:\s*([0-9a-f]{3});\s*LDU1$`)
var p25LinkGroup = regexp.MustCompile(`(?i)^Group Voice Channel User\s*-\s*Group\s+(\d{1,5})\s+Source\s+(\d{1,8})$`)
var p25Failed = regexp.MustCompile(`(?i)\b(?:invalid|failed|failure|uncorrectable|err|error|bad crc|crc fail|sync loss)\b`)

func parseTextDecoderOutput(decoderID, output string) []DecoderMessage {
	if decoderID == "dsd-fme" {
		output = dsdColor.ReplaceAllString(output, "")
	}
	pendingNAC := ""
	lines := strings.Split(strings.ReplaceAll(output, "\r", "\n"), "\n")
	result := make([]DecoderMessage, 0)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if decoderID == "dsd-fme" {
			if line == "" {
				continue
			}
			previous := pendingNAC
			pendingNAC = ""
			if header := p25LinkHeader.FindStringSubmatch(line); header != nil {
				pendingNAC = header[1]
				continue
			}
			if group := p25LinkGroup.FindStringSubmatch(line); previous != "" && group != nil {
				tg, _ := strconv.Atoi(group[1])
				src, _ := strconv.Atoi(group[2])
				if tg < 1 || tg > 65535 || src < 1 || src > 16777215 {
					continue
				}
				line = fmt.Sprintf("P25 Phase 1 NAC: %s TG: %d SRC: %d", previous, tg, src)
			}
		}
		match := decoderProtocolPattern.FindString(line)
		if line == "" || match == "" || !decoderLineIsEvidence(decoderID, line) {
			continue
		}
		if len(line) > 1000 {
			line = line[:1000]
		}
		message := DecoderMessage{DecoderID: decoderID, Protocol: strings.ToUpper(match), Summary: line,
			Callsigns: ExtractCallsigns(line), RawText: line, Confidence: .96,
			TimeSlot: decoderInteger(decoderSlotPattern, line), ColorCode: decoderInteger(decoderColorCodePattern, line),
			Talkgroup: decoderInteger(decoderTalkgroupPattern, line), SourceID: decoderInteger(decoderSourcePattern, line),
			Encrypted: strings.Contains(strings.ToLower(line), "encrypted") || strings.Contains(strings.ToLower(line), "privacy")}
		if strings.EqualFold(message.Protocol, "DSTAR") {
			message.Protocol = "D-STAR"
		}
		result = append(result, message)
		if len(result) >= 25 {
			break
		}
	}
	return result
}

func decoderLineIsEvidence(decoderID, line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	switch canonicalDecoderID(decoderID) {
	case "multimon-ng":
		return multimonPOCSAG.MatchString(line) || multimonFLEX.MatchString(line) || multimonFLEXPipe.MatchString(line) || multimonAFSK.MatchString(line)
	case "dsd-fme":
		if p25Failed.MatchString(line) {
			return false
		}
		lower := strings.ToLower(strings.TrimSpace(line))
		for _, marker := range []string{"decoding ", "decoder options", "enabled protocols", "slot voice preference"} {
			if strings.Contains(lower, marker) {
				return false
			}
		}
		// Recognition of sync or a protocol name alone is not a frame.
		return (decoderSourcePattern.MatchString(line) && decoderTalkgroupPattern.MatchString(line)) ||
			(dsdNAC.MatchString(line) && strings.Contains(lower, "duid:"))
	default:
		return true
	}
}

func validDecoderMessages(messages []DecoderMessage) []DecoderMessage {
	valid := make([]DecoderMessage, 0, len(messages))
	for _, message := range messages {
		if strings.TrimSpace(message.RawText) == "" && strings.TrimSpace(message.Summary) == "" {
			continue
		}
		if strings.TrimSpace(message.Protocol) != "" && decoderLineIsEvidence(message.DecoderID, firstNonEmpty(message.RawText, message.Summary)) {
			valid = append(valid, message)
		}
	}
	return valid
}

func decoderInteger(pattern *regexp.Regexp, value string) int {
	match := pattern.FindStringSubmatch(value)
	if len(match) != 2 {
		return 0
	}
	result, _ := strconv.Atoi(match[1])
	return result
}

func parseRTL433Output(output []byte) []DecoderMessage {
	result := make([]DecoderMessage, 0)
	for _, line := range bytes.Split(output, []byte{'\n'}) {
		var item map[string]any
		if json.Unmarshal(line, &item) != nil || len(item) == 0 {
			continue
		}
		model := decoderMapValue(item, "model", "Model")
		identifier := decoderMapValue(item, "id", "ID", "device_id", "deviceID")
		summary := model
		if identifier != "" && identifier != "<nil>" {
			summary += " · ID " + identifier
		}
		if summary == "" {
			// A JSON status/statistics record is not a sensor message.
			if decoderMapValue(item, "temperature_C", "temperature_F", "humidity", "pressure_kPa") == "" {
				continue
			}
			summary = "Decoded ISM sensor frame"
		}
		raw, _ := json.Marshal(item)
		result = append(result, DecoderMessage{DecoderID: "rtl-433", Protocol: "ISM sensor", Summary: summary, RawText: string(raw), Confidence: .99})
		if len(result) >= 25 {
			break
		}
	}
	return result
}

var modeSFramePattern = regexp.MustCompile(`(?m)^\*([0-9A-Fa-f]{14}|[0-9A-Fa-f]{28});\r?$`)

func parseDump1090Output(output []byte) []DecoderMessage {
	frames := modeSFramePattern.FindAllSubmatch(output, 25)
	result := make([]DecoderMessage, 0, len(frames))
	for _, match := range frames {
		frame := strings.ToUpper(string(match[1]))
		summary := "Mode S frame"
		if len(frame) >= 8 {
			summary += " · ICAO " + frame[2:8]
		}
		result = append(result, DecoderMessage{DecoderID: "dump1090", Protocol: "ADS-B / Mode S", Summary: summary, RawText: frame, Confidence: .99})
	}
	return result
}

// The stdin decoder emits aircraft downlinks prefixed by '-'. Uplink
// traffic ('+') is a different payload and cannot establish an aircraft hit.
var uatFramePattern = regexp.MustCompile(`(?m)^-([0-9A-Fa-f]{36}|[0-9A-Fa-f]{68})(?:;rs=[0-9]+)?;\r?$`)

func parseDump978Output(output []byte) []DecoderMessage {
	frames := uatFramePattern.FindAllSubmatch(output, 25)
	result := make([]DecoderMessage, 0, len(frames))
	for _, match := range frames {
		frame := strings.ToUpper(string(match[1]))
		result = append(result, DecoderMessage{DecoderID: "dump978", Protocol: "UAT / ADS-B", Summary: "UAT aircraft frame", RawText: frame, Confidence: .99})
	}
	return result
}

func parseDirewolfOutput(output []byte) []DecoderMessage {
	result := make([]DecoderMessage, 0)
	aprsSourcePattern := regexp.MustCompile(`(?m)^\s*([A-Z0-9]{3,6})>`)
	for _, raw := range bytes.Split(output, []byte{'\n'}) {
		line := strings.TrimSpace(string(raw))
		lower := strings.ToLower(line)
		if line == "" || strings.Contains(lower, "dire wolf") || strings.Contains(lower, "audio input") || strings.Contains(lower, "version") {
			continue
		}
		if !strings.Contains(line, ">") || (!strings.Contains(line, ":") && !strings.Contains(lower, "packet")) {
			continue
		}
		callsigns := ExtractCallsigns(line)
		if match := aprsSourcePattern.FindStringSubmatch(line); len(match) == 2 {
			callsigns = append(callsigns, match[1])
		}
		result = append(result, DecoderMessage{DecoderID: "direwolf", Protocol: "APRS / AX.25", Summary: line, Callsigns: callsigns, RawText: line, Confidence: .98})
		if len(result) >= 25 {
			break
		}
	}
	return result
}

var acarsOneline = regexp.MustCompile(`^#[0-9]+ \(L:\s*[+-]?[0-9]+(?:\.[0-9]+)?(?:/[+-]?[0-9]+(?:\.[0-9]+)?)?\s+E:[0-9]+\)\s+\S+`)
var aisMMSI = regexp.MustCompile(`^[0-9]{1,9}$`)

func parseACARSOutput(output []byte) []DecoderMessage {
	result := make([]DecoderMessage, 0)
	for _, raw := range bytes.Split(output, []byte{'\n'}) {
		line := strings.TrimSpace(string(raw))
		if !acarsOneline.MatchString(line) {
			continue
		}
		if len(line) > 1000 {
			line = line[:1000]
		}
		result = append(result, DecoderMessage{DecoderID: "acarsdec", Protocol: "ACARS", Summary: line, Callsigns: ExtractCallsigns(line), RawText: line, Confidence: .98})
		if len(result) >= 25 {
			break
		}
	}
	return result
}

func parseAISOutput(output []byte) []DecoderMessage {
	result := make([]DecoderMessage, 0)
	for _, line := range bytes.Split(output, []byte{'\n'}) {
		var item map[string]any
		if json.Unmarshal(line, &item) != nil || len(item) == 0 {
			continue
		}
		mmsi := decoderMapValue(item, "mmsi", "MMSI", "userid", "UserID")
		if !aisMMSI.MatchString(mmsi) || strings.Trim(mmsi, "0") == "" {
			continue
		}
		mmsi = strings.Repeat("0", 9-len(mmsi)) + mmsi
		name := decoderMapValue(item, "shipname", "ship_name", "shipName", "name", "NAME", "vessel_name", "VesselName")
		callsign := decoderMapValue(item, "callsign", "call_sign", "CALLSIGN", "callSign")
		parts := []string{"AIS vessel frame"}
		if mmsi != "" {
			parts = append(parts, "MMSI "+mmsi)
		}
		if name != "" {
			parts = append(parts, name)
		}
		callsigns := []string{}
		if callsign != "" {
			callsigns = append(callsigns, callsign)
		}
		raw, _ := json.Marshal(item)
		result = append(result, DecoderMessage{DecoderID: "ais", Protocol: "AIS", Summary: strings.Join(parts, " · "), Callsigns: callsigns, RawText: string(raw), Confidence: .99})
		if len(result) >= 25 {
			break
		}
	}
	return result
}

func decoderMapValue(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := item[key]; ok && value != nil {
			text := ""
			if number, ok := value.(float64); ok {
				text = strconv.FormatFloat(number, 'f', -1, 64)
			} else {
				text = strings.TrimSpace(fmt.Sprint(value))
			}
			if text != "" && text != "<nil>" {
				return text
			}
		}
	}
	return ""
}
