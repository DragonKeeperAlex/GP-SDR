package app

import (
	"sort"
	"time"
)

// P25ControlHealth counts observed lock transitions in the current decoder
// session. Missing telemetry is not proof of RF loss. A lone receiver can
// legitimately leave control to follow a voice assignment.
type P25ControlHealth struct {
	System              string     `json:"system"`
	State               string     `json:"state"`
	LastLockedHz        float64    `json:"lastLockedHz,omitempty"`
	LastDecodedAt       *time.Time `json:"lastDecodedAt,omitempty"`
	Losses              int        `json:"losses"`
	Recoveries          int        `json:"recoveries"`
	FrequencyChanges    int        `json:"frequencyChanges"`
	LastRecoverySeconds float64    `json:"lastRecoverySeconds,omitempty"`
	lostAt              time.Time
}

// Only the monitor advances counters. Refreshes from the desktop and
// browser read snapshots without changing the measured outage duration.
func (m *OP25Manager) controlHealthLocked(status *P25Status, now time.Time, advance bool) {
	if advance {
		if m.controlHealth == nil {
			m.controlHealth = make(map[string]P25ControlHealth)
		}
		grouped := make(map[string][]P25ReceiverStatus)
		for _, r := range status.Receivers {
			grouped[r.System] = append(grouped[r.System], r)
		}
		for system, receivers := range grouped {
			h := m.controlHealth[system]
			h.System = system
			var lock *P25ReceiverStatus
			searching, voice, missing := false, false, false
			for i := range receivers {
				r := &receivers[i]
				switch r.State {
				case "control_locked":
					if r.LastControlAt != nil && (lock == nil || r.LastControlAt.After(*lock.LastControlAt)) {
						lock = r
					}
				case "searching":
					searching = true
				case "following", "encrypted":
					voice = true
				case "telemetry_unavailable":
					missing = true
				}
			}
			switch {
			case lock != nil && (h.LastDecodedAt == nil || lock.LastControlAt.After(*h.LastDecodedAt) || (lock.LastControlAt.Equal(*h.LastDecodedAt) && h.lostAt.IsZero() && lock.FrequencyHz == h.LastLockedHz)):
				if h.LastLockedHz != 0 && lock.FrequencyHz != h.LastLockedHz {
					h.FrequencyChanges++
				}
				if !h.lostAt.IsZero() {
					h.Recoveries++
					h.LastRecoverySeconds = now.Sub(h.lostAt).Seconds()
					h.lostAt = time.Time{}
				}
				h.LastLockedHz = lock.FrequencyHz
				h.LastDecodedAt = lock.LastControlAt
				h.State = "locked"
			case missing || lock != nil:
				h.State = "unknown"
			case searching:
				h.State = "searching"
				if h.LastDecodedAt != nil && now.Sub(*h.LastDecodedAt) > 10*time.Second {
					if h.lostAt.IsZero() {
						h.Losses++
						h.lostAt = now
					}
					h.State = "reacquiring"
				}
			case voice:
				h.State = "following"
			default:
				h.State = "idle"
			}
			m.controlHealth[system] = h
		}
	}
	for _, h := range m.controlHealth {
		if h.LastDecodedAt != nil {
			at := *h.LastDecodedAt
			h.LastDecodedAt = &at
		}
		status.ControlHealth = append(status.ControlHealth, h)
	}
	sort.Slice(status.ControlHealth, func(i, j int) bool { return status.ControlHealth[i].System < status.ControlHealth[j].System })
}
