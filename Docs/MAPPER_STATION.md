# Mapper station trial

The embedded web interface serves Mapper, saved scan lists and the signal log.
Existing receiver, decoder, evidence and analysis APIs remain available. Use a
separate data and security directory for the trial. Keep the earlier service
and its receiver assignments separate.

## Running a scan

1. Choose a receiver. Enter one frequency or range per line in MHz, for
   example `144-148` and `420-450`. A plan accepts eight disjoint ranges or
   256 individual frequencies, up to 50,000 grid positions.
2. Select a mode, grid spacing and dwell. The preview shows how many captures
   cover the plan and the highest planned sample rate. A wider grid can miss
   signals between steps. A shorter dwell reduces time spent in each window.
3. Save and start one list per physical radio. Open the list to check progress
   for each range. Stop the active list before changing its receiver.
4. Review the log by job, frequency and evidence status. A hit indicates
   measured energy. Adjacent grid positions may represent the same emission.
   Model suggestions need independent confirmation.

| Mode | What happens after a hit |
| --- | --- |
| Fast discovery | Save power and noise measurements, then advance. Up to two strong peaks receive short waveform checks. Audio recording, full decoding and model inference are skipped. |
| Hold on signal | Keep checking the same window until the first detected channel clears or its timer expires. Other active channels cannot extend the timer. |
| Identify and record | Use the evidence and decoder pipeline. Select FT8 with one native HackRF USB dial frequency for timed listening via WSJT-X jt9. |

Hold accepts 1–300 seconds and defaults to 15. A later pass can stop on the
same signal again. Rechecks are separate observations with gaps. A sustained
signal on a one-window list will appear repeatedly. FT8 uses a separate 8 MS/s
path and complete UTC slots. Other decoder profiles need sufficient dwell for
a frame. A receiver can observe one tuned window at a time.

## Build and operating profile

From the repository root on macOS with Go and the Xcode command line tools
installed, build for the host architecture and try simulated receivers first.

```sh
mkdir -p build/station
go -C server build -o ../build/station/gpsdr-mapper .
clang++ -std=c++17 -O3 helpers/soapy_capture/main.cpp -o build/station/gpsdr-soapy
export GPSDR_MAPPER_NATIVE_SCHEDULER=1
export GPSDR_SECURITY_DIR="$PWD/build/station/demo-security"
build/station/gpsdr-mapper -demo -listen 127.0.0.1 -port 18076 -data "$PWD/build/station/demo" -open
```

For RF use, omit `-demo`, use fresh paths and supply the installed drivers
and receive helpers. Leave the service open while scanning. Resume on restart
applies to a saved active job after the service launches again. It does not
power on a computer or start the service at login.

| Environment variable set to 1 | Effect |
| --- | --- |
| GPSDR_STATION_WIDE | For fast and hold with Auto, request 32 MS/s on Tezuka CS8 Pluto and 18 MS/s on HackRF when supported. Recheck sustained delivery on different hosts. |
| GPSDR_STATION_WINDOWS | Reuse gpsdr-soapy version 5 for Tezuka CS8 retunes. Each request starts a fresh receive buffer and discards one settling read. |
| GPSDR_STATION_ROLLOVER | Checkpoint records and jobs before moving the raw journal to a sealed archive. |
| GPSDR_STATION_COMPRESS | With rollover enabled, seal observation logs at 64 MiB and split coverage at 32 MiB, retaining at least 5 MiB live. Verify gzip output against the source before removing the redundant plain copy. |

Archives remain under Data. The live report reads a bounded diagnostic tail.
Failed or interrupted compression can leave ordinary JSONL and temporary files.
Keep backups. There is no automatic deletion of old station archives. The
periodic storage guard stops scanning near 100 GB or with low free space.
Allow extra room for checks, temporary files and snapshots.

The wide detector processes 50% overlapping Hann windows across the full
buffer. It uses a 16,384-point FFT at high rates and merges per-worker peak
power. Each receiver can use up to half of Go's available logical processors,
subject to the number of frames. To enable optional GPU processing on macOS,
build the receiver service with CGO_ENABLED=1 and the metal build tag.

## Acceptance limits

The trial host sustained approximately 31.95 MS/s from Pluto at 32 MS/s in
short Ethernet CS8 tests. HackRF reported zero overruns at 18 MS/s and
overruns at 20 MS/s under simultaneous load. These measurements do not
establish lossless continuity or calibrated response at passband edges.
The planner reserves edge and local noise margins. Host timing includes
tuning, processing and storage delays. Validate long runs, power interruption,
disk exhaustion and receiver reconnection before unattended use.

