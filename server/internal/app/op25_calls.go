package app

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"time"
)

// Control-channel metadata is not a voice call. Only active, unencrypted
// channel_update entries are promoted, and stale transport state expires.
func (m *OP25Manager) readOP25Calls() []P25ActiveCall {
	_, calls := m.op25Snapshot(true, readOP25Updates)
	return calls
}

func (m *OP25Manager) op25CallsLocked(updates []map[string]json.RawMessage, now time.Time) []P25ActiveCall {
	next := mergeOP25Calls(m.op25Calls, updates, now)
	systems := latestOP25Systems(updates, m.sessionStart, now)
	result := make([]P25ActiveCall, 0, len(next))
	for index, call := range next {
		if len(m.op25Receivers) > 0 {
			matched := false
			for _, receiver := range m.op25Receivers {
				if receiver.StreamIndex == index && receiver.System == call.Grant.System {
					call.DeviceSerial = receiver.DeviceID
					matched = true
					break
				}
			}
			if !matched {
				delete(next, index)
				continue
			}
		}
		if m.profile != nil {
			system, ok := p25SystemEntry(*m.profile, call.Grant.System)
			if !ok {
				delete(next, index)
				continue
			}
			if call.Identity.ProfileSystemID == "" {
				call.Identity = p25ConfiguredIdentity(system)
			}
			facts, found := systems[system.Name]
			if found && facts.Last > 0 && now.Sub(time.Unix(0, int64(facts.Last*1e9))) <= 5*time.Second {
				configured := p25ConfiguredIdentity(system)
				if configured.NAC != 0 && facts.NAC != 0 && facts.NAC != configured.NAC {
					delete(next, index)
					continue
				}
				// Missing data never erases an identity already associated with this
				// assignment. A positive site change starts a distinct recording.
				identity := configured
				if facts.NAC != 0 {
					identity.NAC = facts.NAC
				}
				identity.WACN, identity.SystemID, identity.RFSS, identity.Site = facts.WACN, facts.SystemID, facts.RFSS, facts.Site
				if conflictingOP25Identity(call.Identity, identity) {
					call.StartedAt = now
					call.Identity = identity
				} else {
					if identity.NAC != 0 {
						call.Identity.NAC = identity.NAC
					}
					if identity.WACN != nil {
						call.Identity.WACN = identity.WACN
					}
					if identity.SystemID != nil {
						call.Identity.SystemID = identity.SystemID
					}
					if identity.RFSS != nil {
						call.Identity.RFSS = identity.RFSS
					}
					if identity.Site != nil {
						call.Identity.Site = identity.Site
					}
				}
			}
		}
		next[index] = call
		result = append(result, call)
	}
	m.op25Calls = next
	sort.Slice(result, func(i, j int) bool { return result[i].StreamIndex < result[j].StreamIndex })
	return result
}

func conflictingOP25Identity(a, b P25CallIdentity) bool {
	return a.NAC != 0 && b.NAC != 0 && a.NAC != b.NAC ||
		a.WACN != nil && b.WACN != nil && *a.WACN != *b.WACN ||
		a.SystemID != nil && b.SystemID != nil && *a.SystemID != *b.SystemID ||
		a.RFSS != nil && b.RFSS != nil && *a.RFSS != *b.RFSS ||
		a.Site != nil && b.Site != nil && *a.Site != *b.Site
}

func mergeOP25Calls(previous map[int]P25ActiveCall, updates []map[string]json.RawMessage, now time.Time) map[int]P25ActiveCall {
	result := make(map[int]P25ActiveCall)
	for index, call := range previous {
		if !now.Before(call.LastHeardAt) && now.Sub(call.LastHeardAt) < 2*time.Second {
			result[index] = call
		}
	}
	for _, update := range updates {
		var kind string
		_ = json.Unmarshal(update["json_type"], &kind)
		if kind != "channel_update" {
			continue
		}
		for key, raw := range update {
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 {
				continue
			}
			var channel op25ReceiverEvidence
			if json.Unmarshal(raw, &channel) != nil || !channel.voiceAssignment() || channel.Encrypted != 0 {
				delete(result, index)
				continue
			}
			call := P25ActiveCall{StreamIndex: index, TDMASlot: channel.Slot, Grant: p25GrantState{System: channel.System, Protocol: "P25 Phase 1", GroupID: *channel.Group, SourceID: channel.Source, FrequencyHz: uint32(channel.Freq), Emergency: channel.Emergency != 0}, StartedAt: now, LastHeardAt: now, Following: true}
			if channel.Slot != nil {
				call.Grant.Protocol = "P25 Phase 2"
			}
			call.lastKnownSource = channel.Source
			if old, ok := result[index]; ok && sameOP25Assignment(old, call) {
				if channel.Source == 0 {
					call.lastKnownSource = old.lastKnownSource
				}
				call.StartedAt = old.StartedAt
				call.Identity = old.Identity
			}
			call.Talkgroup = &P25TalkgroupState{ID: *channel.Group, AlphaTag: channel.Tag, Scan: true, Discovered: true}
			result[index] = call
		}
	}
	return result
}

func sameOP25Assignment(old, current P25ActiveCall) bool {
	source := old.lastKnownSource
	if source == 0 {
		source = old.Grant.SourceID
	}
	return old.Grant.GroupID == current.Grant.GroupID &&
		old.Grant.System == current.Grant.System &&
		old.Grant.FrequencyHz == current.Grant.FrequencyHz &&
		sameP25Slot(old.TDMASlot, current.TDMASlot) &&
		(source == 0 || current.Grant.SourceID == 0 || source == current.Grant.SourceID)
}

func sameP25Slot(left, right *int) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}

func (c op25ReceiverEvidence) voiceAssignment() bool {
	return c.Tag != "Idle" && c.Tag != "Control Channel" && c.System != "" && c.Group != nil && *c.Group > 0 && *c.Group <= 65535 && c.HoldGroup == 0 && c.Freq > 0 && c.Freq <= math.MaxUint32 && c.Freq == math.Trunc(c.Freq) && (c.Slot == nil || *c.Slot == 0 || *c.Slot == 1)
}
