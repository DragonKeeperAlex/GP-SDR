package app

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"testing"
	"time"
)

func TestOP25MonitorReplay(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	m := &OP25Manager{command: &exec.Cmd{Path: "fixture"}, engine: "OP25", sessionStart: now.Add(-time.Minute),
		profile:       &ScanProfile{P25Systems: []P25SystemConfig{{Name: "site", ID: "test", Enabled: true, NAC: "293"}}},
		op25Receivers: []P25ReceiverStatus{{DeviceID: "first", System: "site", StreamIndex: 0}, {DeviceID: "second", System: "site", StreamIndex: 1}}}
	updates := sessionUpdates(t, fmt.Sprintf(`[
 {"json_type":"trunk_update","0":{"system":"site","network_active":1,"rxchan":145000000,"last_tsbk":%d,"stid":3,"nac":659}},
 {"json_type":"trunk_update","0":{"system":"site","network_active":1,"rxchan":146000000,"last_tsbk":%d,"stid":5,"nac":659}},
 {"json_type":"channel_update","0":{"system":"site","tag":"Control Channel","freq":145000000},"1":{"system":"site","tag":"Voice","freq":145100000,"tdma":0,"tgid":19,"srcaddr":42,"encrypted":0}}
 ]`, now.Unix(), now.Unix()-3))
	reads := 0
	status, calls := m.op25Snapshot(true, func() []map[string]json.RawMessage {
		reads++
		return updates
	})
	if reads != 1 || status.Reception != "locked" || len(status.ControlHealth) != 1 || status.ControlHealth[0].State != "locked" || len(calls) != 1 || calls[0].DeviceSerial != "second" || calls[0].Identity.Site == nil || *calls[0].Identity.Site != 3 {
		t.Fatal(reads, status, calls)
	}
	key := p25CallKey(calls[0])
	at := calls[0].LastHeardAt
	for _, reply := range [][]map[string]json.RawMessage{nil, updates[2:]} {
		kept := m.op25CallsLocked(reply, at.Add(time.Second))
		if len(kept) != 1 || p25CallKey(kept[0]) != key {
			t.Fatal("missing system row split a call", kept)
		}
	}
	changed := sessionUpdates(t, fmt.Sprintf(`[{"json_type":"trunk_update","0":{"system":"site","nac":659,"stid":4,"last_tsbk":%d}}]`, now.Unix()+1))
	next := m.op25CallsLocked(append(changed, updates[2]), at.Add(1500*time.Millisecond))
	if len(next) != 1 || p25CallKey(next[0]) == key || !next[0].StartedAt.After(at) {
		t.Fatal("site change merged calls", next)
	}
	foreign := sessionUpdates(t, fmt.Sprintf(`[{"json_type":"trunk_update","0":{"system":"site","nac":660,"last_tsbk":%d}}]`, now.Unix()+2))
	if len(m.op25CallsLocked(append(foreign, updates[2]), at.Add(2*time.Second))) != 0 {
		t.Fatal("wrong NAC retained")
	}
	// An old poll cannot update a new child or require the process lock during I/O.
	status, calls = m.op25Snapshot(true, func() []map[string]json.RawMessage {
		m.mu.Lock()
		m.command = &exec.Cmd{Path: "replacement"}
		m.mu.Unlock()
		return updates
	})
	if status.State != "transition" || len(calls) > 0 {
		t.Fatal(status, calls)
	}
}

func TestOP25ControlRecovery(t *testing.T) {
	start := time.Unix(2000, 0)
	m := &OP25Manager{}
	sample := func(second int, state string, decoded int, hz float64, losses, recoveries, changes int, want string) {
		t.Helper()
		at := start.Add(time.Duration(decoded) * time.Second)
		status := P25Status{Receivers: []P25ReceiverStatus{{System: "test", State: state, LastControlAt: &at, FrequencyHz: hz}}}
		m.controlHealthLocked(&status, start.Add(time.Duration(second)*time.Second), true)
		h := status.ControlHealth[0]
		if h.State != want || h.Losses != losses || h.Recoveries != recoveries || h.FrequencyChanges != changes {
			t.Fatalf("at %d: %+v", second, h)
		}
		if recoveries == 1 && h.LastRecoverySeconds != 4 {
			t.Fatal(h)
		}
	}
	sample(0, "searching", 0, 0, 0, 0, 0, "searching")
	sample(1, "control_locked", 1, 145e6, 0, 0, 0, "locked")
	sample(12, "following", 0, 0, 0, 0, 0, "following")
	sample(13, "telemetry_unavailable", 0, 0, 0, 0, 0, "unknown")
	sample(14, "control_locked", 14, 145e6, 0, 0, 0, "locked")
	sample(25, "searching", 0, 0, 1, 0, 0, "reacquiring")
	sample(26, "searching", 0, 0, 1, 0, 0, "reacquiring")
	sample(27, "control_locked", 14, 145e6, 1, 0, 0, "unknown")
	sample(29, "control_locked", 29, 146e6, 1, 1, 1, "locked")
	sample(30, "control_locked", 29, 146e6, 1, 1, 1, "locked")
	sample(31, "control_locked", 31, 147e6, 1, 1, 2, "locked")
	m.stopProcess()
	if len(m.controlHealth) != 0 {
		t.Fatal("history leaked into next session")
	}
}

