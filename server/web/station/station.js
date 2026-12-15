'use strict';
const byId = id => document.getElementById(id);
const mhz = hz => String(hz / 1e6);
const timestamp = value => value && !value.startsWith('0001') ? new Date(value).toLocaleString() : '—';
const pageSize = 25;
let original = {};
let devices = [], editing = '', offset = 0, token = '', selectedAudio = '';
let previewRevision = 0, resultRevision = 0, refreshing = false;
function element(tag, text, style = '') {
  const node = document.createElement(tag);
  node.textContent = text;
  node.className = style;
  return node;
}
function message(text = '') {
  byId('error').textContent = text;
  byId('error').hidden = !text;
}
async function request(path, body, method = body ? 'POST' : 'GET') {
  const headers = {};
  if (token) headers['X-GP-SDR-Token'] = token;
  if (body) headers['Content-Type'] = 'application/json';
  const response = await fetch('/api/' + path, {
    method, headers, body: JSON.stringify(body), signal: AbortSignal.timeout(25000)
  });
  if (response.status === 401) {
    byId('station').hidden = true;
    byId('login').hidden = false;
  }
  if (!response.ok) throw new Error((await response.json()).message || response.statusText);
  return response;
}
async function api(...args) {
  return (await request(...args)).json();
}
async function action(task) {
  message();
  try { await task(); } catch (error) { message(error.message); }
}
function button(text, task, style) {
  const node = element('button', text, style);
  node.onclick = () => action(async () => {
    node.disabled = true;
    try { await task(); } finally { node.disabled = false; }
  });
  return node;
}
function ranges() {
  const stepHz = Math.round(Number(byId('step').value) * 1000);
  const lines = byId('bands').value.split(/[\n,;]+/).map(s => s.trim()).filter(Boolean);
  if (!lines.length) throw new Error('Enter a frequency or range.');
  return lines.map(line => {
    const match = /^(\d+(?:\.\d{1,6})?)\s*(?:[-–—]\s*(\d+(?:\.\d{1,6})?))?\s*(?:MHz)?$/i.exec(line);
    if (!match) throw new Error('Check this entry · ' + line);
    return {startHz: Math.round(Number(match[1])*1e6),
      endHz: Math.round(Number(match[2] || match[1])*1e6), stepHz};
  });
}
function formatRange(range) {
  if (range.startHz === range.endHz) return mhz(range.startHz);
  return mhz(range.startHz) + '–' + mhz(range.endHz);
}
function jobInput() {
  const strategy = byId('strategy').value;
  const decoder = strategy ? '' : byId('decoder').value;
  const margin = Number(byId('margin').value);
  return {id: editing, name: byId('name').value.trim(), config: {
    ...original, scanStrategy:strategy, maxHoldSeconds:['hold','radio'].includes(strategy) ? Number(byId('hold').value) : 0,
    mode:'discovery', timedFT8:decoder === 'ft8', preferredDecoder:decoder === 'ft8' ? '' : decoder,
    preferredMode:['radio','monitor'].includes(strategy) ? 'nfm' : decoder === 'acarsdec' ? 'am' : ['direwolf','multimon-ng'].includes(decoder) ? 'nfm' : 'auto',
    detectionBandwidthHz:['radio','monitor'].includes(strategy) ? 12500 : ['radio','monitor'].includes(original.scanStrategy) ? 0 : decoder === 'acarsdec' ? 25000 : !original.preferredDecoder ? original.detectionBandwidthHz || 0 : 0, ranges:ranges(), deviceID:byId('device').value,
    dwellMilliseconds:Number(byId('dwell').value), concurrentChannels:Number(byId('batch').value),
    sampleRateHz:Number(byId('width').value), sensitivity:margin ? 'manual' : 'auto',
    noiseMarginDB:margin, resumeOnRestart:byId('resume').checked,
    analysisPolicy:'live', capturePolicy:'channel', rejectedIQPolicy:'quarantine'
  }};
}
async function preview(job) {
  const plan = await api('mapper/plans/preview', job);
  if (!plan.nativeSchedulerEnabled) throw new Error('Multi-range scanning is disabled on this server.');
  return plan;
}
let previewTimer;
function updatePreview() {
  const strategy = byId('strategy').value;
  const timed = !strategy && byId('decoder').value === 'ft8';
  byId('decoder').disabled = Boolean(strategy);
  byId('holdBox').hidden = byId('hold').disabled = !['hold','radio'].includes(strategy);
  const audio = ['radio','monitor'].includes(strategy);
  byId('voiceOptions').hidden = !audio;
  byId('twoMetres').hidden = byId('seventyCm').hidden = strategy !== 'radio';
  byId('dwell').max = audio ? 250 : 5000;
  byId('modeHint').textContent = strategy === 'fast' ? 'Log power and hits across every window. Sample strong signals for waveform hints. Skip audio and full decoding.' :
    strategy === 'radio' ? 'Scan a list or range, follow one active channel, then resume after a short pause. A timed-out carrier must clear before it can stop the scan again.' :
    strategy === 'monitor' ? 'Listen to up to four individual channels at once. All must fit in one tuning window.' :
    strategy === 'hold' ? 'Recheck the whole window until the first active channel clears or time runs out. Logs power and hits.' :
    'Save evidence and try decoders on active channels.';
  if (!strategy && byId('decoder').value.startsWith('p25')) byId('modeHint').textContent = 'Check a known channel for P25 frames. This scan does not follow trunked calls.';
  byId('dwell').min = strategy ? 20 : 100;
  byId('batch').max = strategy ? 4096 : 128;
  byId('timing').hidden = !timed;
  for (const field of ['dwell','batch','width','margin','step']) byId(field).disabled = timed;
  const revision = ++previewRevision;
  clearTimeout(previewTimer);
  byId('preview').textContent = '';
  const radio = devices.find(d => d.id === byId('device').value);
  byId('limits').textContent = radio ? [radio.frequencyRangeNote, radio.healthWarning].filter(Boolean).join(' · ') : 'Choose a connected receiver.';
  if (!byId('bands').value.trim()) return;
  previewTimer = setTimeout(async () => {
    try {
      const plan = await preview(jobInput());
      if (revision !== previewRevision) return;
      const batches = plan.captureWindows;
      byId('preview').textContent = plan.totalTargets.toLocaleString() + ' frequencies · ' + batches.toLocaleString() + ' capture windows · up to ' + plan.sampleRateHz/1e6 + ' MS/s' + (plan.currentOwner ? ' · In use by ' + plan.currentOwner : '');
    } catch (error) {
      if (revision === previewRevision) byId('preview').textContent = error.message;
    }
  }, 300);
}
function showDevices(list) {
  devices = (list || []).filter(d => d.connected);
  const previous = byId('device').value;
  const options = devices.map(d => {
    const option = new Option(d.name + (d.connected && d.available ? '' : ' · unavailable'), d.id);
    option.disabled = !d.available || !d.connected;
    return option;
  });
  byId('device').replaceChildren(...options);
  if (options.some(o => o.value === previous && !o.disabled)) byId('device').value = previous;
  updatePreview();
}
byId('editor').oninput = event => {
  if (event.target.id === 'decoder' && ['p25p1','p25p2','dsd-fme','dmr','nxdn','d-star','ysf','m17'].includes(event.target.value)) {
    byId('dwell').value = Math.max(2500, Number(byId('dwell').value));
    byId('step').value = 12.5;
  }
  if (event.target.id === 'strategy') {
    const quick = Boolean(event.target.value);
    if (['radio','monitor'].includes(event.target.value)) byId('dwell').value = 100;
    byId('batch').value = quick ? 4096 : 128;
    if (!quick && Number(byId('dwell').value) < 100) byId('dwell').value = 250;
  }
  updatePreview();
};
byId('editor').onreset = () => {
  original = {};
  editing = '';
  byId('title').textContent = 'New scan';
  byId('cancelEdit').hidden = true;
  setTimeout(updatePreview);
};
byId('editor').onsubmit = event => {
  event.preventDefault();
  const start = event.submitter === byId('start');
  action(async () => {
    byId('save').disabled = byId('start').disabled = true;
    try {
      const job = jobInput();
      if (!job.name) throw new Error('Enter a scan name.');
      await preview(job);
      const saved = await api('mapper/jobs', job);
      byId('editor').reset();
      if (start) await api('mapper/jobs/start', {id:saved.id});
    } finally {
      byId('save').disabled = byId('start').disabled = false;
      await refresh();
    }
  });
};
function edit(job) {
  const cfg = job.config;
  original = cfg;
  byId('strategy').value = cfg.scanStrategy || '';
  byId('hold').value = cfg.maxHoldSeconds || 15;
  editing = job.id;
  byId('title').textContent = 'Edit scan';
  byId('cancelEdit').hidden = false;
  byId('name').value = job.name;
  byId('device').value = cfg.deviceID;
  byId('decoder').value = cfg.timedFT8 ? 'ft8' : cfg.preferredDecoder || '';
  byId('bands').value = cfg.ranges.map(formatRange).join('\n');
  byId('step').value = cfg.ranges[0].stepHz / 1000;
  byId('dwell').value = cfg.dwellMilliseconds;
  if (![...byId('width').options].some(o => Number(o.value) === (cfg.sampleRateHz || 0))) {
    byId('width').add(new Option(cfg.sampleRateHz/1e6 + ' MS/s',cfg.sampleRateHz));
  }
  byId('width').value = cfg.sampleRateHz || 0;
  byId('batch').value = cfg.concurrentChannels;
  byId('margin').value = cfg.sensitivity === 'manual' ? cfg.noiseMarginDB : '';
  byId('resume').checked = cfg.resumeOnRestart;
  updatePreview();
  byId('name').focus();
}
function progressText(p, active) {
  const stats = [p.passesCompleted + ' passes',p.checksCompleted.toLocaleString() + ' checks'];
  if (active && p.currentLabel?.startsWith('Holding')) stats.push(p.currentLabel);
  else if (active && p.currentFrequencyHz) stats.push(mhz(p.currentFrequencyHz) + ' MHz');
  if (p.hostRevisitSeconds) stats.push('Last revisit ' + p.hostRevisitSeconds.toFixed(1) + ' s');
  if (p.streamResets) stats.push(p.streamResets + ' receiver stream resets');
  if (p.receiverWarning) stats.push(p.receiverWarning);
  return stats.join(' · ');
}

