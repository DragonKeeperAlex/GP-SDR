package app

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const narrowbandAudioRate = 16_000

type DemodulationResult struct {
	Audio        []int16
	AudioRateHz  int
	SignalDBFS   float64
	NoiseDBFS    float64
	PeakDBFS     float64
	DroppedBytes int
}

// Continuous listening must retain filter/discriminator state across pipe
// reads. Reset only when the channel configuration changes, not every frame.
type streamingDemodulator struct {
	mode                                                           string
	rate                                                           int
	offset                                                         float64
	format                                                         SampleFormat
	initialized                                                    bool
	oscillatorI, oscillatorQ, previousI, previousQ                 float64
	havePrevious                                                   bool
	dc, filtered, iqAccumulatorI, iqAccumulatorQ, audioAccumulator float64
	iqCount, audioCount                                            int
}

// DemodulateIQ converts an interleaved 8-bit complex capture into mono PCM.
// AM and phase-discriminator FM are deliberately implemented in the service so
// basic analog reception never depends on a third-party decoder process.
func DemodulateIQ(data []byte, format SampleFormat, inputRate int, offsetHz float64, mode string) (DemodulationResult, error) {
	return (&streamingDemodulator{}).Demodulate(data, format, inputRate, offsetHz, mode)
}

func (state *streamingDemodulator) Demodulate(data []byte, format SampleFormat, inputRate int, offsetHz float64, mode string) (DemodulationResult, error) {
	if inputRate < narrowbandAudioRate || len(data) < 4 {
		return DemodulationResult{}, errors.New("IQ capture is too small or has an invalid sample rate")
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	outputRate := narrowbandAudioRate
	deviation := 5_000.0
	deemphasis := 75e-6
	if mode == "wfm" || mode == "fm" {
		outputRate = 48_000
		deviation = 75_000
	}
	if mode == "auto" || mode == "" {
		mode = "nfm"
	}
	if mode == "discriminator" {
		outputRate = 48000
	}
	if mode != "discriminator" && mode != "nfm" && mode != "wfm" && mode != "fm" && mode != "am" {
		return DemodulationResult{}, errors.New("built-in DSP supports AM, NFM, and WFM")
	}
	if !state.initialized || state.mode != mode || state.rate != inputRate || state.offset != offsetHz || state.format != format {
		*state = streamingDemodulator{mode: mode, rate: inputRate, offset: offsetHz, format: format, initialized: true, oscillatorI: 1}
	}

	samples := len(data) / 2
	// Filter and decimate complex IQ before the discriminator. Discriminating the
	// full HackRF bandwidth first folds roughly 2 MHz of noise into a 48 kHz WFM
	// stream and can make even a strong broadcast sound like clipped static.
	channelRate := 80_000
	if mode == "wfm" || mode == "fm" {
		channelRate = 240_000
	} else if mode == "am" {
		channelRate = 64_000
	}
	if mode == "discriminator" {
		channelRate = 48000
	}
	iqDecimation := inputRate / channelRate
	if iqDecimation < 1 {
		iqDecimation = 1
	}
	actualChannelRate := inputRate / iqDecimation
	audioDecimation := actualChannelRate / outputRate
	if audioDecimation < 1 {
		audioDecimation = 1
	}
	outputRate = actualChannelRate / audioDecimation
	audio := make([]int16, 0, samples/(iqDecimation*audioDecimation)+1)
	phaseStep := -2 * math.Pi * offsetHz / float64(inputRate)
	oscillatorI, oscillatorQ := state.oscillatorI, state.oscillatorQ
	stepI, stepQ := math.Cos(phaseStep), math.Sin(phaseStep)
	previousI, previousQ := state.previousI, state.previousQ
	havePrevious := state.havePrevious
	dc := state.dc
	dcAlpha := 1.0 / math.Max(float64(actualChannelRate)*0.25, 1)
	deemphasisAlpha := (1 / float64(outputRate)) / (deemphasis + 1/float64(outputRate))
	filtered := state.filtered
	iqAccumulatorI, iqAccumulatorQ := state.iqAccumulatorI, state.iqAccumulatorQ
	iqCount := state.iqCount
	audioAccumulator := state.audioAccumulator
	audioCount := state.audioCount
	power := 0.0
	blockPower := 0.0
	blockCount := 0
	blockSize := maxInt(1, inputRate/100)
	blocks := make([]float64, 0, samples/blockSize+1)
	peakPower := 0.0

	for index := 0; index+1 < len(data); index += 2 {
		i, q := iqSample(data[index], data[index+1], format)
		samplePower := i*i + q*q
		power += samplePower
		blockPower += samplePower
		blockCount++
		if samplePower > peakPower {
			peakPower = samplePower
		}
		if blockCount == blockSize {
			blocks = append(blocks, blockPower/float64(blockCount))
			blockPower, blockCount = 0, 0
		}

		mixedI := i*oscillatorI - q*oscillatorQ
		mixedQ := i*oscillatorQ + q*oscillatorI
		nextI := oscillatorI*stepI - oscillatorQ*stepQ
		oscillatorQ = oscillatorI*stepQ + oscillatorQ*stepI
		oscillatorI = nextI
		if index&8191 == 0 {
			norm := math.Hypot(oscillatorI, oscillatorQ)
			if norm > 0 {
				oscillatorI, oscillatorQ = oscillatorI/norm, oscillatorQ/norm
			}
		}

		iqAccumulatorI += mixedI
		iqAccumulatorQ += mixedQ
		iqCount++
		if iqCount < iqDecimation {
			continue
		}
		filteredI := iqAccumulatorI / float64(iqCount)
		filteredQ := iqAccumulatorQ / float64(iqCount)
		iqAccumulatorI, iqAccumulatorQ, iqCount = 0, 0, 0

		value := 0.0
		if mode == "am" {
			magnitude := math.Hypot(filteredI, filteredQ)
			dc += (magnitude - dc) * dcAlpha
			value = magnitude - dc
		} else if havePrevious {
			realPart := filteredI*previousI + filteredQ*previousQ
			imagPart := filteredQ*previousI - filteredI*previousQ
			value = math.Atan2(imagPart, realPart) * float64(actualChannelRate) / (2 * math.Pi * deviation)
		}
		previousI, previousQ, havePrevious = filteredI, filteredQ, true
		audioAccumulator += value
		audioCount++
		if audioCount >= audioDecimation {
			sample := audioAccumulator / float64(audioCount)
			if mode != "am" && mode != "discriminator" {
				filtered += deemphasisAlpha * (sample - filtered)
				// A wideband scan can encounter paging, digital, or over-deviated
				// activity that is initially treated as NFM. The discriminator may
				// then exceed its nominal deviation even though the original ADC IQ
				// has headroom. Keep that from becoming destructive full-scale PCM
				// clipping; the soft knee retains the excursion for later analysis.
				sample = limitFMAudio(filtered)
			}
			audio = append(audio, floatPCM(sample))
			audioAccumulator, audioCount = 0, 0
		}
	}
	if blockCount > 0 {
		blocks = append(blocks, blockPower/float64(blockCount))
	}
	averagePower := power / float64(samples)
	state.oscillatorI, state.oscillatorQ = oscillatorI, oscillatorQ
	state.previousI, state.previousQ, state.havePrevious = previousI, previousQ, havePrevious
	state.dc, state.filtered = dc, filtered
	state.iqAccumulatorI, state.iqAccumulatorQ, state.iqCount = iqAccumulatorI, iqAccumulatorQ, iqCount
	state.audioAccumulator, state.audioCount = audioAccumulator, audioCount
	noisePower := averagePower
	if len(blocks) > 0 {
		sort.Float64s(blocks)
		noisePower = blocks[len(blocks)/5]
	}
	return DemodulationResult{
		Audio: audio, AudioRateHz: outputRate,
		SignalDBFS: powerDBFS(averagePower), NoiseDBFS: powerDBFS(noisePower), PeakDBFS: powerDBFS(peakPower),
		DroppedBytes: len(data) % 2,
	}, nil
}

func iqSample(iByte, qByte byte, format SampleFormat) (float64, float64) {
	if format == ComplexUnsigned8 {
		return (float64(iByte) - 127.5) / 127.5, (float64(qByte) - 127.5) / 127.5
	}
	return float64(int8(iByte)) / 128.0, float64(int8(qByte)) / 128.0
}

func powerDBFS(power float64) float64 {
	if power <= 1e-15 {
		return -150
	}
	return 10 * math.Log10(power/2)
}

func floatPCM(value float64) int16 {
	value = math.Max(-1, math.Min(1, value))
	return int16(math.Round(value * 32767))
}

// limitFMAudio reserves PCM headroom after the FM discriminator. It is not an
// RF/ADC overload correction: caller telemetry continues to report true IQ
// clipping from the original samples. The exponential knee is transparent
// below .75, gradually compresses large deviation excursions, and never emits
// full-scale PCM rails that would hide the shape of a non-voice waveform.
func limitFMAudio(value float64) float64 {
	const knee = .75
	const ceiling = .96
	if value == 0 {
		return 0
	}
	sign := 1.0
	if value < 0 {
		sign, value = -1, -value
	}
	if value <= knee {
		return sign * value
	}
	return sign * (knee + (ceiling-knee)*(1-math.Exp(-(value-knee)/(ceiling-knee))))
}

func WriteMonoWAV(path string, samples []int16, sampleRate int) error {
	if sampleRate <= 0 {
		return errors.New("WAV sample rate must be positive")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	file, err := os.Create(path + ".part")
	if err != nil {
		return err
	}
	defer file.Close()
	dataSize := uint32(len(samples) * 2)
	header := make([]byte, 44)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], 36+dataSize)
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16)
	binary.LittleEndian.PutUint16(header[20:22], 1)
	binary.LittleEndian.PutUint16(header[22:24], 1)
	binary.LittleEndian.PutUint32(header[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(header[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(header[32:34], 2)
	binary.LittleEndian.PutUint16(header[34:36], 16)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], dataSize)
	if _, err := file.Write(header); err != nil {
		return err
	}
	if err := binary.Write(file, binary.LittleEndian, samples); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(path+".part", path)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