func TestOP25AssignmentBoundaries(t *testing.T) {
	now := time.Now()
	active := sessionUpdates(t, `[{"json_type":"channel_update","0":{"system":"test","freq":145000000,"tgid":1,"tdma":0,"encrypted":0}}]`)
	calls := mergeOP25Calls(nil, active, now)
	if len(calls) != 1 {
		t.Fatal(calls)
	}
	for _, extra := range []string{`"tdma":2`, `"tdma":-1`, `"encrypted":true`, `"encrypted":1`, `"freq":8000000000`, `"tgid":99999`, `"hold_tgid":1`} {
		updates := sessionUpdates(t, `[{"json_type":"channel_update","0":{"system":"test","freq":145000000,"tgid":1,`+extra+`}}]`)
		if len(mergeOP25Calls(calls, updates, now.Add(time.Second))) != 0 {
			t.Fatal("stale call retained", extra)
		}
	}
	idle := sessionUpdates(t, `[{"json_type":"channel_update","0":{"tag":"Idle"}}]`)
	next := mergeOP25Calls(calls, append(idle, active...), now.Add(time.Second))
	if next[0].StartedAt.Equal(now) {
		t.Fatal("idle boundary ignored")
	}
}

func TestOP25UnknownSourceDoesNotBridgeSpeakers(t *testing.T) {
	start := time.Now()
	var calls map[int]P25ActiveCall
	for i, src := range []int{100, 0, 0, 200} {
		reply := sessionUpdates(t, fmt.Sprintf(`[{"json_type":"channel_update","0":{"system":"site","freq":145000000,"tgid":1,"srcaddr":%d}}]`, src))
		calls = mergeOP25Calls(calls, reply, start.Add(time.Duration(i)*time.Second))
		if calls[0].Grant.SourceID != uint32(src) || calls[0].StartedAt.Equal(start) != (i < 3) {
			t.Fatal(i, calls)
		}
	}
}

func TestP25LateFailureCannotStopNewSession(t *testing.T) {
	old, current := make(chan struct{}), make(chan struct{})
	r := &Runtime{stop: current, running: true}
	r.stopFailedP25Session(old, "old decoder")
	if r.stop != current || !r.running {
		t.Fatal("old exit stopped the new session")
	}
}

// Four hours of simulated 750 ms monitor ticks. A control receiver and
// two independent voice streams share the system. Drop one telemetry poll
// every minute, then force a real lock loss every fifteen minutes.
func TestOP25FourHourReplay(t *testing.T) {
	start := time.Unix(1700000000, 0)
	m := &OP25Manager{sessionStart: start, op25Receivers: []P25ReceiverStatus{
		{StreamIndex: 0, System: "site", DeviceID: "control"},
		{StreamIndex: 1, System: "site", DeviceID: "left"},
		{StreamIndex: 2, System: "site", DeviceID: "right"},
	}, profile: &ScanProfile{P25Systems: []P25SystemConfig{{ID: "fixture", Name: "site", Enabled: true}}}}
	var lastKeys [2]string
	var lastControl time.Time
	var health P25ControlHealth
	const period = 1200
	for tick := 0; tick < 16*period; tick++ {
		now := start.Add(time.Duration(tick) * 750 * time.Millisecond)
		if tick%period < 600 || tick%period >= 620 {
			lastControl = now
		}
		hz := 145000000 + ((tick+period-620)/period)%2*100000
		var updates []map[string]json.RawMessage
		if tick%80 != 40 {
			updates = sessionUpdates(t, fmt.Sprintf(`[
 {"json_type":"trunk_update","0":{"system":"site","network_active":1,"rxchan":%d,"last_tsbk":%.3f,"stid":3,"nac":659}},
 {"json_type":"channel_update","0":{"system":"site","tag":"Control Channel","freq":%d},
 "1":{"system":"site","tgid":15,"srcaddr":%d,"freq":145200000,"tdma":0,"encrypted":0},
 "2":{"system":"site","tgid":15,"srcaddr":200,"freq":145200000,"tdma":1,"encrypted":0}}]`, hz, float64(lastControl.UnixMilli())/1000, hz, 100+(tick/80)%2))
		}
		status := P25Status{Receivers: projectOP25Session(m.op25Receivers, updates, start, now)}
		m.controlHealthLocked(&status, now, true)
		health = status.ControlHealth[0]
		calls := m.op25CallsLocked(updates, now)
		if len(calls) != 2 || calls[0].DeviceSerial != "left" || calls[1].DeviceSerial != "right" {
			t.Fatal(tick, calls)
		}
		for i, call := range calls {
			key := p25CallKey(call)
			changed := tick == 0 || (i == 0 && tick%80 == 0)
			if (key != lastKeys[i]) != changed {
				t.Fatalf("tick %d stream %d unexpected call boundary", tick, i)
			}
			lastKeys[i] = key
		}
	}
	if health.State != "locked" || health.Losses != 16 || health.Recoveries != 16 || health.FrequencyChanges != 16 {
		t.Fatalf("unexpected recovery totals %+v", health)
	}
}
