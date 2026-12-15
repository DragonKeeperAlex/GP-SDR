# Mac Pro Mapper station validation

December 14, 2026 · codex/mapper-station · base 7144ef6

## Receiver trial

A separate loopback listener and fresh data directory ran a 90-second sweep
with the existing saved range settings. The main service stayed idle.
Discovery used 40 ms windows. Host request intervals include tuning and
processing. They do not measure sample continuity.

| Receiver and range | Rate | Checks | Active checks | Median revisit |
|---|---:|---:|---:|---:|
| HackRF a447, 3–30 MHz | 18 MS/s | 1,083,194 | 2,670 | 0.443–0.445 s |
| Pluto, 144–148 MHz | 32 MS/s | 38,520 | 302 | 0.658 s |
| Pluto, 420–450 MHz | 32 MS/s | 160,605 | 488 | 1.312–1.338 s |

654 windows evaluated. Both receivers cancelled the open window at stop.
410 AM and 234 narrow FM hints are unverified. A separate timed 7.074 MHz
USB slot on HackRF returned eight FT8 messages and a 15-second WAV.
Phase 1 P25 replay through DSD-FME produced the five expected link control
records and no records on silence. Live control lock, voice and recovery
remain unverified.

## Detector and recovery

Wide fast and hold scans reserve tuning room at 16 MS/s and above.
When a target is near DC and the passband permits, alternate passes move
the center by 50 kHz. Both HF windows and the lower 70 cm window shifted
in the trial. Windows with the center outside the target grid stayed fixed.
The wide FFT limits an isolated DC peak and its immediate Hann neighbors
to the higher nearby shoulder. This can attenuate a real carrier at DC.
Check off-center visits before drawing conclusions about occupancy.

Each window with at least 32 channels learns its own median noise level
over 12 visits. Four consecutive readings at least 12 dB below baseline
trigger a warning. A warm Pluto helper closes once per episode and
reopens on demand. There is a five-minute cooldown across windows.
Three readings within 6 dB of baseline or higher clear the warning.
A changed RF environment can also trigger it. No physical fault was
induced. The warnings and reset counter appear in the Mac and web clients.

## Storage safeguards

The existing 100 GB station stop and reserve of 10% of capacity capped
at 30 GB remain. GPSDR_STATION_RESERVE_BYTES adds a minimum free-space
floor (8 GiB by default). GPSDR_STATION_QUOTA_BYTES sets an optional
additional stop threshold for the active and sealed observation and
coverage journals, including gzip files. Zero disables this extra quota.
The trial used 1,500,000,000 bytes. The guard never deletes history.
It checks free space approximately every five seconds and refreshes
journal totals on demand every 30 seconds. Concurrent writers can
overshoot the threshold between checks. Above 250,000 directory entries
the quota check fails closed. A final refactor consolidated filesystem
checks after the trial and passed offline tests. This is not rolling
retention. Verify archive offload and recovery before unattended use.

## Compute and next tests

Both D500 devices initialized. Two benchmark rounds with 256 channels
and synthetic 40 ms samples measured 11.5–11.7 ms CPU versus 1.82–1.85 ms
Metal at 18 MS/s and 19.6–20.2 ms versus 2.76–2.86 ms at 32 MS/s.
These timings cover FFT and level extraction only. After the DC filter
change, repeat correctness checks passed with maximum differences below
0.00003 dB on the second noisy fixture. From server on a Metal Mac run

```sh
GPSDR_TEST_METAL=1 go test -tags metal ./internal/app -run '^TestStation(Metal|FFTBenchCorrectness)$' -bench '^BenchmarkStationWideFFT$' -benchmem -count=2 -v
```

Next run a bounded eight-hour trial with an independent stop deadline,
per-run logs, free-space monitoring and a clean stop check. Verify recovery
against measured RF, test archived-data restoration and validate P25 on a
known live source. Restore waterfalls and band monitors after these checks
using the same samples as the scanner to avoid receiver contention.

## December 15 follow-up

The Mac Pro could reach the Pluto by IP even when an unattended launch
missed the board. With GPSDR_PLUTO_DRIVER=tezuka and GPSDR_PLUTO_URI
pointing to its Ethernet address, use one direct probe, require a valid
serial and receive channel, and keep unrelated Soapy devices. This option
targets one pinned board. It cannot restore a lost network connection.

A detached diagnostic run lost Pluto after its SSH session ended. Its
runner stopped the other receiver and logged the failed result separately.
The replacement eight-hour run began at 00:14:26 PST in local Terminal,
using the direct probe on top of 5f9801b, the existing level-1 compressor,
a 40 GB journal stop threshold and an isolated loopback listener. No
completion claim. Do not close the test window or start a competing scan.

Scripts/mapper_soak_report.py reads an isolated trial directory containing
status.jsonl and data/Data after the runner records exit. It writes
summary.json and frequencies.csv without replacing existing files. It counts
capture IDs once per job and outcome and reports duplicate intervals.
Check warning and stall counts and the deadline alongside clean_stop.
The report was tested on an interrupted run and a split compressed fixture
with an overlapping interval.

Changes built separately from the running trial retain a bounded helper
error tail and queue up to ten archive paths with two active workers.
Unqueued files stay intact as JSONL. On two saved samples the level-4
gzip output was 5,123,995 and 2,551,069 bytes versus 5,874,061 and
2,786,986 bytes at level 1. This is an 11.4% combined reduction on that
sample. Higher compression costs CPU and needs a sustained station test.
