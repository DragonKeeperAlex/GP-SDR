# Radio Scan and Band Monitor

Use **Radio Scan** to follow one analog narrow FM signal at a time. Use
**Band Monitor** to hear up to four selected narrow FM channels together.
Both modes use Mapper's saved lists, receiver ownership and activity log.
Neither starts speaker playback automatically.

## A first scan

1. Choose a free receiver and name the list. If Mapper owns the receiver,
   save the list for later or use another radio. The waterfall can show
   Mapper data while you decide.
2. Choose Radio Scan. Add 2 m (144–148 MHz), 70 cm (420–450 MHz) or enter
   frequencies in MHz, one per line. Choose the step used by the channels
   you want. A 12.5 kHz grid does not include every repeater frequency.
3. Leave the frame at 100 ms initially. Adjust squelch above noise if the
   scan stops on noise. Set maximum hold between 1 and 300 seconds.
4. Save, start and click Listen. Stop listening to silence this client.
   Stop the scan to release the radio.

The receiver groups nearby targets into windows in frequency order. It
checks all targets in the current window together. The first active
channel wins and the next search starts after that channel within its
group. A 350 ms pause keeps the scan on that frequency through short
gaps. A timed-out carrier must be observed quiet before it can win again.
A brief transmission outside the current window can be missed. Multi-window
retunes require reopening the continuous stream and can take several seconds.

## Choose several peaks

Open the waterfall in the web station or the Mac app's new listening list.
Use Freeze while a scan is moving. Select multiple peaks, optionally snap
to the step, then review the frequency values. The browser also accepts
picks from the signal log with the + button. Picking alone does not retune.
Create a Band Monitor for simultaneous listening or a Radio Scan for a
longer list. Start it when its receiver is free. Each channel has independent
volume, mute and solo. These affect playback on this client only.

The waterfall holds a short history of sampled spectra for one receiver
and tuning window. It resets on retune. A peak is an estimate, especially
at high sample rates. Check the final channel frequencies before saving.

## Coverage, logging and limits

At the automatic 8 MS/s setting on a capable Pluto the 2 m example fits
in one window. The full 70 cm example requires multiple windows. Monitor
rejects a list that does not fit in one window. A range scan logs power
and activity across all checked frequencies but plays only the held one.
Neither listening mode records audio. Use Identify and record separately
for evidence capture. Digital voice decoding remains separate.

The preview reports planned tuning windows, not guaranteed real-time
throughput. Test receiver startup, adjacent channels, squelch, intelligibility,
audio latency, reconnection and sustained performance before unattended use.
