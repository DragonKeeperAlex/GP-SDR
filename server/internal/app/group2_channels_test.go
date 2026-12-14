package app

import (
	"encoding/csv"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGroup2ExplicitFrequencyUnitsAndRowOutcomes(t *testing.T) {
	for _, c := range []struct {
		header, value string
		want          float64
	}{{"FrequencyHz", "700000", 700000}, {"Frequency", "700000 Hz", 700000}, {"FrequencyMHz", ".7", 700000}, {"Frequency (kHz)", "700", 700000}, {"Frequency", "146.520 MHz", 146520000}, {"FrequencyHz", "162550000", 162550000}} {
		channels, report, err := parseChannelCSVReport([]byte(c.header+",Name\n"+c.value+",test\n"), 5000)
		if err != nil || len(channels) != 1 || channels[0].FrequencyHz != c.want || report.RejectedRows != 0 {
			t.Fatalf("%+v => %+v %+v %v", c, channels, report, err)
		}
	}
	store, _ := NewProfileStore(t.TempDir())
	p, err := store.ImportChannelCSV("mixed.csv", []byte("Frequency,Name,Mode\n146.52,valid,NFM\nNaN,bad,NFM\nInf,bad,NFM\n7000,bad,NFM\n118.1,wrong,USB\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Channels) != 1 || p.ImportReport.AcceptedRows != 1 || p.ImportReport.RejectedRows != 4 || len(p.ImportReport.Issues) != 4 {
		t.Fatalf("outcomes lost: %+v", p.ImportReport)
	}
	for _, issue := range p.ImportReport.Issues {
		if issue.Row < 3 || issue.Field == "" || issue.Reason == "" {
			t.Fatal("missing row-specific reason")
		}
	}
	before := len(store.All())
	if _, err := store.ImportChannelCSV("invalid.csv", []byte("FrequencyHz,Mode\nNaN,NFM\n")); err == nil {
		t.Fatal("all-invalid import accepted")
	}
	if len(store.All()) != before {
		t.Fatal("invalid import mutated profiles")
	}
}
func TestGroup2ReceiveMemorySemanticsAndPersistence(t *testing.T) {
	store, _ := NewProfileStore(t.TempDir())
	input := []byte("Location,Name,Frequency,Mode,Skip,Tone,cToneFreq,Comment\n1,Same,146.520,NFM,,TSQL,88.5,first\n2,Same,146.520,NFM,,TSQL,100.0,second\n3,Skipped,146.520,FM,S,,,disabled\n4,Sideband,14.2,LSB,,,,unsupported\n")
	p, err := store.ImportChannelCSV("memories.csv", input)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Channels) != 3 || p.Channels[2].Enabled || p.Channels[0].ID == p.Channels[1].ID || p.ImportReport.RejectedRows != 1 || p.ImportReport.DisabledRows != 1 {
		t.Fatal("memory meaning changed")
	}
	reopened, _ := NewProfileStore(store.dir)
	got, _ := reopened.Get(p.ID)
	if got.Channels[0].ReceiveFields["cToneFreq"] != "88.5" || got.Channels[1].ReceiveFields["cToneFreq"] != "100.0" || got.Channels[2].ReceiveFields["Skip"] != "S" {
		t.Fatal("receive metadata lost after reopen")
	}
	if got.ImportReport != nil {
		t.Fatal("unbounded row report persisted into every profile")
	}
}

func TestGroup2RejectedRowsCannotBypassImportLimit(t *testing.T) {
	_, report, err := parseChannelCSVReport([]byte("Frequency,Mode\nNaN,NFM\nNaN,NFM\nNaN,NFM\n"), 2)
	if err == nil || !strings.Contains(err.Error(), "including rejected rows") || len(report.Issues) > 2 {
		t.Fatalf("unbounded rejection report: %+v %v", report, err)
	}
}

func TestGroup2DigitalImportKeepsOperationalDecoder(t *testing.T) {
	channels, report, err := parseChannelCSVReport([]byte("Frequency,Mode\n450,Digital\n451,NXDN48\n452,NXDN96\n453,P25\n454,DMR\n"), 5000)
	if err != nil || report.AcceptedRows != 5 || report.RejectedRows != 0 {
		t.Fatalf("digital import: %+v %v", report, err)
	}
	if len(surveyTargets(ScanProfile{Channels: channels})) != 5 {
		t.Fatal("accepted digital memories cannot be monitored")
	}
	for i, flag := range []string{"-fa", "-fi", "-fn", "-ft", "-fs"} {
		if channels[i].Decoder == nil || canonicalDecoderID(*channels[i].Decoder) != "dsd-fme" || dsdModeFlag(digitalVoiceDecoderHint(*channels[i].Decoder, "DIGITAL", "Digital voice candidate")) != flag {
			t.Fatalf("digital subtype changed at row %d: %+v", i+2, channels[i])
		}
	}
}
func TestGroup2CHIRPExportRepresentsModesAndEscapesText(t *testing.T) {
	m := &MapperManager{records: map[string]MapperFrequencyRecord{}}
	for index, mode := range []string{"AM", "FM", "NFM", "WFM", "P25", "NFM", "USB"} {
		record := MapperFrequencyRecord{Name: "=1+1", FrequencyHz: 118100000 + float64(index)*1e6, Modulation: mode, IdentificationVerified: true}
		if index == 5 {
			record.ProtocolName = "DMR"
		}
		m.records[mode+string(rune(index))] = record
	}
	data, n, err := m.CHIRPCSV()
	if err != nil || n != 4 {
		t.Fatalf("export %d %v", n, err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(data))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string]int{}
	for i, key := range rows[0] {
		columns[key] = i
	}
	if _, exists := columns["Power"]; exists {
		t.Fatal("invalid empty Power column exported")
	}
	for i, row := range rows[1:] {
		if row[columns["Duplex"]] != "off" || row[columns["CrossMode"]] != "Tone->Tone" || row[columns["Name"]] != "'=1+1" {
			t.Fatal("CSV meaning or safety lost", row)
		}
		if row[columns["Mode"]] != []string{"AM", "FM", "NFM", "WFM"}[i] {
			t.Fatal("mode relabeled")
		}
	}
	preview := m.CHIRPPreview()
	if preview.Exportable != 4 || len(preview.Excluded) != 3 {
		t.Fatal("excluded memories were not explained")
	}
	for _, value := range []string{"=1+1", " +1", "\t@SUM(1,1)", "\ufeff=1+1", "-1"} {
		if !strings.HasPrefix(safeSpreadsheetText(value), "'") {
			t.Fatalf("formula-leading text not neutralized: %q", value)
		}
	}
	if output := os.Getenv("GPSDR_GROUP2_CSV_OUTPUT"); output != "" {
		if err := os.WriteFile(output, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}
func TestGroup2ProtectedLocalCredentialSetup(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "security")
	t.Setenv("GPSDR_SECURITY_DIR", directory)
	token, err := LoadLocalAccess(t.TempDir(), 8073)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadLocalAccess(t.TempDir(), 8073)
	if err != nil || token != again {
		t.Fatal("local credential did not survive restart")
	}
	for _, name := range []string{"local-token", "bootstrap.html", "bootstrap-kiosk.html"} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatal("local credential file is not private", name, err)
		}
	}
	if _, err := LoadLocalAccess(filepath.Dir(directory), 8073); err == nil {
		t.Fatal("credentials allowed under recordings root")
	}
}
func TestGroup2PiRadioReferenceCredentialLifecycle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Pi credential backend is exercised on native Linux")
	}
	directory := t.TempDir()
	t.Setenv("GPSDR_SECURITY_DIR", directory)
	for _, name := range []string{"GPSDR_RR_USERNAME", "GPSDR_RR_PASSWORD", "GPSDR_RR_APP_KEY"} {
		t.Setenv(name, "")
	}
	input := RadioReferenceCredentialUpdate{Username: "dummy-user", Password: "dummy-password-never-real", AppKey: "dummy-key"}
	if err := saveRadioReferenceCredentials(input); err != nil {
		t.Fatal(err)
	}
	loaded := loadRadioReferenceCredentials()
	if loaded != input {
		t.Fatal("credential restart readback failed")
	}
	status := newRadioReferenceClient().Status()
	if status.State != "ready" || !status.CanManage || strings.Contains(status.AccountHint, input.Username) {
		t.Fatalf("credential state not redacted: %+v", status)
	}
	if err := clearRadioReferenceCredentials(); err != nil {
		t.Fatal(err)
	}
	if loadRadioReferenceCredentials().Password != "" {
		t.Fatal("credential deletion failed")
	}
	os.WriteFile(filepath.Join(directory, "radioreference.json"), []byte("broken"), 0600)
	if newRadioReferenceClient().Status().State != "error" {
		t.Fatal("corrupt credential file concealed")
	}
	before, _ := os.ReadFile(filepath.Join(directory, "radioreference.json"))
	if string(before) != "broken" {
		t.Fatal("corrupt credentials overwritten")
	}
}

func TestGroup2EnvironmentCredentialsCannotReportFalseMaintenance(t *testing.T) {
	t.Setenv("GPSDR_RR_USERNAME", "dummy-service-user")
	t.Setenv("GPSDR_RR_PASSWORD", "dummy-service-password")
	t.Setenv("GPSDR_RR_APP_KEY", "dummy-service-key")
	t.Setenv("GPSDR_SECURITY_DIR", t.TempDir())
	if newRadioReferenceClient().Status().CanManage {
		t.Fatal("environment credentials advertised as editable")
	}
	if saveRadioReferenceCredentials(RadioReferenceCredentialUpdate{Username: "other", Password: "dummy", AppKey: "dummy"}) == nil || clearRadioReferenceCredentials() == nil {
		t.Fatal("service credentials reported successful file maintenance")
	}
	if loadRadioReferenceCredentials().Username != "dummy-service-user" {
		t.Fatal("service credentials changed")
	}
}
