package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ProfileSystemID names the configured system/site entry. RFSS/Site and network
// IDs are decoder observations when present; absence must never become site 0.
type P25CallIdentity struct {
	ProfileSystemID string  `json:"profileSystemID,omitempty"`
	WACN            *uint32 `json:"wacn,omitempty"`
	SystemID        *uint32 `json:"systemID,omitempty"`
	RFSS            *int    `json:"rfss,omitempty"`
	Site            *int    `json:"site,omitempty"`
	NAC             uint16  `json:"nac,omitempty"`
}

func p25SystemEntry(profile ScanProfile, name string) (P25SystemConfig, bool) {
	var found P25SystemConfig
	count := 0
	for _, s := range enabledP25Systems(profile) {
		if name == s.Name || name == s.ID {
			found = s
			count++
		}
	}
	if count == 1 {
		return found, true
	}
	if count == 0 && name == "" && len(enabledP25Systems(profile)) == 1 {
		return enabledP25Systems(profile)[0], true
	}
	return P25SystemConfig{}, false
}
func p25ScopedMixerID(profile ScanProfile, key string, id uint32) string {
	if len(enabledP25Systems(profile)) <= 1 {
		return p25MixerID(id)
	}
	return fmt.Sprintf("p25s:%s:%d", base64.RawURLEncoding.EncodeToString([]byte(key)), id)
}
func p25ConfiguredIdentity(s P25SystemConfig) P25CallIdentity {
	i := P25CallIdentity{ProfileSystemID: s.ID}
	if n, e := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(s.NAC), "0x"), 16, 16); e == nil && n <= 0xfff && n != 0xf7e {
		i.NAC = uint16(n)
	}
	return i
}
func p25AttributionKey(call P25ActiveCall) string {
	data, _ := json.Marshal(call.Identity)
	return string(data)
}

type P25Capacity struct {
	ReceiverChannels        int    `json:"receiverChannels"`
	ConfiguredSystems       int    `json:"configuredSystems"`
	ControlCoverageChannels int    `json:"controlCoverageChannels"`
	VoiceOutputsWithControl int    `json:"voiceOutputsWithControl"`
	Note                    string `json:"note"`
}

func p25Capacity(receivers, systems int) P25Capacity {
	return P25Capacity{ReceiverChannels: receivers, ConfiguredSystems: systems, ControlCoverageChannels: min(receivers, systems), VoiceOutputsWithControl: max(0, receivers-systems), Note: "One decoder output per configured receiver. Keeping one control receiver per system leaves the stated voice-output budget; OP25 assigns actual roles. A shared control/voice receiver has control gaps. Phase 2 slots do not double this adapter's outputs. This is a configuration budget, not RF-proven simultaneous-call capacity."}
}
