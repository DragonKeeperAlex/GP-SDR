package app

import "runtime"

var SourceRevision = "unrecorded"
var SourceManifestSHA256 = "unrecorded"
var SourceID = "unrecorded"

type FeatureScope struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Detail string `json:"detail"`
}

func deliveryStatus() any {
	return struct {
		Version              string         `json:"version"`
		SourceRevision       string         `json:"sourceRevision"`
		SourceManifestSHA256 string         `json:"sourceManifestSHA256"`
		SourceID             string         `json:"sourceID"`
		Toolchain            string         `json:"toolchain"`
		PrimaryTarget        string         `json:"primaryTarget"`
		Features             []FeatureScope `json:"features"`
	}{Version, SourceRevision, SourceManifestSHA256, SourceID, runtime.Version(), "Mac Pro / Intel macOS", featureScope()}
}
func featureScope() []FeatureScope {
	return []FeatureScope{
		{"mac-pro", "Mac Pro receive application", "primary acquisition target", "Receive-only SDR capture, decoding, recording and analysis. Candidate RF and listening acceptance remain open."},
		{"pi", "Raspberry Pi receive application", "software verified", "Receive-only Linux ARM64 support. RF, listening, physical controls and long combined-radio soak remain open."},
		{"analog-tx", "AM/NFM/WFM file and IQ transmission", "retired", "GP-SDR is receive-only. Historical files are preserved."},
		{"relay", "Analog audio/PTT relay", "retired", "GP-SDR is receive-only. Historical settings are preserved."},
		{"advanced-tx", "Microphone, digital modem and image transmission", "retired", "Outside the receive-only product scope."},
		{"digital-fpv", "Digital FPV video", "held", "Digital FPV reception remains outside the supported scope. The analog FPV backend is macOS-only."},
		{"mac-client", "macOS native client", "software fixtures only", "Exact configured origin and trusted main-frame bridge. Signed candidate installation, publisher setup and interactive acceptance remain open."},
		{"mobile", "Android and iPad/iOS prototypes", "held", "Preserved source only. No supported mobile release or hardware acceptance."},
		{"themes", "Custom pages, themes and tiles", "held", "Optional future design work; not part of readiness completion."},
	}
}
