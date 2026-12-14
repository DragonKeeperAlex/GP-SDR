package app

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strconv"
	"strings"
)

// ImportChannelCSV turns an entire CHIRP-style CSV/TSV file into one channel
// bank. GP-SDR imports receive frequencies only; duplex offsets and transmit
// settings are intentionally ignored.
func (s *ProfileStore) ImportChannelCSV(filename string, data []byte) (ScanProfile, error) {
	return s.importChannelCSV(filename, "", data)
}

func (s *ProfileStore) importChannelCSV(filename, profileID string, data []byte) (ScanProfile, error) {
	if len(data) == 0 {
		return ScanProfile{}, errors.New("channel file is empty")
	}
	if len(data) > 5_000_000 {
		return ScanProfile{}, errors.New("channel file is larger than 5 MB")
	}
	name := strings.TrimSpace(strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename)))
	if name == "" || name == "." {
		name = "Imported channels"
	}
	channels, report, err := parseChannelCSVReport(data, 5_000)
	if err != nil {
		return ScanProfile{}, &ChannelImportError{Report: report, Err: err}
	}
	target := name
	if strings.TrimSpace(profileID) == "" {
		profileID = NewID()
	}
	profile := ScanProfile{
		SchemaVersion: 1,
		ID:            profileID,
		Name:          truncateText(name, 80),
		Summary:       fmt.Sprintf("%d channels imported in one step", len(channels)),
		Ranges:        []ScanRange{},
		Channels:      channels,
		DeviceAssignments: []DeviceAssignment{{
			ID: NewID(), Role: "channelBank", Target: &target,
		}},
		P25Systems: []P25SystemConfig{},
		Settings:   defaultSettings(),
	}
	profile.Settings.TranscribeVoice = true
	profile.Summary = fmt.Sprintf("%d channels · audio recording and transcription enabled", len(channels))
	saved, err := s.Save(profile)
	saved.ImportReport = &report
	return saved, err
}

func (s *ProfileStore) ImportChannelDatabase(filename string, data []byte) ([]ScanProfile, error) {
	if len(data) == 0 {
		return nil, errors.New("channel file is empty")
	}
	if len(data) > 5_000_000 {
		return nil, errors.New("channel file is larger than 5 MB")
	}
	channels, report, err := parseChannelCSVReport(data, 100_000)
	if err != nil {
		return nil, &ChannelImportError{Report: report, Err: err}
	}
	profiles, err := s.saveChannelBanks(filename, filepath.ToSlash(filename), channels)
	if len(profiles) > 0 {
		profiles[0].ImportReport = &report
	}
	return profiles, err
}

func (s *ProfileStore) saveChannelBanks(filename, stableKey string, channels []ChannelDefinition) ([]ScanProfile, error) {
	baseName := strings.TrimSpace(strings.TrimSuffix(filepath.Base(filename), filepath.Ext(filename)))
	if baseName == "" {
		baseName = "Local channels"
	}
	const bankSize = 4_000
	bankCount := (len(channels) + bankSize - 1) / bankSize
	savedProfiles := make([]ScanProfile, 0, bankCount)
	for bankIndex := 0; bankIndex < bankCount; bankIndex++ {
		start := bankIndex * bankSize
		end := start + bankSize
		if end > len(channels) {
			end = len(channels)
		}
		name := baseName
		if bankCount > 1 {
			name = fmt.Sprintf("%s · Bank %d of %d", baseName, bankIndex+1, bankCount)
		}
		target := name
		profile := ScanProfile{SchemaVersion: 1, ID: localDatabaseProfileID(stableKey, bankIndex), Name: truncateText(name, 80),
			Summary: fmt.Sprintf("Local database · %s · %s channels", stableKey, formatInteger(end-start)), Channels: append([]ChannelDefinition(nil), channels[start:end]...),
			Ranges: []ScanRange{}, DeviceAssignments: []DeviceAssignment{{ID: NewID(), Role: "channelBank", Target: &target}},
			P25Systems: []P25SystemConfig{}, Settings: defaultSettings()}
		saved, err := s.Save(profile)
		if err != nil {
			return savedProfiles, err
		}
		savedProfiles = append(savedProfiles, saved)
	}
	return savedProfiles, nil
}

type ChannelImportIssue struct {
	Row    int    `json:"row"`
	Field  string `json:"field"`
	Reason string `json:"reason"`
}
type ChannelImportReport struct {
	TotalRows    int                  `json:"totalRows"`
	AcceptedRows int                  `json:"acceptedRows"`
	RejectedRows int                  `json:"rejectedRows"`
	DisabledRows int                  `json:"disabledRows"`
	ReceiveOnly  bool                 `json:"receiveOnly"`
	Issues       []ChannelImportIssue `json:"issues"`
}

type ChannelImportError struct {
	Report ChannelImportReport
	Err    error
}

func (e *ChannelImportError) Error() string { return e.Err.Error() }
func (e *ChannelImportError) Unwrap() error { return e.Err }

