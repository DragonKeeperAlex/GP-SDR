// Each card owns its player so refreshing the job list does not interrupt audio.
const stationListeners = new Map();

function stationListeningControls(job) {
  let player = stationListeners.get(job.id);
  if (player) return player.element;
  const el = (tag, text, cls) => { const e = document.createElement(tag); if (text) e.textContent = text; if (cls) e.className = cls; return e; };
  const root = el('section', '', 'station-listening');
  const heading = el('div', '', 'actions');
  const toggle = el('button', 'Listen'); toggle.type = 'button';
  const mute = el('button', 'Mute'); mute.type = 'button'; mute.disabled = true;
  const status = el('small', 'Audio off', 'muted'); status.setAttribute('aria-live', 'polite');
  heading.append(toggle, mute, status); root.append(heading);
  player = {id:job.id, element:root, toggle, mute, status, controller:null, context:null, master:null, channels:new Map(), sources:new Map(), next:new Map(), muted:false, generation:0};
  stationListeners.set(job.id, player);
  const ranges = job.config?.ranges || [];
  const frequencies = [...new Set(ranges.filter(r => Number(r.startHz) === Number(r.endHz) && Number(r.startHz) > 0).map(r => Math.round(Number(r.startHz))))];
  if (frequencies.length && frequencies.length <= 4 && frequencies.length === ranges.length) {
    const mixer = el('div', '', 'station-listening-mixer');
    for (const hz of frequencies) {
      const row = el('div', '', 'actions');
      const label = el('span', (hz / 1e6).toFixed(6) + ' MHz');
      const volume = el('input'); volume.type = 'range'; volume.min = '0'; volume.max = '1'; volume.step = '0.05'; volume.value = '1'; volume.setAttribute('aria-label', label.textContent + ' volume');
      const channelMute = el('button', 'Mute'); channelMute.type = 'button'; channelMute.setAttribute('aria-pressed', 'false');
      const solo = el('button', 'Solo'); solo.type = 'button'; solo.setAttribute('aria-pressed', 'false');
      const channel = {volume:1, muted:false, solo:false, gain:null}; player.channels.set(hz, channel);
      volume.addEventListener('input', () => { channel.volume = Number(volume.value); stationListeningGains(player); });
      channelMute.addEventListener('click', () => { channel.muted = !channel.muted; channelMute.textContent = channel.muted ? 'Unmute' : 'Mute'; channelMute.setAttribute('aria-pressed', String(channel.muted)); stationListeningGains(player); });
      solo.addEventListener('click', () => { channel.solo = !channel.solo; solo.setAttribute('aria-pressed', String(channel.solo)); stationListeningGains(player); });
      row.append(label, volume, channelMute, solo); mixer.append(row);
    }
    root.append(mixer);
  }
  toggle.addEventListener('click', () => { if (player.controller) stationListeningStop(player); else void stationListeningStart(player); });
  mute.addEventListener('click', () => { player.muted = !player.muted; mute.textContent = player.muted ? 'Unmute' : 'Mute'; mute.setAttribute('aria-pressed', String(player.muted)); stationListeningGains(player); });
  return root;
}