## Trial evidence, 2026-12-14

With 40 ms dwell and both radios active for approximately 90 seconds, the
130–200 and 400–500 MHz Pluto plan at 25 kHz spacing completed 34 full
passes with 248,489 checks. The 7.0–7.3 MHz HackRF plan at 5 kHz spacing
completed 484 passes with 29,524 checks. Per-range cursors wrap independently.
Checks can include a partial pass and repeated visits. These totals are
neither distinct transmitters nor decoded messages.

A three-second hold on 162.425 MHz released twice and advanced to another
range. Two separate FT8 slots on 7.074 MHz produced 13 decoded messages.
No frames were confirmed during the short ACARS, APRS and ADS-B checks.
Two live observation rollovers each reduced about 67 MB to about 6 MB.
The short runs do not establish round-the-clock reliability.

## Native Mac interface and Metal

Run `Scripts/build_mapper_app.sh` on macOS 13 or later to build the SwiftUI
client. Set `ARCH=x86_64` for an Intel target. The trial client connects to
the existing service at 127.0.0.1 port 8076. It expects the local token in
`~/GP-SDR-runtime/mapper-trial-1214/security` and uses the existing Desktop
station launcher when the server is offline. This client is specific to the
trial layout. Closing it leaves the service running. The Safari toolbar
button opens the authenticated web console. Saved lists are shared.

Build the optional Metal server from the repository root with
`CGO_ENABLED=1 go -C server build -tags metal -o ../build/station/gpsdr-mapper .`.
Set `GPSDR_METAL=1` when launching. The 16,384-point signed IQ path uses up
to two GPU queues. Busy devices, oversized captures, unsupported formats and
initialization failures use the CPU path. Run
`GPSDR_TEST_METAL=1 go -C server test -tags metal ./internal/app -run TestStationMetal -v`
on each target. The Mac Pro's two D500s and the M3 Pro passed the synthetic
comparison. A warm 32 MS/s, 40 ms buffer took about 3.4 ms on the D500
versus 25.9 ms on the Mac Pro CPU in this trial. These are detector timings,
not end-to-end scan rates.

## P25 evidence

In Identify and record, select P25 Phase 1 for a known conventional channel.
The P25 Phase 2 option selects the decoder mode only. Following talkgroup
assignments requires a separate trunking session. The full trunking workspace
is absent from this interface. Decoder availability indicates installation.

The station tests use a local OP25 fixture of five Phase 1 group link-control
records with group 1234 and source 5678. Set GPSDR_TEST_P25_DIBITS to its
one-dibit-per-byte file and GPSDR_HELPERS to the directory containing
dsd-fme. Run `go -C server test ./internal/app -run TestStationP25 -v`.
The fixture is processed in memory without opening a receiver. All five
records were recovered and silence returned zero. The short discovery check
uses sync only as a candidate. Live RF, Phase 2, trunk follow, audio quality
and loss-of-control-channel recovery remain unverified.

## OP25 session monitoring

Open **P25** in the Mac client or **Decoder availability** in the browser to
inspect a running OP25 session. Both views are read-only. Opening either view
does not start a trunking session, assign receivers or change a Mapper plan.

The monitor reads receiver roles and active calls from one response every
750 ms. It tracks the last decoded control message, observed control frequency
changes, losses and recoveries for each configured system. A loss requires
a previous lock and a searching receiver with more than ten seconds since
the last confirmed control decode. Missing telemetry alone does not count
as a loss. The recovery timer starts at the first observed loss. It measures
time until fresh lock evidence reaches the monitor, excluding the initial
ten-second threshold. OP25 handles tuning and reacquisition.

The call tracker keeps site identity across brief gaps, expires unrefreshed
assignments after two seconds and rejects contradictory receiver and network
identifiers. Slot numbers in the UI are one-based. Raw OP25 slots are 0 and 1.
A decoder exit from an old profile cannot stop the replacement profile.

Run `go -C server test ./internal/app -run TestOP25FourHourReplay -v` for a
deterministic replay of 19,200 synthetic telemetry snapshots, including 240
missed polls, 16 outages and two concurrent voice assignments. This tests
metadata handling. It does not exercise RF demodulation, decoded PCM,
actual elapsed uptime or intelligibility.