func parseChannelCSV(data []byte) ([]ChannelDefinition, error) {
	return parseChannelCSVWithLimit(data, 5000)
}
func parseChannelCSVWithLimit(data []byte, maximumChannels int) ([]ChannelDefinition, error) {
	channels, report, err := parseChannelCSVReport(data, maximumChannels)
	if err == nil && report.RejectedRows > 0 {
		return nil, fmt.Errorf("channel file rejected %d of %d rows; row %d: %s", report.RejectedRows, report.TotalRows, report.Issues[0].Row, report.Issues[0].Reason)
	}
	return channels, err
}
func parseChannelCSVReport(data []byte, maximumChannels int) ([]ChannelDefinition, ChannelImportReport, error) {
	report := ChannelImportReport{ReceiveOnly: true, Issues: []ChannelImportIssue{}}
	reader := csv.NewReader(bytes.NewReader(data))
	firstLine := bytes.SplitN(data, []byte("\n"), 2)[0]
	if bytes.Count(firstLine, []byte("\t")) > bytes.Count(firstLine, []byte(",")) {
		reader.Comma = '\t'
	}
	reader.TrimLeadingSpace = true
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, report, errors.New("channel file needs a header row")
	}
	columns := map[string]int{}
	for i, value := range header {
		key := normalizeColumn(value)
		if _, duplicate := columns[key]; duplicate {
			return nil, report, fmt.Errorf("duplicate channel column %q", value)
		}
		columns[key] = i
	}
	frequencyIndex, ok := firstColumn(columns, "frequencyhz", "frequencymhz", "frequencykhz", "frequency", "freq", "rxfrequency", "receivefrequency", "frequencyoutput", "outputfrequency")
	if !ok {
		return nil, report, errors.New("channel file needs a Frequency column")
	}
	nameIndex, hasName := firstColumn(columns, "name", "alphatag", "channel", "description")
	descriptionIndex, hasDescription := firstColumn(columns, "description")
	agencyIndex, hasAgency := firstColumn(columns, "agencycategory", "agency", "category")
	modeIndex, hasMode := firstColumn(columns, "mode", "modulation")
	channels := []ChannelDefinition{}
	for rowNumber := 2; ; rowNumber++ {
		record, readErr := reader.Read()
		if readErr == io.EOF {
			break
		}
		report.TotalRows++
		if report.TotalRows > maximumChannels {
			return nil, report, fmt.Errorf("channel file exceeds the %s-row limit, including rejected rows; no memories were imported", formatInteger(maximumChannels))
		}
		reject := func(field, reason string) {
			report.RejectedRows++
			report.Issues = append(report.Issues, ChannelImportIssue{rowNumber, field, reason})
		}
		if readErr != nil {
			reject("row", "CSV syntax: "+readErr.Error())
			continue
		}
		if frequencyIndex >= len(record) {
			reject("Frequency", "missing receive frequency")
			continue
		}
		frequency, parseErr := parseImportedFrequencyWithUnit(record[frequencyIndex], normalizeColumn(header[frequencyIndex]))
		if parseErr != nil {
			reject("Frequency", parseErr.Error())
			continue
		}
		name := recordValue(record, nameIndex, hasName)
		if name == "" {
			name = fmt.Sprintf("Channel %d", rowNumber-1)
		}
		description, agency := recordValue(record, descriptionIndex, hasDescription), recordValue(record, agencyIndex, hasAgency)
		displayName := name
		if description != "" && !strings.EqualFold(description, name) {
			displayName += " · " + description
		}
		if agency != "" && strings.HasPrefix(name, "Channel ") {
			displayName = agency + " · " + description
		}
		rawMode := recordValue(record, modeIndex, hasMode)
		mode := normalizeImportedMode(rawMode)
		if !supportedImportedMode(rawMode) {
			reject("Mode", fmt.Sprintf("unsupported receive mode %q; USB/LSB/CW and other modes are not silently converted", rawMode))
			continue
		}
		var decoder *string
		if protocol := normalizeImportedProtocol(rawMode); protocol != "" {
			decoder = &protocol
		}
		fields := map[string]string{}
		for i, key := range header {
			if i < len(record) {
				fields[key] = strings.TrimSpace(record[i])
			}
		}
		skip := ""
		if index, exists := columns["skip"]; exists {
			skip = strings.ToUpper(recordValue(record, index, true))
		}
		if skip != "" && skip != "S" && skip != "P" {
			reject("Skip", "expected blank, S (skip), or P (priority metadata)")
			continue
		}
		enabled := skip != "S" && !strings.EqualFold(rawMode, "P25E")
		if !enabled {
			report.DisabledRows++
		}
		if skip == "P" {
			report.Issues = append(report.Issues, ChannelImportIssue{rowNumber, "Skip", "priority memory retained; priority scanning is not implemented"})
		}
		if toneIndex, exists := columns["tone"]; exists && recordValue(record, toneIndex, true) != "" {
			report.Issues = append(report.Issues, ChannelImportIssue{rowNumber, "Tone", "receive tone fields retained as metadata; monitoring uses carrier squelch, not tone filtering"})
		}
		if strings.EqualFold(rawMode, "P25E") {
			report.Issues = append(report.Issues, ChannelImportIssue{rowNumber, "Mode", "encrypted P25 memory retained disabled; clear-voice decoding is unavailable"})
		}
		bandwidth := 12500.0
		switch mode {
		case "wfm":
			bandwidth = 180000
		case "am":
			bandwidth = 12000
		}
		if strings.EqualFold(rawMode, "FM") {
			bandwidth = 25000
		}
		channels = append(channels, ChannelDefinition{ID: NewID(), Name: truncateText(strings.Trim(displayName, " ·"), 80), FrequencyHz: frequency, BandwidthHz: bandwidth, Mode: mode, Decoder: decoder, Enabled: enabled, Priority: 5, ReceiveFields: fields})
		report.AcceptedRows++
		if len(channels) > maximumChannels {
			return nil, report, fmt.Errorf("channel file contains more than %s accepted memories", formatInteger(maximumChannels))
		}
	}
	if len(channels) == 0 {
		message := "no supported receive memories found"
		if len(report.Issues) > 0 {
			message += fmt.Sprintf("; rejected %d of %d rows; row %d %s: %s", report.RejectedRows, report.TotalRows, report.Issues[0].Row, report.Issues[0].Field, report.Issues[0].Reason)
		}
		return nil, report, errors.New(message)
	}
	return channels, report, nil
}