// The slower log refresh can miss a short hold. Update just the status
// text so controls and open range details keep their focus.
let pollingHold = false;
setInterval(async () => {
  if (pollingHold || refreshing || document.hidden || !byId('login').hidden) return;
  const lines = document.querySelectorAll('[data-hold-job]');
  if (!lines.length) return;
  pollingHold = true;
  try {
    const jobs = await api('mapper/jobs');
    for (const line of lines) {
      const job = jobs?.find(j => j.id === line.dataset.holdJob);
      if (job?.state === 'running') line.textContent = progressText(job.progress, true);
    }
  } catch {
    // The full refresh handles connection errors.
  } finally {
    pollingHold = false;
  }
}, 500);

function showJobs(jobs, forcing) {
  stationListeningSync(jobs);
  const voice = j => ['radio','monitor'].includes(j.config.scanStrategy);
  const filter = byId('filter');
  const selected = filter.value;
  if (JSON.stringify(jobs.map(j => [j.id,j.name])) !== filter.dataset.lists) {
    filter.dataset.lists = JSON.stringify(jobs.map(j => [j.id,j.name]));
    filter.replaceChildren(new Option('All scans',''), ...jobs.map(j => new Option(j.name,j.id)));
    filter.value = jobs.some(j => j.id === selected) ? selected : '';
  }
  const running = jobs.filter(j => j.state === 'running').length;
  byId('count').textContent = running + ' running · ' + jobs.length + ' saved';
  byId('refresh').disabled = running > 0;
  const lists = byId('lists');
  if (!forcing && (lists.querySelector('button:disabled:not(.station-listening button)') || lists.contains(document.activeElement) && document.activeElement.matches('input[type=range]'))) return;
  const expanded = new Set([...lists.querySelectorAll('details[open]')].map(d => d.dataset.job));
  lists.replaceChildren();
  if (!jobs.length) lists.append(element('p','Save your first scan to start monitoring.','muted'));
  for (const job of jobs) {
    const card = element('article','');
    const heading = element('div','','heading');
    const cfg = job.config, p = job.progress;
    const radio = devices.find(d => d.id === cfg.deviceID);
    const active = job.state === 'running' || job.state === 'stopping';
    heading.append(element('h3',job.name), element('span', job.state, job.state));
    card.append(heading,element('small',(radio?.name || cfg.deviceID) + ' · ' + (cfg.timedFT8 ? 'FT8 · 15 s UTC slots' : (cfg.scanStrategy === 'radio' ? 'Radio Scan · NFM · hold ≤ ' + cfg.maxHoldSeconds + ' s' : cfg.scanStrategy === 'monitor' ? 'Band Monitor · NFM' : cfg.scanStrategy === 'fast' ? 'Fast discovery' : cfg.scanStrategy === 'hold' ? 'Hold ≤ ' + cfg.maxHoldSeconds + ' s' : 'Identify') + ' · ' + cfg.dwellMilliseconds + ' ms' + (cfg.preferredDecoder ? ' · ' + cfg.preferredDecoder : ''))));
    const segments = cfg.ranges || [cfg];
    const details = element('details','');
    details.dataset.job = job.id;
    details.open = expanded.has(job.id);
    const extra = segments.length > 2 ? ' + ' + (segments.length-2) + ' more' : '';
    details.append(element('summary',segments.slice(0,2).map(formatRange).join(', ') + ' MHz' + extra));
    segments.forEach((segment,index) => {
      const visit = p.rangeVisits?.[index];
      const status = visit ? visit.passes + ' passes · last batch ' + timestamp(visit.lastBatchAt) : 'Awaiting first batch';
      details.append(element('div',formatRange(segment) + ' MHz · ' + segment.stepHz/1000 + ' kHz step · ' + status,'muted'));
    });
    card.append(details);
    if (active || p.startedAt) {
      const line = element('div', progressText(p, active),'freq');
      if (active && ['hold','radio'].includes(cfg.scanStrategy)) line.dataset.holdJob = job.id;
      card.append(line);
      if (p.captureCoverage) card.append(element('small',p.captureCoverage.outcome + (p.captureCoverage.sampleRateHz ? ' · ' + p.captureCoverage.sampleRateHz/1e6 + ' MS/s' : '') + ' · ' + timestamp(p.captureCoverage.receivedAt)));
    }
    if (job.lastError) card.append(element('p',job.lastError,'bad'));
    const actions = element('div','','actions');
    const command = active ? 'stop' : 'start';
    actions.append(button(active ? 'Stop' : 'Start',async () => {
      await api('mapper/jobs/'+command, {id:job.id});
      await refresh();
    },active ? '' : 'primary'));
    if (!active) {
      if (cfg.ranges?.length && cfg.ranges.every(r => r.stepHz === cfg.stepHz)) actions.append(button('Edit',() => edit(job)));
      actions.append(button('Delete',async () => {
        if (!confirm('Delete scan list “' + job.name + '”?')) return;
        await api('mapper/jobs?id='+encodeURIComponent(job.id),{},'DELETE');
        if (job.id === editing) byId('editor').reset();
        await refresh();
      }));
    }
    card.append(actions);
    if (active && voice(job)) card.append(stationListeningControls(job));
    lists.append(card);
  }
}
async function evidence(record) {
  const panel = byId('evidence');
  const selection = ++panelRevision;
  if (selectedAudio) URL.revokeObjectURL(selectedAudio);
  panel.hidden = false;
  panel.replaceChildren(button('Close',() => {
    panelRevision++;
    panel.hidden = true;
    panel.replaceChildren();
    if (selectedAudio) URL.revokeObjectURL(selectedAudio);
  }), element('h2',mhz(record.frequencyHz) + ' MHz'));
  for (const detail of [record.verificationReason, record.identificationSource, record.analysisSummary,
         record.detectionEvidence, record.signalHint, record.lastTranscript]) {
    if (detail) panel.append(element('p',detail));
  }
  if (record.modelSuggestion?.summary) panel.append(element('p','Model suggestion · '+record.modelSuggestion.summary));
  panel.append(element('small','First heard ' + timestamp(record.firstSeen) + ' · Last checked ' + timestamp(record.lastCheckedAt)));
  panel.scrollIntoView({block:'nearest'});
  const params = new URLSearchParams({frequencyHz:record.frequencyHz, record:record.id || '', job:byId('filter').value});
  const clip = await api('mapper/clip?' + params);
  if (selection !== panelRevision) return;
  if (clip.id) {
    const blob = await (await request('audio?id='+encodeURIComponent(clip.id))).blob();
    if (selection !== panelRevision) return;
    const audio = document.createElement('audio');
    audio.controls = true;
    selectedAudio = URL.createObjectURL(blob);
    audio.src = selectedAudio;
    panel.append(element('p','Recording · '+timestamp(clip.startedAt)), audio);
  }
}
let panelRevision = 0;
function filters() {
  return new URLSearchParams({job:byId('filter').value, q:byId('query').value,
    state:byId('state').value, limit:pageSize, offset});
}
async function records() {
  const revision = ++resultRevision;
  const page = await api('mapper/records?' + filters());
  if (revision !== resultRevision) return;
  const rows = page.records.map(record => {
    const row = element('tr','');
    const cell = element('td','');
    const pick = button('+', () => document.dispatchEvent(new CustomEvent('station-pick',{detail:record.frequencyHz})));
    pick.title='Add this frequency to waterfall picks';
    pick.setAttribute('aria-label','Pick '+mhz(record.frequencyHz)+' MHz');
    cell.append(button(mhz(record.frequencyHz),() => evidence(record)),document.createTextNode(' '),pick);
    const identity = element('td',record.name || record.protocolName || record.signalHint || record.modulation || 'Unknown');
    const status = record.identificationVerified ? 'Verified' : record.modelSuggestion ? 'Model suggestion' : record.hits ? 'Unconfirmed' : 'Quiet';
    identity.append(element('div',status,record.identificationVerified ? 'good' : 'muted'));
    row.append(cell,identity,element('td',record.hits+' / '+record.checks),
      element('td',record.hits ? record.strongestDBFS.toFixed(1) : '—'),element('td',timestamp(record.lastSeen)));
    return row;
  });
  byId('results').replaceChildren(...rows);
  byId('total').textContent = page.matched ? (offset+1)+'–'+(offset+rows.length)+' of '+page.matched : 'No matching signals';
  byId('prev').disabled = offset === 0;
  byId('next').disabled = page.nextOffset == null;
}
byId('prev').onclick = () => { offset = Math.max(0,offset-pageSize); action(records); };
byId('next').onclick = () => { offset += pageSize; action(records); };
for (const id of ['filter','query','state']) {
  byId(id).oninput = () => { offset = 0; action(records); };
}
byId('export').onclick = () => action(async () => {
  const blob = await (await request('mapper/records.csv?' + filters())).blob();
  const anchor = document.createElement('a');
  anchor.href = URL.createObjectURL(blob);
  anchor.download = 'GP-SDR.csv';
  anchor.click();
  setTimeout(() => URL.revokeObjectURL(anchor.href),10000);
});
byId('refresh').onclick = () => action(async () => {
  showDevices(await api('devices/refresh',{}));
  await refresh();
});
let readingP25 = false;
async function refreshP25() {
  if (readingP25 || document.hidden || !byId('decoderPanel').open || !byId('login').hidden) return;
  readingP25 = true;
  const panel = byId('p25Health');
  try {
    const status = await api('p25/status');
    const lines = [element('div', [status.engine, status.state, status.note].filter(Boolean).join(' · '))];
    if (status.state === 'running') {
      lines.push(element('div', 'Audio · ' + (status.audioState || 'unknown') + ' · ' + (status.audioFrames || 0) + ' frames'));
    }
    for (const site of status.controlHealth || []) {
      const details = [site.system, site.state, 'Losses ' + site.losses, 'Recoveries ' + site.recoveries,
        'Channel changes ' + site.frequencyChanges];
      if (site.lastLockedHz) details.push('Last lock ' + mhz(site.lastLockedHz) + ' MHz');
      if (site.lastDecodedAt) details.push(timestamp(site.lastDecodedAt));
      if (site.recoveries) details.push('Last recovery ' + (site.lastRecoverySeconds || 0).toFixed(1) + ' s');
      lines.push(element('div', details.join(' · ')));
    }
    for (const rx of status.receivers || []) {
      const details = [rx.name, rx.system, rx.state.replaceAll('_',' ')];
      if (rx.frequencyHz) details.push(mhz(rx.frequencyHz) + ' MHz');
      if (rx.talkgroupID) details.push('TG ' + rx.talkgroupID);
      if (rx.tdmaSlot != null) details.push('TDMA slot ' + (rx.tdmaSlot + 1));
      lines.push(element('div', details.join(' · '), 'muted'));
    }
    panel.replaceChildren(...lines);
  } catch {
    panel.textContent = 'P25 session status unavailable';
  } finally {
    readingP25 = false;
  }
}
setInterval(refreshP25, 2500);
byId('decoderPanel').ontoggle = () => {
  refreshP25();
  if (!byId('decoderPanel').open) return;
  action(async () => {
    const decoders = await api('decoders');
    byId('decoderList').replaceChildren(...decoders.map(d =>
      element('div', d.name + ' · ' + (d.installed ? 'Installed' : d.state) + ' · ' + (d.adapterStatus || ''), 'muted')));
  });
};
async function health() {
  const [ai,disk,analysis] = await Promise.all([api('local-ai'),api('storage'),api('analysis')]);
  byId('compute').textContent = 'PC inference · ' + (ai.home.state || 'off') + ' · ' + (ai.liveAnalysis.modelSuccess || 0) + ' live results · ' + (analysis.pending + (ai.remoteQueue?.pending || 0) + (ai.remoteQueue?.retry || 0)) + ' pending';
  byId('compute').title = ai.home.note;
  byId('storage').textContent = (disk.totalBytes/1e9).toFixed(2)+' GB used';
}
async function refresh(forcing = true) {
  if (refreshing || !byId('login').hidden) return;
  refreshing = true;
  try {
    const jobs = await api('mapper/jobs');
    showJobs(jobs || [], forcing);
    await records();
    byId('link').textContent = devices.some(d => d.kind === 'Simulator') ? 'Demo · simulated receivers available' : 'Station online';
    byId('link').className = 'good';
  } catch (error) {
    byId('link').textContent = 'Disconnected · '+error.message;
    byId('link').className = 'bad';
  } finally {
    refreshing = false;
  }
}
async function connect() {
  const auth = await api('auth/status');
  if (!auth.authenticated) {
    byId('login').hidden = false;
    byId('link').textContent = 'Sign in required';
    byId('prompt').textContent = auth.passwordEnabled ? 'Password' : 'Access token';
    return;
  }
  message();
  showDevices(await api('devices'));
  byId('login').hidden = true;
  byId('station').hidden = false;
  await refresh();
  await health();
}
byId('login').onsubmit = event => {
  event.preventDefault();
  action(async () => {
    const password = byId('secret').value;
    byId('secret').value = '';
    if (byId('prompt').textContent === 'Password') await api('auth/login',{password});
    else token = password;
    await connect();
    if (!byId('login').hidden) message('Sign-in failed.');
  });
};
setInterval(() => {
  if (document.hidden || !byId('login').hidden) return;
  if (byId('station').hidden) action(connect);
  else refresh(false);
},4000);
setInterval(() => {
  if (!document.hidden && !byId('station').hidden) health().catch(() => {
    byId('compute').textContent = 'Inference status unavailable';
  });
},20000);
action(connect);