function stationListeningGains(p) {
  if (p.master) p.master.gain.value = p.muted ? 0 : 1;
  const solo = [...p.channels.values()].some(c => c.solo);
  for (const c of p.channels.values()) if (c.gain) c.gain.gain.value = c.muted || (solo && !c.solo) ? 0 : c.volume;
}
function stationListeningClear(p, hz) {
  for (const [key, sources] of p.sources) {
    if (hz !== undefined && hz !== key) continue;
    for (const source of sources) { source.onended = null; try { source.stop(); } catch (_) {} source.disconnect(); }
    p.sources.delete(key); p.next.delete(key);
  }
}
function stationListeningStop(p) {
  p.generation++; p.controller?.abort(); p.controller = null; stationListeningClear(p);
  const context = p.context; p.context = null; p.master = null;
  for (const c of p.channels.values()) c.gain = null;
  if (context) void context.close().catch(() => {});
  p.toggle.textContent = 'Listen'; p.mute.disabled = true; p.status.textContent = 'Audio off';
}
async function stationListeningStart(p) {
  const Audio = window.AudioContext || window.webkitAudioContext;
  if (!Audio) { p.status.textContent = 'Audio is not supported in this browser'; return; }
  const generation = ++p.generation;
  const controller = new AbortController(); p.controller = controller;
  p.toggle.textContent = 'Stop listening'; p.mute.disabled = false; p.status.textContent = 'Connecting…';
  try {
    p.context = new Audio({latencyHint:'interactive'}); p.master = p.context.createGain(); p.master.connect(p.context.destination); stationListeningGains(p);
    await p.context.resume();
    if (p.generation !== generation) return;
    const headers = token ? {'X-GP-SDR-Token':token} : {};
    const response = await fetch('/api/live-audio', {headers, redirect:'error', signal:controller.signal});
    if (p.generation !== generation) return;
    if (!response.ok || !response.body) throw new Error('Audio stream unavailable');
    p.status.textContent = 'Listening · waiting for audio';
    const reader = response.body.getReader(); let pending = new Uint8Array(0); const decoder = new TextDecoder();
    while (!controller.signal.aborted) {
      const {value, done} = await reader.read(); if (done) throw new Error('Audio stream ended');
      if (p.generation !== generation) return;
      const joined = new Uint8Array(pending.length + value.length); joined.set(pending); joined.set(value, pending.length); pending = joined;
      while (pending.length >= 10) {
        const header = new DataView(pending.buffer, pending.byteOffset, pending.byteLength);
        const idLength = header.getUint16(0,true), rate = header.getUint32(2,true), count = header.getUint32(6,true);
        if (idLength > 1024 || count > 192000 || rate < 8000 || rate > 192000) throw new Error('Invalid audio frame');
        const length = 10 + idLength + count * 2; if (pending.length < length) break;
        const id = decoder.decode(pending.subarray(10,10+idLength)); const prefix = 'station:' + p.id + ':'; const suffix = id.startsWith(prefix) ? id.slice(prefix.length) : '';
        if (/^\d+$/.test(suffix) && Number.isSafeInteger(Number(suffix)) && count) stationListeningFrame(p, Number(suffix), rate, new DataView(pending.buffer,pending.byteOffset+10+idLength,count*2), count);
        pending = pending.slice(length);
      }
    }
  } catch (error) {
    if (!controller.signal.aborted && p.generation === generation) { stationListeningStop(p); p.status.textContent = error.message || 'Audio unavailable'; }
  }
}
function stationListeningFrame(p, hz, rate, samples, count) {
  if (!p.context || (p.channels.size && !p.channels.has(hz))) return;
  const ctx = p.context; let channel = p.channels.get(hz);
  if (!channel) channel = {gain:p.master};
  if (!channel.gain) { channel.gain = ctx.createGain(); channel.gain.connect(p.master); if (p.channels.has(hz)) stationListeningGains(p); }
  const buffer = ctx.createBuffer(1,count,rate), output = buffer.getChannelData(0);
  for (let i=0; i<count; i++) output[i] = samples.getInt16(i*2,true)/32768;
  const now = ctx.currentTime, previous = p.next.get(hz) || now;
  if (previous > now + 0.75) stationListeningClear(p,hz);
  const start = previous <= now || previous > now + 0.75 ? now + 0.06 : previous;
  const source = ctx.createBufferSource(); source.buffer = buffer; source.connect(channel.gain);
  let sources = p.sources.get(hz); if (!sources) { sources = new Set(); p.sources.set(hz,sources); }
  sources.add(source); source.onended = () => { sources.delete(source); source.disconnect(); if (!sources.size && p.sources.get(hz) === sources) { p.sources.delete(hz); p.next.delete(hz); if (!p.sources.size) p.status.textContent = 'Listening · waiting for audio'; } };
  source.start(start); p.next.set(hz,start + buffer.duration);
  p.status.textContent = 'Receiving ' + [...p.sources.keys()].map(mhz).join(' · ') + ' MHz';
}
function stationListeningSync(jobs) {
  const active = new Set(jobs.filter(job => job.state === 'running' || job.state === 'stopping').map(job => job.id));
  for (const [id, player] of stationListeners) if (!active.has(id)) { stationListeningStop(player); player.element.remove(); stationListeners.delete(id); }
}