func supportedImportedMode(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "auto", "am", "air", "wfm", "widefm", "wide fm", "fm", "nfm", "fmn", "fm-n", "narrowfm", "narrow fm", "p25", "p25e", "digital", "dmr", "nxdn", "nxdn48", "nxdn96", "d-star", "dstar", "ysf", "m17":
		return true
	}
	return false
}

func recordValue(record []string, index int, available bool) string {
	if !available || index < 0 || index >= len(record) {
		return ""
	}
	return strings.TrimSpace(record[index])
}

func formatInteger(value int) string {
	text := strconv.Itoa(value)
	for index := len(text) - 3; index > 0; index -= 3 {
		text = text[:index] + "," + text[index:]
	}
	return text
}

func normalizeColumn(value string) string {
	value = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(value, "\ufeff")))
	return strings.NewReplacer(" ", "", "_", "", "-", "", ".", "", "(", "", ")", "").Replace(value)
}

func firstColumn(columns map[string]int, names ...string) (int, bool) {
	for _, name := range names {
		if index, ok := columns[name]; ok {
			return index, true
		}
	}
	return 0, false
}

func parseImportedFrequency(value string) (float64, error) {
	return parseImportedFrequencyWithUnit(value, "")
}
func parseImportedFrequencyWithUnit(value, column string) (float64, error) {
	clean := strings.ToLower(strings.TrimSpace(value))
	unit := ""
	for _, candidate := range []string{"mhz", "khz", "hz"} {
		if strings.HasSuffix(clean, candidate) {
			unit = candidate
			clean = strings.TrimSpace(strings.TrimSuffix(clean, candidate))
			break
		}
	}
	headerUnit := ""
	for _, candidate := range []string{"mhz", "khz", "hz"} {
		if strings.HasSuffix(column, candidate) {
			headerUnit = candidate
			break
		}
	}
	if unit != "" && headerUnit != "" && unit != headerUnit {
		return 0, errors.New("value unit conflicts with the frequency column unit")
	}
	if unit == "" {
		unit = headerUnit
	}
	clean = strings.NewReplacer("_", "", ",", "").Replace(clean)
	frequency, err := strconv.ParseFloat(clean, 64)
	if err != nil {
		return 0, errors.New("invalid receive frequency")
	}
	switch unit {
	case "mhz":
		frequency *= 1e6
	case "khz":
		frequency *= 1e3
	case "hz":
	default:
		if frequency < 1e6 {
			frequency *= 1e6
		}
	}
	if math.IsNaN(frequency) || math.IsInf(frequency, 0) || frequency < 1 || frequency > 6e9 {
		return 0, errors.New("receive frequency must be finite and between 1 Hz and 6 GHz")
	}
	return frequency, nil
}

func normalizeImportedMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "am", "air":
		return "am"
	case "wfm", "widefm", "wide fm":
		return "wfm"
	case "fm", "nfm", "fmn", "fm-n", "narrowfm", "narrow fm":
		return "nfm"
	case "p25", "p25e", "digital", "dmr", "nxdn", "nxdn48", "nxdn96", "d-star", "dstar", "ysf", "m17":
		return "digital"
	default:
		return "auto"
	}
}

func normalizeImportedProtocol(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "p25", "p25e":
		return "P25"
	case "dmr":
		return "DMR"
	case "digital":
		return "dsd-fme"
	case "nxdn48":
		return "NXDN48"
	case "nxdn96":
		return "NXDN96"
	case "nxdn":
		return "NXDN"
	case "d-star", "dstar":
		return "D-STAR"
	case "ysf":
		return "YSF"
	case "m17":
		return "M17"
	}
	return ""
}

func truncateText(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
