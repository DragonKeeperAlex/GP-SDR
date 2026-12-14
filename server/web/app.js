const state = {
  status: null, profiles: [], events: [], signals: [], devices: [], decoders: [], mixer: [],
  integrations: null, setup: null, p25Status: null, spectrum: null, spectra: [], referenceResult: null,
  rangeSync: null, localDatabase: null, localAI: null, localAIBenchmark: null, appUpdate: null, calibrations: [], characterization: null, mapper: null, mapperProgress: null, analysisStatus: null, remoteReceivers: [],
  selectedProfileID: null, selectedDecoderID: 'p25', editingProfile: null, activityTab: 'signals', view: 'live',
  p25WorkspaceTab: 'operate', p25RecordingSearch: '', p25Recordings: [], p25RecordingsNext: '', p25RecordingsExpanded: false, p25RecordingsUpdated: null, p25RecordingsError: '', p25RecordingsBusy: false, p25TuningDeviceID: '', p25TuningDrafts: {}, p25ProfileID: null, p25DeviceID: '', p25ReceiverIDs: [], p25ControlDeviceID: '', p25ArchiveDrafts: {}, p25Search: '', p25ActiveOnly: false,
  p25Order: localStorage.getItem('gpsdr-p25-order') || 'recent',
  mixerOrder: localStorage.getItem('gpsdr-mixer-order') || 'active',
  mapperPage: localStorage.getItem('gpsdr-mapper-page') || 'overview'
};
let serverToken = new URLSearchParams(location.search).get('token') || '';
if (serverToken) {
  const safeURL = new URL(location.href);
  safeURL.searchParams.delete('token');
  history.replaceState({}, '', `${safeURL.pathname}${safeURL.search}${safeURL.hash}`);
}

const $ = selector => document.querySelector(selector);
const $$ = selector => [...document.querySelectorAll(selector)];
const encoder = new TextEncoder();
let toastTimer;
let setupPollTimer;
let reconnectTimer;
let startupRetryTimer;
let reconnectInFlight = false;
let tunerSubmitting = false;
let tunerRecordingInitialized=false;
let fastPollBusy=false,reviewPollBusy=false;
let tunerModeAvailabilityNote = '';
let lastWaterfallFrame = '';
let analysisLogFloor = 0;
const masterAudio = (()=>{try{return {volume:.8,muted:false,...JSON.parse(localStorage.getItem('gpsdr-master-audio-v1')||'{}')}}catch(_){return {volume:.8,muted:false}}})();
const recordingPlayer = new Audio();
const liveAudio = { context:null, controller:null, masterGain:null, gains:new Map(), panners:new Map(), nextTimes:new Map(), sources:new Map() };
let receiverApplyTimer, receiverApplying = false;
let bandApplyTimer;
let mapperPreviewTimer, mapperPreviewRequest = 0;
const displayPrefs = (()=>{try{return {fps:8,quality:.75,detail:512,smoothing:20,peakHold:false,markers:true,audioPriority:true,audioFPS:4,floor:-120,ceiling:-20,...JSON.parse(localStorage.getItem('gpsdr-display-v2')||'{}')}}catch(_){return {fps:8,quality:.75,detail:512,smoothing:20,peakHold:false,markers:true,audioPriority:true,audioFPS:4,floor:-120,ceiling:-20}}})();
const spectrumHistory = new WeakMap();
const spectrumPeaks = new WeakMap();
const spectrumCursors = new WeakMap();
const receiverWaterfalls = new Map();
let tunerHistory=(()=>{try{return JSON.parse(localStorage.getItem('gpsdr-tuner-history')||'[]')}catch(_){return []}})();
let tunerVFOs=[];
let mapperResultsCollapsed=localStorage.getItem('gpsdr-mapper-results-collapsed')==='true';
const analyzerSelectedPeaks=new Set();
let analyzerJobIDs=(()=>{try{return JSON.parse(localStorage.getItem('gpsdr-analyzer-jobs')||'[]')}catch(_){return []}})();
let analyzerIgnoredJobIDs=new Set((()=>{try{return JSON.parse(localStorage.getItem('gpsdr-analyzer-ignored-jobs')||'[]')}catch(_){return []}})());

function renderTunerHistory(){const select=$('#tuner-history');if(!select)return;select.innerHTML=tunerHistory.length?tunerHistory.map(item=>`<option value="${item.frequencyHz}">${escapeHTML(item.label)}</option>`).join(''):'<option value="">No recent frequencies</option>';select.value='';}
function rememberTunerFrequency(request){const label=`${(request.frequencyHz/1e6).toFixed(6)} MHz · ${String(request.mode).toUpperCase()}`;tunerHistory=[{frequencyHz:request.frequencyHz,mode:request.mode,bandwidthHz:request.bandwidthHz,label},...tunerHistory.filter(item=>Math.abs(item.frequencyHz-request.frequencyHz)>1)].slice(0,12);localStorage.setItem('gpsdr-tuner-history',JSON.stringify(tunerHistory));renderTunerHistory();}
const expandedMapperFrequencies = new Set();

async function api(path, options = {}) {
  const headers = { 'Content-Type': 'application/json', ...(options.headers || {}) };
  if (serverToken) headers['X-GP-SDR-Token'] = serverToken;
  const response = await fetch(path, { ...options, headers });
  if (!response.ok) {
    let message = `Request failed (${response.status})`, report;
    try { const body=await response.json();message=body.message||message;report=body.importReport; } catch (_) {}
    const error = new Error(message);
    error.importReport=report;
    error.status = response.status;
    throw error;
  }
  if(options.method&&options.method!=='GET')clearSavedDraft(path);
  if (response.status === 204) return null;
  return response.json();
}

function showLogin(access, message = '') {
  const dialog = $('#login-dialog');
  if (!dialog || dialog.open || access?.authenticated) return;
  const enabled = Boolean(access?.passwordEnabled);
  $('#login-dialog-title').textContent = enabled ? 'Sign in to GP-SDR' : 'Web sign-in is not configured';
  $('#login-dialog-message').textContent = enabled ? 'Enter the receiver password to continue.' : 'Ask the receiver administrator to configure password sign-in, then reload this page.';
  $('#login-password-field').hidden = !enabled;
  $('#login-submit').hidden = !enabled;
  $('#login-error').textContent = message;
  dialog.showModal();
  if (enabled) requestAnimationFrame(() => $('#login-password').focus());
}

async function accessStatus() {
  const access = await api('/api/auth/status');
  if (!access.authenticated) showLogin(access);
  return access;
}

function toast(message, error = false) {
  const element = $('#toast');
  element.textContent = message;
  element.className = `${error ? 'error ' : ''}show`;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => element.className = '', 2600);
}

function confirmAction({title='Confirm action',subtitle='This change cannot be undone.',message,confirmLabel='Continue'}={}) {
  const dialog=$('#confirm-dialog'),accept=$('#confirm-dialog-accept');
  if(!dialog||typeof dialog.showModal!=='function')return Promise.resolve(false);
  if(dialog.open)dialog.close('cancel');
  $('#confirm-dialog-title').textContent=title;
  $('#confirm-dialog-subtitle').textContent=subtitle;
  $('#confirm-dialog-message').textContent=message||'Continue with this action?';
  accept.textContent=confirmLabel;
  dialog.returnValue='cancel';
  return new Promise(resolve=>{
    dialog.addEventListener('close',()=>resolve(dialog.returnValue==='confirm'),{once:true});
    dialog.showModal();
    requestAnimationFrame(()=>$('#confirm-dialog-cancel').focus());
  });
}

function confirmLearningSample(event){const dialog=$('#learning-dialog');$('#learning-event-id').value=event.id;$('#learning-frequency').value='';$('#learning-modulation').value=event.protocolName||event.modulation||'';$('#learning-protocol').value=event.protocolName||event.modulation||'';$('#learning-notes').value='';$('#learning-retain').checked=false;$('#learning-retain').disabled=!(event.iqPath||event.audioPath);dialog.showModal();}
function confirmMapperSample(record){const dialog=$('#learning-dialog');$('#learning-event-id').value='';$('#learning-frequency').value=record.frequencyHz;$('#learning-dialog').dataset.mapperRecordId=record.id||'';$('#learning-modulation').value=record.modulation||record.protocolName||'';$('#learning-protocol').value=record.protocolName||record.modulation||'';$('#learning-notes').value=record.detectionEvidence||record.verificationReason||'';$('#learning-retain').checked=false;$('#learning-retain').disabled=true;dialog.showModal();}

function escapeHTML(value = '') {
  return String(value).replace(/[&<>'"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;',"'":'&#39;','"':'&quot;'}[c]));
}

function formatFrequency(hz) {
  if (hz >= 1e9) return `${(hz / 1e9).toFixed(6)} GHz`;
  if (hz >= 1e6) return `${(hz / 1e6).toFixed(4)} MHz`;
  if (hz >= 1e3) return `${(hz / 1e3).toFixed(3)} kHz`;
  return `${Math.round(hz)} Hz`;
}

function receiverLabel(device, devices=state.devices) {
  const peers=devices.filter(item=>item.name===device.name&&item.kind===device.kind);
  if(peers.length<2)return device.name;
  const ordinal=peers.findIndex(item=>item.id===device.id)+1;
  return `${device.name} ${ordinal>0?ordinal:1}`;
}

function shortFrequency(hz) { return hz >= 1e6 ? `${(hz / 1e6).toFixed(4)}` : formatFrequency(hz); }
function timeAgo(dateString) {
  const seconds = Math.max(0, (Date.now() - new Date(dateString).getTime()) / 1000);
  if (seconds < 10) return 'now';
  if (seconds < 60) return `${Math.floor(seconds)}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`;
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h`;
  return `${Math.floor(seconds / 86400)}d`;
}

function durationSince(dateString) {
  if (!dateString) return '—';
  const seconds = Math.max(0, Math.floor((Date.now() - new Date(dateString).getTime()) / 1000));
  if (seconds < 60) return `${seconds}s`;
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m`;
  return `${Math.floor(seconds / 3600)}h`;
}

function compactDuration(totalSeconds) {
  const seconds = Math.max(0, Math.floor(Number(totalSeconds) || 0));
  const days = Math.floor(seconds / 86400), hours = Math.floor((seconds % 86400) / 3600);
  const minutes = Math.floor((seconds % 3600) / 60), remainder = seconds % 60;
  if (days) return `${days}d ${hours}h`;
  if (hours) return `${hours}h ${minutes}m`;
  if (minutes) return `${minutes}m ${remainder}s`;
  return `${remainder}s`;
}

function formatBytes(value) {
  let bytes=Math.max(0,Number(value)||0),unit='B';
  for(const next of ['KB','MB','GB','TB']){if(bytes<1024)break;bytes/=1024;unit=next;}
  return `${bytes>=10||unit==='B'?bytes.toFixed(0):bytes.toFixed(1)} ${unit}`;
}

function durationBetween(start, end = null) {
  if (!start) return '—';
  return compactDuration((new Date(end || Date.now()).getTime() - new Date(start).getTime()) / 1000);
}

function setView(view) {
  const views = $$('.view');
  if (!views.some(element => element.id === `view-${view}`)) view = 'live';
  state.view = view;
	document.body.dataset.view=view;
	document.body.dataset.mapperPage=state.mapperPage;
  localStorage.setItem('gpsdr-last-view', view);
  $$('.nav-item').forEach(button => {
    const decoderMatch = view !== 'decoders' || !button.dataset.decoderId || button.dataset.decoderId === state.selectedDecoderID;
    const active = button.dataset.view === view && decoderMatch && (view !== 'mapper' || (button.dataset.mapperPage || 'overview') === state.mapperPage);
    button.classList.toggle('active', active);
    if (active) button.setAttribute('aria-current', 'page'); else button.removeAttribute('aria-current');
  });
  views.forEach(element => element.classList.toggle('active', element.id === `view-${view}`));
  const copy = {
    live: ['Live', 'Running work, receiver status, and channel mixer'],
    band: ['Band monitor', 'Whole-band channel audio and tone detection'],
	rfmonitor: ['RF monitor', 'Live spectrum and waterfall for every active receiver'],
    analyzer: ['Spectrum analyzer', 'Fast full-range sweeps and accumulated RF peaks'],
    fpv: ['FPV video', 'Low-latency analog NTSC and PAL receiver'],
    tuner: ['Tuner', 'Direct tuning, spectrum, and waterfall'],
    activity: ['Activity', 'Received signals and event history'],
    explore: ['Explore', 'Activity patterns, collection locations, and reference evidence'],
    mapper: ({overview:['Mapper overview','Live jobs, receivers, spectrum, and throughput'],discovery:['Discovery','High-throughput RF activity collection'],identify:['Identify','Focused decoding and signal identification'],analysis:['Analyze','Process stored captures and inspect live results'],schedule:['Mapper schedule','Timed collection, identification, and offline compute'],results:['Mapper results','Search, verify, export, and sync collected activity']}[state.mapperPage]||['Mapper','Wide-range activity survey']),
    profiles: ['Channels', 'Channel banks, scan ranges, and receiver roles'],
    decoders: ['Decoders', 'Dedicated decoder workspaces'],
    hardware: ['Hardware', 'Receivers and decoder tools'],
    settings: ['Settings', 'Server and local data'],
    desktop: ['Desktop', 'Full Linux applications on the touchscreen']
  }[view];
  if (!copy) return;
  $('#view-title').textContent = copy[0];
  $('#view-subtitle').textContent = copy[1];
  document.title = `${copy[0]} · GP-SDR`;
  if (view === 'tuner' || view === 'mapper') { drawSpectrum(); drawWaterfall(); if(view==='mapper')renderMapperRF(); }
	if(view==='rfmonitor')renderRFMonitor();
	if(view==='fpv')refreshFPV();
 if(['mapper','analyzer','live'].includes(view))void refreshMapperRecords(true);
}

function setMapperPage(page){
  state.mapperPage=['overview','discovery','identify','analysis','schedule','results'].includes(page)?page:'overview';localStorage.setItem('gpsdr-mapper-page',state.mapperPage);
  if(state.mapperPage==='discovery'||state.mapperPage==='identify'){const value=state.mapperPage==='discovery'?'discovery':'decipher',radio=$(`#mapper-workflow input[value="${value}"]`);if(radio&&!radio.checked){radio.checked=true;radio.dispatchEvent(new Event('change',{bubbles:true}));}}
  if(state.mapperPage==='schedule')document.querySelector('.mapper-compute-panel')?.setAttribute('open','');
  setView('mapper');
}

async function refreshAll() {
  if (reconnectInFlight) return;
  reconnectInFlight = true;
  try {
    const access = await accessStatus();
    state.access=access;
    if (!access.authenticated) {
      $('#side-status').textContent = 'Sign in required';
      $('#side-status').title = access.passwordEnabled ? 'Enter the receiver password to continue.' : 'Password sign-in has not been configured.';
      return;
    }
    const [status, profiles, events, signals, devices, decoders, mixer, integrations, setup, p25Status, spectrum, spectra, rangeSync, localDatabase, localAI, localAIBenchmark, calibrations, characterization, mapper, mapperProgress, analysisStatus, remoteReceivers, capabilities, delivery] = await Promise.all([
      api('/api/status'), api('/api/profiles'), api('/api/events?limit=300'), api('/api/signals?limit=1000'),
      api('/api/devices'), api('/api/decoders'), api('/api/mixer'), api('/api/integrations'), api('/api/setup'),
      api('/api/p25/status'), api('/api/spectrum'), api('/api/spectra'), api('/api/range-sync'), api('/api/local-database'), api('/api/local-ai'), api('/api/local-ai/benchmark'), api('/api/calibrations'), api('/api/calibrations/characterization'), api('/api/mapper?summary=1'), api('/api/mapper/progress'), api('/api/analysis'), api('/api/remote-receivers'),api('/api/capabilities'),api('/api/release')
    ]);
    const safeProfiles=(profiles||[]).map(profile=>({...profile,ranges:Array.isArray(profile.ranges)?profile.ranges:[],channels:Array.isArray(profile.channels)?profile.channels:[],deviceAssignments:Array.isArray(profile.deviceAssignments)?profile.deviceAssignments:[],p25Systems:Array.isArray(profile.p25Systems)?profile.p25Systems:[],settings:profile.settings||{}}));
    Object.assign(state, { status, profiles: safeProfiles, events: events || [], signals: signals || [], devices: devices || [], decoders: decoders || [], mixer: mixer || [], integrations, setup, p25Status, spectrum, spectra: spectra || [], rangeSync, localDatabase, localAI, localAIBenchmark, calibrations: calibrations || [], characterization, mapper, mapperProgress, analysisStatus, remoteReceivers: remoteReceivers || [], capabilities,delivery });
    if (!state.selectedProfileID || !safeProfiles.some(profile => profile.id === state.selectedProfileID)) {
      state.selectedProfileID = status.activeProfileID || safeProfiles[0]?.id || null;
    }
    await refreshMapperRecords(false);
    render();
    document.body.classList.remove('server-offline');
    document.body.classList.remove('server-starting');
    clearTimeout(startupRetryTimer);
    $('#side-status').title = `Updated ${new Date().toLocaleTimeString()}`;
    clearTimeout(setupPollTimer);
    if (state.setup?.job?.state === 'installing') setupPollTimer = setTimeout(refreshAll, 1200);
  } catch (error) {
    if (error.status === 401) {
      try { showLogin(await api('/api/auth/status'), error.message); } catch (_) { toast(error.message, true); }
      $('#side-status').textContent = 'Sign in required';
      return;
    }
    const starting = error.message === 'GP-SDR is starting. The touchscreen is ready while saved radios, decoders, and models load.';
    $('#side-status').textContent = starting ? 'Starting' : 'Offline';
    $('#side-status').title = error.message;
    $('#side-dot').classList.remove('live');
    document.body.classList.toggle('server-offline', !starting);
    document.body.classList.toggle('server-starting', starting);
    if (starting) {
      clearTimeout(startupRetryTimer);
      startupRetryTimer = setTimeout(() => { void refreshAll(); }, 1000);
    } else if (navigator.onLine !== false) toast('GP-SDR connection lost; reconnecting…', true);
  } finally {
    reconnectInFlight = false;
  }
}

function scheduleReconnect() {
  clearTimeout(reconnectTimer);
  if (navigator.onLine === false) {
    $('#side-status').textContent = 'Network offline';
    document.body.classList.add('server-offline');
    return;
  }
  $('#side-status').textContent = 'Reconnecting';
  reconnectTimer = setTimeout(() => { void refreshAll(); }, 350);
}

window.addEventListener('offline', scheduleReconnect);
window.addEventListener('online', scheduleReconnect);

function render() {
  renderStatus(); renderLiveOverview(); renderProfileSelect(); renderLatest(); renderMixer(); renderBandMonitor(); renderSignals();
  renderEvents(); renderProfiles(); renderHardware(); renderCharacterization(); renderIntegrations(); renderRadioReferenceSettings(); renderRangeSync(); renderLocalDatabase(); renderLocalAI(); renderTuner(); updateReceiverCapabilityControls(); renderDecoders(); renderMapper(); renderRFMonitor(); renderSpectrumAnalyzer(); renderMissingComponents(); drawSpectrum(); drawWaterfall();
}

function drawReceiverSpectrum(canvas,snapshot){const rect=canvas.getBoundingClientRect(),ratio=devicePixelRatio||1,width=Math.max(320,Math.floor(rect.width*ratio)),height=Math.max(120,Math.floor(170*ratio));if(canvas.width!==width||canvas.height!==height){canvas.width=width;canvas.height=height;}const ctx=canvas.getContext('2d'),bins=snapshot.binsDBFS||[];ctx.clearRect(0,0,width,height);ctx.fillStyle='#080b0f';ctx.fillRect(0,0,width,height);if(!bins.length)return;ctx.beginPath();bins.forEach((value,index)=>{const x=index/Math.max(1,bins.length-1)*width,y=Math.max(0,Math.min(height,(1-(value+120)/110)*height));index?ctx.lineTo(x,y):ctx.moveTo(x,y);});ctx.strokeStyle='#4dd6aa';ctx.lineWidth=Math.max(1,ratio);ctx.stroke();ctx.lineTo(width,height);ctx.lineTo(0,height);ctx.closePath();ctx.fillStyle='rgba(77,214,170,.10)';ctx.fill();}
function drawReceiverWaterfall(canvas,snapshot){const rect=canvas.getBoundingClientRect(),ratio=devicePixelRatio||1,width=Math.max(320,Math.floor(rect.width*ratio)),height=Math.max(90,Math.floor(120*ratio));if(canvas.width!==width||canvas.height!==height){canvas.width=width;canvas.height=height;}let history=receiverWaterfalls.get(snapshot.deviceID);if(!history)history={last:'',rows:[]};if(history.last!==snapshot.capturedAt&&snapshot.binsDBFS?.length){history.last=snapshot.capturedAt;history.rows.unshift([...snapshot.binsDBFS]);history.rows=history.rows.slice(0,80);receiverWaterfalls.set(snapshot.deviceID,history);}const ctx=canvas.getContext('2d');ctx.fillStyle='#05070a';ctx.fillRect(0,0,width,height);if(!history.rows.length)return;const sourceWidth=history.rows.reduce((count,row)=>Math.max(count,row.length),1),image=ctx.createImageData(sourceWidth,80);history.rows.forEach((row,y)=>row.forEach((value,x)=>{const [red,green,blue]=waterfallColor(value),offset=(y*sourceWidth+x)*4;image.data[offset]=red;image.data[offset+1]=green;image.data[offset+2]=blue;image.data[offset+3]=255;}));const scratch=document.createElement('canvas');scratch.width=sourceWidth;scratch.height=80;scratch.getContext('2d').putImageData(image,0,0);ctx.imageSmoothingEnabled=false;ctx.drawImage(scratch,0,0,width,height);}
function renderRFMonitor(){const root=$('#rf-monitor-grid');if(!root)return;const items=state.spectra||[],now=Date.now();$('#rf-monitor-state').textContent=items.length?`${items.length} receiver${items.length===1?'':'s'}`:'Waiting';$('#rf-monitor-state').className=`chip ${items.length?'ready':''}`;root.className=items.length?'rf-monitor-grid':'rf-monitor-grid empty-state compact';root.innerHTML=items.length?items.map((snapshot,index)=>{const device=state.devices.find(item=>item.id===snapshot.deviceID),age=Math.max(0,(now-new Date(snapshot.capturedAt))/1000);return `<article class="rf-monitor-card"><div><strong>${escapeHTML(device?receiverLabel(device):snapshot.deviceID)}</strong><small>${formatFrequency(snapshot.startFrequencyHz)} – ${formatFrequency(snapshot.endFrequencyHz)} · ${(snapshot.sampleRateHz/1e6).toFixed(2)} MS/s · ${age<2?'live':`${Math.round(age)}s old`}</small></div><label>Spectrum</label><canvas data-spectrum-index="${index}" height="170"></canvas><label>Waterfall</label><canvas class="rf-waterfall" data-waterfall-index="${index}" height="120"></canvas><div class="frequency-axis"><span>${formatFrequency(snapshot.startFrequencyHz)}</span><span>${formatFrequency(snapshot.centerFrequencyHz)}</span><span>${formatFrequency(snapshot.endFrequencyHz)}</span></div></article>`;}).join(''):'Start a receiver or Mapper job to watch it here.';items.forEach((snapshot,index)=>{drawReceiverSpectrum(root.querySelector(`[data-spectrum-index="${index}"]`),snapshot);drawReceiverWaterfall(root.querySelector(`[data-waterfall-index="${index}"]`),snapshot);});}

function analyzerJobs(){
  const jobs=state.mapper?.jobs||[],known=new Set(analyzerJobIDs);
  for(const job of jobs)if(String(job.name||'').startsWith('Spectrum analyzer ·')&&!analyzerIgnoredJobIDs.has(job.id))known.add(job.id);
  analyzerJobIDs=[...known];localStorage.setItem('gpsdr-analyzer-jobs',JSON.stringify(analyzerJobIDs));
  return jobs.filter(job=>known.has(job.id)&&!analyzerIgnoredJobIDs.has(job.id));
}

function analyzerRecords(){
  const ids=new Set(analyzerJobs().map(job=>job.id));
  return (state.mapper?.records||[]).filter(record=>(record.jobIDs||[]).some(id=>ids.has(id)));
}

function updateAnalyzerRange(){
  const full=$('#analyzer-full-range')?.checked,all=$('#analyzer-all')?.checked,select=$('#analyzer-device'),device=state.devices.find(item=>item.id===select?.value),radios=all?state.devices.filter(item=>item.connected&&item.available):device?[device]:[];
  if(select)select.disabled=!!all;
  for(const id of ['analyzer-start','analyzer-end'])if($('#'+id))$('#'+id).disabled=!!full;
  if(full&&radios.length){$('#analyzer-start').value=(Math.min(...radios.map(item=>item.frequencyMinimumHz||1e6))/1e6).toFixed(3);$('#analyzer-end').value=(Math.max(...radios.map(item=>item.frequencyMaximumHz||6e9))/1e6).toFixed(3);}
  const limit=radios.length?Math.min(...radios.map(item=>item.sampleRateLimit||20e6)):20e6;
  for(const option of $('#analyzer-rate')?.options||[])option.disabled=Number(option.value)>limit||(Number(option.value)>0&&radios.some(item=>item.kind==='HackRF')&&Number(option.value)<8e6);
  if($('#analyzer-rate')?.selectedOptions[0]?.disabled)$('#analyzer-rate').value='0';
}

function drawAnalyzerTrace(canvas,records,start,end){
  if(!canvas||end<=start)return;const rect=canvas.getBoundingClientRect(),scale=devicePixelRatio||1,width=Math.max(320,rect.width||900),height=300,pad={left:48,right:12,top:12,bottom:26},plotWidth=width-pad.left-pad.right,plotHeight=height-pad.top-pad.bottom,floor=-120,ceiling=-15;canvas.width=width*scale;canvas.height=height*scale;const ctx=canvas.getContext('2d');ctx.scale(scale,scale);ctx.fillStyle='#05090e';ctx.fillRect(0,0,width,height);ctx.font='11px system-ui';for(let i=0;i<=5;i++){const db=ceiling-(ceiling-floor)*i/5,y=pad.top+plotHeight*i/5;ctx.strokeStyle='#202936';ctx.beginPath();ctx.moveTo(pad.left,y);ctx.lineTo(width-pad.right,y);ctx.stroke();ctx.fillStyle='#8290a2';ctx.fillText(`${Math.round(db)} dB`,4,y+4);}for(let i=0;i<=6;i++){const x=pad.left+plotWidth*i/6,frequency=start+(end-start)*i/6;ctx.strokeStyle='#18212c';ctx.beginPath();ctx.moveTo(x,pad.top);ctx.lineTo(x,pad.top+plotHeight);ctx.stroke();const label=formatFrequency(frequency),labelWidth=ctx.measureText(label).width;ctx.fillStyle='#8290a2';ctx.fillText(label,Math.max(pad.left,Math.min(width-pad.right-labelWidth,x-labelWidth/2)),height-7);}const bins=Math.max(256,Math.floor(plotWidth)),levels=new Float64Array(bins),noise=new Float64Array(bins);levels.fill(floor);noise.fill(floor);for(const record of records){if(record.frequencyHz<start||record.frequencyHz>end)continue;const index=Math.max(0,Math.min(bins-1,Math.round((record.frequencyHz-start)/(end-start)*(bins-1)))),noiseLevel=Number(record.noiseDBFS);if(Number.isFinite(noiseLevel))noise[index]=Math.max(noise[index],noiseLevel);const observed=record.hits>0?Number(record.strongestDBFS):noiseLevel;if(Number.isFinite(observed))levels[index]=Math.max(levels[index],observed);}let lastNoise=floor;for(let i=0;i<bins;i++){if(noise[i]>floor)lastNoise=noise[i];else noise[i]=lastNoise;if(levels[i]<=floor)levels[i]=noise[i];}let nextNoise=floor;for(let i=bins-1;i>=0;i--){if(noise[i]>floor)nextNoise=noise[i];else noise[i]=nextNoise;if(levels[i]<=floor)levels[i]=noise[i];}const yFor=value=>pad.top+plotHeight*(1-(Math.max(floor,Math.min(ceiling,value))-floor)/(ceiling-floor));ctx.beginPath();for(let i=0;i<bins;i++){const x=pad.left+plotWidth*i/(bins-1),y=yFor(noise[i]);i?ctx.lineTo(x,y):ctx.moveTo(x,y);}ctx.strokeStyle='#52708a';ctx.lineWidth=1;ctx.stroke();ctx.beginPath();for(let i=0;i<bins;i++){const x=pad.left+plotWidth*i/(bins-1),y=yFor(levels[i]);i?ctx.lineTo(x,y):ctx.moveTo(x,y);}ctx.strokeStyle='#63d7b5';ctx.lineWidth=1.5;ctx.stroke();ctx.lineTo(width-pad.right,pad.top+plotHeight);ctx.lineTo(pad.left,pad.top+plotHeight);ctx.closePath();ctx.fillStyle='rgba(77,214,170,.11)';ctx.fill();if(!records.length){ctx.fillStyle='#8290a2';ctx.font='13px system-ui';ctx.fillText('Waiting for sampled spectrum data',pad.left+12,pad.top+24);}}

function renderSpectrumAnalyzer(){
  const root=$('#analyzer-graphs');if(!root)return;const connected=state.devices.filter(item=>item.connected&&item.available),select=$('#analyzer-device'),previous=select.value,signature=connected.map(item=>item.id).join();if(select.dataset.signature!==signature){select.innerHTML=connected.map(item=>`<option value="${escapeHTML(item.id)}">${escapeHTML(receiverLabel(item,connected))}</option>`).join('')||'<option value="">No receiver</option>';select.dataset.signature=signature;if(connected.some(item=>item.id===previous))select.value=previous;updateAnalyzerRange();}
  const jobs=analyzerJobs(),active=jobs.filter(job=>job.state==='running'||job.state==='stopping'),records=analyzerRecords(),selectedDevices=[...new Set(jobs.map(job=>job.config?.deviceID).filter(Boolean))],start=jobs.length?Math.min(...jobs.map(job=>job.config.startHz||Infinity)):Number($('#analyzer-start').value)*1e6,end=jobs.length?Math.max(...jobs.map(job=>job.config.endHz||0)):Number($('#analyzer-end').value)*1e6;
  $('#analyzer-state').textContent=active.length?`${active.length} sweeping`:'Idle';$('#analyzer-state').className=`chip ${active.length?'ready':''}`;$('#analyzer-receivers').textContent=String(active.length||selectedDevices.length);$('#analyzer-peaks').textContent=String(records.length);$('#analyzer-checks').textContent=jobs.reduce((sum,job)=>sum+Number(job.progress?.checksCompleted||0),0).toLocaleString();$('#analyzer-passes').textContent=jobs.reduce((sum,job)=>sum+Number(job.progress?.passesCompleted||0),0).toLocaleString();$('#analyzer-range-label').textContent=Number.isFinite(start)&&end>start?`${formatFrequency(start)} – ${formatFrequency(end)} · maximum observed level retained`:'No sweep data';$('#analyzer-stop').disabled=!active.length;$('#analyzer-save').disabled=!records.length;
  root.className=records.length?'analyzer-graphs':'analyzer-graphs empty-state compact';root.innerHTML=records.length?`<article class="analyzer-graph"><header><strong>${selectedDevices.length>1?'Combined receivers':escapeHTML(receiverLabel(state.devices.find(item=>item.id===selectedDevices[0])||{name:'Spectrum'}))}</strong><small>${records.length} frequency bins · max hold</small></header><canvas data-analyzer-graph="0" height="420"></canvas></article>`:'Start a sweep to build the wide spectrum.';if(records.length)drawAnalyzerTrace(root.querySelector('[data-analyzer-graph="0"]'),records,start,end);
  const live=$('#analyzer-live-grid'),snapshots=(state.spectra||[]).filter(snapshot=>selectedDevices.includes(snapshot.deviceID));live.className=snapshots.length?'rf-monitor-grid':'rf-monitor-grid empty-state compact';live.innerHTML=snapshots.length?snapshots.map((snapshot,index)=>`<article class="rf-monitor-card"><div><strong>${escapeHTML(receiverLabel(state.devices.find(item=>item.id===snapshot.deviceID)||{name:snapshot.deviceID}))}</strong><small>${formatFrequency(snapshot.startFrequencyHz)} – ${formatFrequency(snapshot.endFrequencyHz)} · ${(snapshot.sampleRateHz/1e6).toFixed(2)} MS/s</small></div><canvas data-analyzer-live="${index}" height="170"></canvas><div class="frequency-axis"><span>${formatFrequency(snapshot.startFrequencyHz)}</span><span>${formatFrequency(snapshot.centerFrequencyHz)}</span><span>${formatFrequency(snapshot.endFrequencyHz)}</span></div></article>`).join(''):'Live slices appear while assigned receivers sweep.';snapshots.forEach((snapshot,index)=>drawReceiverSpectrum(live.querySelector(`[data-analyzer-live="${index}"]`),snapshot));
}

function analyzerDraft(device,startHz,endHz,name){return {id:'',name,config:{mode:'discovery',preferredMode:'auto',preferredDecoder:'auto',deviceID:device.id,useAllReceivers:false,startHz,endHz,stepHz:Number($('#analyzer-step').value),detectionBandwidthHz:Number($('#analyzer-bandwidth').value)||0,dwellMilliseconds:100,sampleRateHz:Number($('#analyzer-rate').value)||0,concurrentChannels:512,gainMode:'auto',ampMode:'auto',sensitivity:'auto',noiseMarginDB:Number($('#analyzer-margin').value)||8,capturePolicy:'channel',rejectedIQPolicy:'delete',transcribe:false,analysisPolicy:'manual',identifyMinimumHits:2,identifyHitSource:'discovery'}};}
async function startSpectrumAnalyzer(){const connected=state.devices.filter(item=>item.connected&&item.available),all=$('#analyzer-all').checked,chosen=all?connected:connected.filter(item=>item.id===$('#analyzer-device').value);if(!chosen.length)throw new Error('Connect and select a receiver first');const full=$('#analyzer-full-range').checked,requestedStart=Number($('#analyzer-start').value)*1e6,requestedEnd=Number($('#analyzer-end').value)*1e6;if(!full&&(!Number.isFinite(requestedStart)||!Number.isFinite(requestedEnd)||requestedEnd<=requestedStart))throw new Error('Enter a valid start and end frequency');const stamp=new Date().toLocaleString(),started=[];for(const device of chosen){const startHz=full?device.frequencyMinimumHz:Math.max(requestedStart,device.frequencyMinimumHz||requestedStart),endHz=full?device.frequencyMaximumHz:Math.min(requestedEnd,device.frequencyMaximumHz||requestedEnd);if(!(endHz>startHz))continue;const draft=analyzerDraft(device,startHz,endHz,`Spectrum analyzer · ${stamp} · ${receiverLabel(device,connected)}`),job=await api('/api/mapper/jobs',{method:'POST',body:JSON.stringify(draft)});await api('/api/mapper/jobs/start',{method:'POST',body:JSON.stringify({id:job.id})});started.push(job.id);}if(!started.length)throw new Error('The selected range is outside the connected receivers’ tuning limits');analyzerJobIDs=[...new Set([...analyzerJobIDs,...started])];localStorage.setItem('gpsdr-analyzer-jobs',JSON.stringify(analyzerJobIDs));toast(`${started.length} spectrum ${started.length===1?'sweep':'sweeps'} started`);await refreshAll();}
async function queueAnalyzerPeaks(){const records=analyzerRecords().filter(record=>analyzerSelectedPeaks.has(String(record.frequencyHz))).slice(0,100);if(!records.length)return;for(const record of records){const deviceID=(record.deviceIDs||[]).find(id=>state.devices.some(device=>device.id===id&&device.connected&&device.available))||$('#analyzer-device').value;await api('/api/mapper/jobs',{method:'POST',body:JSON.stringify({id:'',name:`Spectrum peak Identify · ${(record.frequencyHz/1e6).toFixed(6)} MHz`,config:{mode:'decipher',preferredMode:'auto',preferredDecoder:'auto',deviceID,startHz:record.frequencyHz,endHz:record.frequencyHz,stepHz:12500,decipherListenSeconds:60,sampleRateHz:0,concurrentChannels:1,gainMode:'auto',ampMode:'auto',sensitivity:'auto',noiseMarginDB:Number($('#analyzer-margin').value)||8,identifyMinimumHits:1,identifyHitSource:'all',identifyMinimumOccupancy:0,capturePolicy:'channel',rejectedIQPolicy:'delete',transcribe:true,analysisPolicy:'live'}})});}analyzerSelectedPeaks.clear();toast(`${records.length} ${records.length===1?'peak':'peaks'} added to the Identify queue`);await refreshAll();}
function saveAnalyzerCSV(){const params=new URLSearchParams({job:analyzerJobs().map(job=>job.id).join(','),sort:'frequency'});if(serverToken)params.set('token',serverToken);window.location.href='/api/mapper/records.csv?'+params;}
function saveAnalyzerCSVLegacy(){const rows=analyzerRecords();if(!rows.length)return;const cells=[['frequency_mhz','strongest_dbfs','noise_dbfs','snr_db','hits','checks','occupancy_percent','receiver_ids','first_seen','last_seen'],...rows.map(record=>[(record.frequencyHz/1e6).toFixed(6),record.strongestDBFS,record.noiseDBFS,(record.strongestDBFS-record.noiseDBFS).toFixed(1),record.hits,record.checks,(record.occupancy*100).toFixed(2),(record.deviceIDs||[]).join('|'),record.firstSeen,record.lastSeen])],csv=cells.map(row=>row.map(value=>`"${String(value??'').replaceAll('"','""')}"`).join(',')).join('\n'),url=URL.createObjectURL(new Blob([csv],{type:'text/csv'})),link=document.createElement('a');link.href=url;link.download=`gp-sdr-spectrum-${new Date().toISOString().replaceAll(':','-')}.csv`;link.click();setTimeout(()=>URL.revokeObjectURL(url),1000);}

let analyzerStatus={running:false,binsDBFS:[],startHz:0,endHz:0,sweeps:0,slices:0,deviceIDs:[]},analyzerView={startHz:0,endHz:0};
function analyzerVisibleRange(){const start=analyzerStatus.startHz||Number($('#analyzer-start').value)*1e6,end=analyzerStatus.endHz||Number($('#analyzer-end').value)*1e6;return analyzerView.endHz>analyzerView.startHz?analyzerView:{startHz:start,endHz:end};}
function analyzerDisplayRecords(){const bins=analyzerStatus.binsDBFS||[],fullStart=analyzerStatus.startHz,fullEnd=analyzerStatus.endHz;if(!bins.length||fullEnd<=fullStart)return[];return bins.map((level,index)=>({frequencyHz:fullStart+(fullEnd-fullStart)*index/Math.max(1,bins.length-1),strongestDBFS:Number(level),noiseDBFS:Number(level),hits:1}));}
function renderSpectrumAnalyzer(){
  const root=$('#analyzer-graphs');if(!root)return;const connected=state.devices.filter(item=>item.connected&&item.available),select=$('#analyzer-device'),previous=select.value,signature=connected.map(item=>item.id).join();if(select.dataset.signature!==signature){select.innerHTML=connected.map(item=>`<option value="${escapeHTML(item.id)}">${escapeHTML(receiverLabel(item,connected))}</option>`).join('')||'<option value="">No receiver</option>';select.dataset.signature=signature;if(connected.some(item=>item.id===previous))select.value=previous;updateAnalyzerRange();}
  const records=analyzerDisplayRecords(),range=analyzerVisibleRange(),assigned=analyzerStatus.deviceIDs||[];$('#analyzer-state').textContent=analyzerStatus.running?'Sweeping':'Idle';$('#analyzer-state').className=`chip ${analyzerStatus.running?'ready':''}`;$('#analyzer-receivers').textContent=String(assigned.length);$('#analyzer-peaks').textContent=String(records.length);$('#analyzer-checks').textContent=Number(analyzerStatus.slices||0).toLocaleString();$('#analyzer-passes').textContent=Number(analyzerStatus.sweeps||0).toLocaleString();$('#analyzer-range-label').textContent=range.endHz>range.startHz?`${formatFrequency(range.startHz)} – ${formatFrequency(range.endHz)} · scroll to zoom · drag to pan`:'No sweep data';$('#analyzer-stop').disabled=!analyzerStatus.running;$('#analyzer-save').disabled=!records.length;
  root.className=records.length?'analyzer-graphs':'analyzer-graphs empty-state compact';root.innerHTML=records.length?`<article class="analyzer-graph"><canvas id="analyzer-canvas" height="420"></canvas></article>`:'Start a sweep to build the live spectrum.';if(records.length){const visible=records.filter(item=>item.frequencyHz>=range.startHz&&item.frequencyHz<=range.endHz);drawAnalyzerTrace($('#analyzer-canvas'),visible,range.startHz,range.endHz);}
}
async function startSpectrumAnalyzer(){
  const connected=state.devices.filter(item=>item.connected&&item.available),chosen=$('#analyzer-all').checked?connected:connected.filter(item=>item.id===$('#analyzer-device').value);
  if(!chosen.length)throw new Error('Connect and select a receiver first');
  const full=$('#analyzer-full-range').checked;
  const requestedStart=Number($('#analyzer-start').value)*1e6,requestedEnd=Number($('#analyzer-end').value)*1e6;
  if(!full&&(!Number.isFinite(requestedStart)||!Number.isFinite(requestedEnd)||requestedEnd<=requestedStart))throw new Error('Enter a valid start and end frequency');
  const ranges=chosen.map(device=>({device,startHz:full?Number(device.frequencyMinimumHz):Math.max(requestedStart,Number(device.frequencyMinimumHz)||requestedStart),endHz:full?Number(device.frequencyMaximumHz):Math.min(requestedEnd,Number(device.frequencyMaximumHz)||requestedEnd)})).filter(item=>item.endHz>item.startHz);
  if(!ranges.length)throw new Error('The selected range is outside the connected receivers’ tuning limits');
  const startHz=Math.min(...ranges.map(item=>item.startHz)),endHz=Math.max(...ranges.map(item=>item.endHz));
  analyzerView={startHz,endHz};
  analyzerStatus=await api('/api/spectrum-analyzer/start',{method:'POST',body:JSON.stringify({deviceIDs:ranges.map(item=>item.device.id),startHz,endHz,sampleRateHz:Number($('#analyzer-rate').value)||0,binCount:Number($('#analyzer-step').value)||4096})});
  renderSpectrumAnalyzer();toast('Live spectrum sweep started');
}
function saveAnalyzerCSV(){const records=analyzerDisplayRecords();if(!records.length)return;const csv=['frequency_hz,level_dbfs',...records.map(item=>`${Math.round(item.frequencyHz)},${item.strongestDBFS.toFixed(2)}`)].join('\n'),url=URL.createObjectURL(new Blob([csv],{type:'text/csv'})),link=document.createElement('a');link.href=url;link.download=`gp-sdr-spectrum-${new Date().toISOString().replaceAll(':','-')}.csv`;link.click();setTimeout(()=>URL.revokeObjectURL(url),1000);}

function liveAnalysisText(work) {
  if (!work) return 'Live adaptive activity is unavailable.';
  const active = work.active || [];
  const target = name => ({home:'Home PC', local:'Local model', station:'Station'})[name] || '';
  const activity = active.length
    ? active.map(item => [formatFrequency(item.frequencyHz), item.stage, target(item.target)].filter(Boolean).join(' · ')).join(' / ')
    : 'No direct live work in flight';
  const counts = `${work.modelSuccess||0} model results saved · ${work.failed||0} failures · ${work.deferred||0} sent to retry queue · ${work.canceled||0} canceled · ${work.overflow||0} left for stored analysis`;
  const updates = [['Latest saved',work.latestSuccess],['Latest failure',work.latestFailure],['Latest deferred',work.latestDeferred]]
    .filter(([,outcome]) => outcome)
    .map(([label,outcome]) => [label, new Date(outcome.at).toLocaleTimeString(), target(outcome.target), outcome.note].filter(Boolean).join(' · '));
  return [`Live adaptive · ${activity}`, `Since server start · ${counts}`, ...updates].join('. ');
}

function renderLocalAI(){
  const status=state.localAI,form=$('#local-ai-form');if(!status||!form)return;const config=status.config||{},focused=form.contains(document.activeElement)||form.dataset.dirty==='true';
  if(!focused){$('#local-ai-profile').value=config.profile||'lightweight';$('#local-ai-model').value=config.model||'qwen2.5:1.5b';$('#local-ai-context').value=String(config.contextLength||0);$('#local-ai-endpoint').value=config.endpoint||'http://127.0.0.1:11434';$('#local-ai-confidence').value=String(config.minimumConfidence||55);}
  const models=status.models||[],modelList=$('#local-ai-models');modelList.replaceChildren(...models.map((model,index)=>{const option=document.createElement('option');option.value=model.name;const lower=model.name.toLowerCase();option.label=lower.includes('9b')?'Fast batch':lower.includes('35b')?'High quality':lower.includes('122b')?'Deep · slow':lower.includes('coder')?'Structured alternate':`Available ${index+1}`;return option;}));
	const benchmarkModels=$('#local-ai-benchmark-models'),priorBenchmarkModels=[...benchmarkModels.selectedOptions].map(option=>option.value);if(!benchmarkModels.matches(':focus')){benchmarkModels.replaceChildren(...models.map(model=>{const option=document.createElement('option');option.value=model.name;option.textContent=`${model.name}${model.sizeBytes?` · ${formatBytes(model.sizeBytes)}`:''}`;option.selected=priorBenchmarkModels.length?priorBenchmarkModels.includes(model.name):(model.name===config.model||model.name.toLowerCase().includes('9b'));return option;}));}
  const selected=models.find(model=>model.name===config.model),hint=$('#local-ai-model-hint');hint.textContent=selected?`${selected.parameterSize||'Model'}${selected.quantization?` · ${selected.quantization}`:''} · ${selected.sizeBytes?formatBytes(selected.sizeBytes):'available on server'}`:models.length?`${models.length} generation models available · custom names are also accepted`:'Choose speed or depth; availability comes from the selected Ollama server.';
  const mode=$('#compute-mode');if(mode&&document.activeElement!==mode)mode.value=config.computeMode||(config.remoteEnabled?'auto':config.enabled?'local':'off');
  $('#compute-status').textContent=status.computeTarget==='home'?(config.computeMode==='auto'?'Home PC ready · preferred automatically, with local fallback.':'Home PC ready · live and saved model requests use the PC.'):status.computeTarget==='waiting'?`${status.home?.note||'Home PC unavailable'} · Evidence stays queued.`:status.computeTarget==='off'?'Model analysis is off. RF capture and decoding continue.':`${config.computeMode==='auto'?(status.home?.note||'Home PC unavailable')+' · ':''}Local compute selected on this receiver.`;
  const count=Number(status.learning?.count||0),badge=$('#local-ai-state');badge.textContent=status.state==='ready'?`Ready · ${count} learned`:status.state==='setup'?'Runtime needed':status.state==='waiting'?'Waiting for home PC':status.state==='error'?'Error':count?`Off · ${count} learned`:'Off';badge.className=`chip ${status.state==='ready'?'ready':status.state==='error'?'warning':''}`;$('#local-ai-detail').textContent=`${status.note||'Local evidence analysis is off.'} · ${count} user-confirmed ${count===1?'sample':'samples'}.${status.remoteQueue?` Saved model retry queue · ${status.remoteQueue?.pending||0} pending · ${status.remoteQueue?.running||0} processing · ${status.remoteQueue?.retry||0} retrying · ${status.remoteQueue?.applied||0} applied · ${Math.max(0,(status.remoteQueue?.complete||0)-(status.remoteQueue?.applied||0))} awaiting application. Metadata only.${status.remoteQueue?.lastError?` Last issue: ${status.remoteQueue.lastError}`:''}`:''}`;form.querySelectorAll('input,select,button').forEach(control=>control.disabled=!status.canManage);const exportLink=$('#local-ai-export');exportLink.href=`/api/local-ai/learning/export${serverToken?`?token=${encodeURIComponent(serverToken)}`:''}`;exportLink.classList.toggle('disabled',!count);
  const liveDetail = $('#local-ai-live-detail');
  if (liveDetail) liveDetail.textContent = liveAnalysisText(status.liveAnalysis);
	const benchmark=state.localAIBenchmark||{},benchmarkButton=$('#local-ai-benchmark'),results=$('#local-ai-benchmark-results');benchmarkButton.disabled=!status.canManage||benchmark.running||!models.length;benchmarkButton.textContent=benchmark.running?`Testing ${benchmark.current||'models'}…`:'Run benchmark';results.className=benchmark.results?.length?'benchmark-results':'benchmark-results empty-state compact';results.innerHTML=benchmark.results?.length?benchmark.results.map(item=>`<div><strong>${escapeHTML(item.model)}</strong><span>${Math.round(item.groundedPercent)}% grounded · ${Math.round(item.structuredPercent)}% valid JSON · ${Math.round(item.averageMillis)} ms/case</span></div>`).join(''):(benchmark.running?'Benchmark starting…':'No benchmark run yet.');
}

function renderMissingComponents() {
  const dialog=$('#missing-components-dialog'), list=$('#missing-components-list');
  if(!dialog||!list||!state.setup?.components)return;
  const missing=state.setup.components.filter(item=>item.state!=='ready'&&item.id!=='radioreference');
  if(!missing.length){if(dialog.open)dialog.close();return;}
  const signature=`${state.status?.version||''}:`+missing.map(item=>item.id).sort().join(',');
  list.innerHTML=missing.map(item=>`<div class="missing-component-row"><span><strong>${escapeHTML(item.name)}</strong><small>${escapeHTML(item.guide||item.note||'Optional feature')}</small></span>${setupActions(item.id)}</div>`).join('');
  dialog.dataset.signature=signature;
  if(!dialog.open&&localStorage.getItem('gpsdr-ignored-components')!==signature&&sessionStorage.getItem('gpsdr-dismissed-components')!==signature) requestAnimationFrame(()=>{if(!dialog.open)dialog.showModal();});
}

function renderLocalDatabase(){const status=state.localDatabase;if(!status)return;const badge=$('#local-db-state');badge.textContent=status.scanning?'Scanning':status.lastError?'Needs attention':status.lastScan?'Ready':status.folder?'Waiting':'Not configured';badge.className=`chip ${status.lastError?'warning':status.lastScan&&!status.scanning?'ready':''}`;$('#local-db-path').textContent=status.folder||'No folder selected.';$('#local-db-path').title=status.folder||'';if(!$('#local-db-form').contains(document.activeElement)&&$('#local-db-form').dataset.dirty!=='true')$('#local-db-folder').value=status.folder||'';$('#local-db-detail').textContent=status.scanning?'Scanning supported files…':status.lastError||`${status.files||0} files · ${status.profiles||0} profiles · ${status.channels||0} channels${status.skippedFiles?` · ${status.skippedFiles} skipped`:''}`;$('#local-db-scan').disabled=!status.folder||status.scanning||!status.canManage;$('#local-db-choose').disabled=status.scanning||!status.canManage;if(!status.canManage)$('#local-db-detail').textContent='Open the native GP-SDR app on the server to choose its local folder.';}

window.setLocalDatabaseFolder=async function(folder){try{state.localDatabase=await api('/api/local-database',{method:'PUT',body:JSON.stringify({folder})});renderLocalDatabase();toast('Local database folder saved');setTimeout(refreshAll,800);}catch(error){toast(error.message,true);}};

function setMapperLocation(latitude,longitude){const button=$('#mapper-current-location');$('#mapper-latitude').value=Number(latitude).toFixed(6);$('#mapper-longitude').value=Number(longitude).toFixed(6);$('#mapper-location').checked=true;button.textContent='Location added';button.dataset.locationSettings='';toast('Current location added');}
function mapperLocationError(message,settings=false){const button=$('#mapper-current-location');button.textContent=settings?'Open Location Settings':'Use current location';button.dataset.locationSettings=settings?'true':'';toast(message||'Could not read location',true);}
window.gpsdrNativeLocationResult=function(result){if(result?.status==='success')setMapperLocation(result.latitude,result.longitude);else mapperLocationError(result?.message,result?.settings);};

function renderRadioReferenceSettings() {
  const status=state.integrations?.radioReference, form=$('#rr-credentials-form'); if(!status||!form)return;
  const ready=status.state==='ready'; $('#rr-state').textContent=ready?'Ready':'Setup'; $('#rr-state').classList.toggle('ready',ready);
  const account=status.accountHint?` · ${status.accountHint}`:''; $('#rr-detail').textContent=`${status.credentialSource||'Not configured'}${account}${status.appKeyConfigured?' · app key saved':''}`;
  const local=status.canManage!==false; form.querySelectorAll('input,button').forEach(control=>control.disabled=!local); if(!local)$('#rr-detail').textContent='Use Settings on the GP-SDR computer to change protected credentials.';
}

function mapperFullyIdentified(record){const classification=String(record.protocolName||record.modulation||'').trim().toLowerCase();return !!record.identificationVerified&&!!String(record.name||'').trim()&&!!classification&&!['unknown','auto'].includes(classification)&&!classification.includes('candidate')&&!classification.includes('likely');}

function renderRecoveryRows(id,items,kind){
 const container=$(id);if(!container)return;
 const selected=new Set(Array.from(container.querySelectorAll('input:checked'),el=>el.value));
 const signature=JSON.stringify(items);if(container.dataset.signature===signature)return;
 container.dataset.signature=signature;container.replaceChildren();
 if(!items.length){container.textContent=kind==='analysis'?'No stored file failures.':'No saved audio transcription jobs.';return;}
 for(const item of items){
  const row=document.createElement('div'),label=document.createElement('label'),box=document.createElement('input'),detail=document.createElement('span');
  box.type='checkbox';box.value=item.id||item.eventID;box.checked=selected.has(box.value);box.disabled=kind==='transcription'&&item.state!=='failed';
  label.className='check-line';label.style.minHeight='44px';
  detail.textContent=kind==='analysis'?`${formatFrequency(item.frequencyHz)} · ${item.id} · ${item.analysisError||'Failed'}`:`${item.eventID} · ${item.state} · attempt ${item.attempts||0}${item.error?' · '+item.error:''}`;
  label.append(box,detail);row.append(label);container.append(row);
 }
}
async function retryRecoverySelection(kind){
 const container=kind==='analysis'?'#analysis-failures':'#transcription-jobs';
 const ids=Array.from($(container).querySelectorAll('input:checked'),el=>el.value);
 if(!ids.length){toast('Select failed files to retry',true);return;}
 try{state.analysisStatus=await api(kind==='analysis'?'/api/analysis/retry':'/api/transcription/retry',{method:'POST',body:JSON.stringify({ids})});renderDeferredAnalysis();toast(kind==='analysis'?'Selected files requeued; start analysis when ready':'Selected recordings queued for transcription');}catch(error){toast(error.message,true);}
}
function renderDeferredAnalysis(){
  const status=state.analysisStatus||{},active=status.active||[],current=active[0]||status.current||{},done=Number(status.completed||0)+Number(status.failed||0),total=Number(status.total||0),progress=total?Math.min(100,100*done/total):0;
  renderRecoveryRows('#analysis-failures',status.failures||[],'analysis');
  const transcriptJobs=status.transcription||[];
  renderRecoveryRows('#transcription-jobs',transcriptJobs.filter(job=>job.state==='failed'||job.state==='pending'||job.state==='running').concat(transcriptJobs.filter(job=>job.state==='complete'||job.state==='no_speech').slice(-10)).slice(0,50),'transcription');
  $('#transcription-summary').textContent=status.transcriptionError?`Queue storage error: ${status.transcriptionError}`:`${transcriptJobs.filter(job=>job.state==='pending'||job.state==='running').length} queued or running · ${transcriptJobs.filter(job=>job.state==='failed').length} failed · saved jobs survive monitoring Stop and restart. Latest 50 shown.`;
  $('#analysis-retry-selected').disabled=!!status.running;
  const set=(id,value)=>{const el=$(id);if(el)el.textContent=value;};
  set('#analysis-live-detail',liveAnalysisText(status.liveAnalysis));
  const stateChip=$('#analysis-state');if(stateChip){stateChip.textContent=status.running?'Running':status.pending?'Ready':'Idle';stateChip.className=`chip ${status.running?'ready':''}`;}
  set('#analysis-pending',String(status.pending||0));set('#analysis-file-progress',total?`${done} of ${total} files processed`:(status.pending?'Ready to process':'No stored captures queued'));
  set('#analysis-groups',String(status.groups||0));set('#analysis-group-progress',status.groups?`${status.groupsDone||0} of ${status.groups} groups concluded`:'Grouped by frequency + receive area');
  set('#analysis-completed',String(status.completed||0));set('#analysis-failed',`${status.failed||0} failed`);set('#analysis-elapsed',status.startedAt?compactDuration(status.elapsedSeconds||0):'—');set('#analysis-eta',status.etaSeconds!=null?`ETA ${compactDuration(status.etaSeconds)}`:'ETA —');
  const bar=$('#analysis-progress-bar');if(bar)bar.style.width=`${progress}%`;
  set('#analysis-frequency',current.frequencyHz?formatFrequency(current.frequencyHz):'—');set('#analysis-location',current.location||'Waiting for work');set('#analysis-stage',current.stage||'Idle');set('#analysis-current-file',current.files?`File ${current.file||0} of ${current.files} · ${current.eventID||''}`:'—');
  const activeList=$('#analysis-active-list');if(activeList)activeList.innerHTML=active.length?active.map(item=>`<div class="analysis-active-card"><span>${item.files?`${item.file||0}/${item.files}`:''}</span><strong>${escapeHTML(formatFrequency(item.frequencyHz))}</strong><small>${escapeHTML(item.stage||'working')} · ${escapeHTML(item.location||'location not recorded')}</small></div>`).join(''):'<div class="analysis-empty">No frequency groups are active.</div>';
  const concurrency=$('#analysis-concurrency');if(concurrency){concurrency.disabled=!!status.running;concurrency.title=status.running?`${status.concurrency||1} frequency groups are running in parallel`:'Frequency/location groups processed at the same time. Auto uses available CPU, capped at 8.';}
  for(const id of ['#analysis-run','#mapper-analysis-run']){const button=$(id);if(button)button.disabled=!!status.running||!status.pending;}for(const id of ['#analysis-stop','#mapper-analysis-stop']){const button=$(id);if(button)button.disabled=!status.running;}
  const consoleEl=$('#analysis-console'),entries=(status.log||[]).slice(analysisLogFloor);if(consoleEl){consoleEl.innerHTML=entries.length?entries.map(entry=>`<div class="analysis-log-line ${escapeHTML(entry.level||'info')}"><span class="time">${escapeHTML(new Date(entry.at).toLocaleTimeString())}</span><span>${entry.frequencyHz?escapeHTML(formatFrequency(entry.frequencyHz)):'—'}</span><span class="stage">${escapeHTML(entry.stage||'')}</span><span class="message">${escapeHTML(entry.message||'')}</span></div>`).join(''):`<div class="analysis-empty">${status.running?'Waiting for the next analysis update…':'Start analysis to process stored captures.'}</div>`;if(status.running)consoleEl.scrollTop=consoleEl.scrollHeight;}
}

function fieldCollectionJobs(){return (state.mapper?.jobs||[]).filter(job=>job.name.startsWith('Field collection ·'));}
function renderFieldCollection(){
 const jobs=fieldCollectionJobs(),panel=$('#field-collection-panel');panel.hidden=!jobs.length;
 const active=jobs.filter(job=>job.state==='running'||job.state==='stopping');
 $('#field-collection-detail').textContent=`${active.length} of ${jobs.length} receivers collecting · original IQ · analyze later`;
 $('#field-collection-start').disabled=!jobs.length||active.length===jobs.length;
 $('#field-collection-stop').disabled=!active.length;
}
async function controlFieldCollection(action){
 const jobs=fieldCollectionJobs(),errors=[];let changed=0;
 for(const job of jobs){const running=job.state==='running'||job.state==='stopping';if((action==='start'&&running)||(action==='stop'&&!running))continue;
  try{await api('/api/mapper/jobs/'+action,{method:'POST',body:JSON.stringify({id:job.id})});changed++;}catch(error){errors.push(job.name+': '+error.message);}
 }
 await refreshAll();toast(errors.length?errors.join(' · '):`${changed} field collection ${changed===1?'job':'jobs'} ${action==='start'?'started':'stopping'}`,!!errors.length);
}
$('#field-collection-start').addEventListener('click',()=>controlFieldCollection('start'));
$('#field-collection-stop').addEventListener('click',()=>controlFieldCollection('stop'));
let mapperReview={offset:0,limit:100,page:null,busy:false,error:'',request:0};
let mapperReviewTimer;
async function refreshMapperRecords(reset=false){
 if(!state.mapper||!['mapper','analyzer','live'].includes(state.view))return;
 if(state.view==='mapper'&&state.mapperPage!=='results')return;
 if(reset)mapperReview.offset=0;
 const request=++mapperReview.request,params=new URLSearchParams({limit:String(mapperReview.limit),offset:String(mapperReview.offset)});
 if(state.view==='mapper'){
  for(const [param,id] of [['q','mapper-filter-search'],['job','mapper-filter-job'],['device','mapper-filter-device'],['type','mapper-filter-type'],['state','mapper-filter-state'],['sort','mapper-sort']]){const value=$('#'+id)?.value||'';if(value)params.set(param,value)}
  if($('#mapper-filter-repeated')?.checked)params.set('repeated','1');
 }else if(state.view==='analyzer'){params.set('job',analyzerJobs().map(job=>job.id).join(','));params.set('sort','strongest');}
 if(mapperReview.offset&&mapperReview.page?.revision)params.set('revision',mapperReview.page.revision);
 mapperReview.busy=true;mapperReview.error='';
 try{
  const page=await api('/api/mapper/records?'+params);
  if(request!==mapperReview.request)return;
  mapperReview.page=page;state.mapper.records=page.records||[];
 }catch(error){
  if(request!==mapperReview.request)return;
  if(mapperReview.offset&&/results changed/.test(error.message)){mapperReview.offset=0;mapperReview.page=null;return refreshMapperRecords(false)}
  mapperReview.error=error.message;
 }finally{if(request===mapperReview.request){mapperReview.busy=false;if(state.view==='mapper')renderMapper();else if(state.view==='analyzer')renderSpectrumAnalyzer();else if(state.view==='live')renderLiveOverview();}}
}
function refreshMapperFilters(){clearTimeout(mapperReviewTimer);mapperReviewTimer=setTimeout(()=>void refreshMapperRecords(true),180);}
function renderMapper(){
 renderFieldCollection();
 const recoveryErrors=state.mapper?.recoveryErrors||{},recoveryWarning=$('#mapper-recovery-warning');
 recoveryWarning.hidden=!Object.keys(recoveryErrors).length;
 recoveryWarning.textContent=Object.keys(recoveryErrors).length?'Mapper recovery required. Collection and changes are paused to preserve unreadable snapshots. Repair storage or restore a checked backup, then restart. '+Object.values(recoveryErrors).join(' · '):'';
  const body=$('#mapper-body'); if(!body)return; const connected=state.devices.filter(d=>d.connected&&d.available),select=$('#mapper-device'),selected=select.value; const sig=connected.map(d=>d.id).join(); if(select.dataset.signature!==sig){select.innerHTML=connected.map(d=>`<option value="${escapeHTML(d.id)}">${escapeHTML(receiverLabel(d,connected))} · ${escapeHTML(d.kind)}</option>`).join('')||'<option value="">No receiver</option>';select.dataset.signature=sig;if(connected.some(d=>d.id===selected))select.value=selected;}
  updateMapperReceiverSelection();
  const m=state.mapper||{},jobs=m.jobs||[],jobNames=new Map(jobs.map(job=>[job.id,job.name])),deviceNames=new Map(state.devices.map(device=>[device.id,device.name]));
	const deferred=state.analysisStatus||{},analysisText=$('#mapper-analysis-status');if(analysisText)analysisText.textContent=deferred.running?`Computing · ${deferred.pending||0} queued · ${deferred.completed||0} complete`:(deferred.pending?`${deferred.pending} captures queued for compute`:'No deferred compute queued');if($('#mapper-analysis-run'))$('#mapper-analysis-run').disabled=!!deferred.running||!deferred.pending;if($('#mapper-analysis-stop'))$('#mapper-analysis-stop').disabled=!deferred.running;
	renderDeferredAnalysis();
  const jobFilter=$('#mapper-filter-job'),deviceFilter=$('#mapper-filter-device'),oldJob=jobFilter.value,oldDevice=deviceFilter.value;jobFilter.innerHTML='<option value="">All jobs</option>'+jobs.map(job=>`<option value="${escapeHTML(job.id)}">${escapeHTML(job.name)}</option>`).join('');deviceFilter.innerHTML='<option value="">All receivers</option>'+connected.map(device=>`<option value="${escapeHTML(device.id)}">${escapeHTML(receiverLabel(device,connected))}</option>`).join('');jobFilter.value=oldJob;deviceFilter.value=oldDevice;
 const allRecords=m.records||[],typeFilter=$('#mapper-filter-type'),oldType=typeFilter.value,types=mapperReview.page?.types||[];
 typeFilter.innerHTML='<option value="">All types</option>'+types.map(type=>`<option value="${escapeHTML(type)}">${escapeHTML(type)}</option>`).join('');typeFilter.value=oldType;
 const records=allRecords;
  // Keep the table responsive with large long-running surveys.  The complete
  // record set remains available for filtering and export; only the visible
  // table rows are capped to avoid creating thousands of DOM nodes at once.
  const visibleRecords=records.slice(0,250),rowHTML=visibleRecords.map(s=>{const key=encodeURIComponent(String(s.id||s.frequencyHz)),expanded=expandedMapperFrequencies.has(key),verified=mapperFullyIdentified(s),sendBlocked=!!m.config?.uploadVerifiedOnly&&!verified,sources=[...(s.jobIDs||[]).map(id=>jobNames.get(id)||id),...(s.deviceIDs||[]).map(id=>deviceNames.get(id)||id)];return `<tr class="mapper-result-row ${expanded?'expanded':''}" data-mapper-frequency="${key}"><td><button class="mapper-frequency-button" type="button" aria-expanded="${expanded}" title="Show identification and activity details"><i>›</i>${formatFrequency(s.frequencyHz)}</button></td><td>${escapeHTML(s.name||s.protocolName||'Unidentified')}${verified?'<small class="verified-identity">✓ Successfully identified</small>':s.location?.label?`<small>${escapeHTML(s.location.label)}</small>`:''}</td><td>${escapeHTML(s.protocolName||s.modulation||'Unknown')}</td><td>${s.hits} / ${s.checks} · ${(100*(s.occupancy||0)).toFixed(1)}%</td><td><span class="mapper-result-source">${escapeHTML(sources.join(' · ')||'Legacy Mapper')}</span></td><td>${timeAgo(s.lastSeen)}</td><td><button class="mapper-send-one" data-frequency-hz="${s.frequencyHz}" data-record-id="${escapeHTML(s.id||'')}" ${sendBlocked?'disabled':''} title="${sendBlocked?'Requires a nearby authoritative match or valid decoder frames':'Add this observation to the spreadsheet Additions Queue'}">Queue</button></td></tr><tr class="mapper-detail-row ${expanded?'':'hidden'}" data-mapper-detail="${key}"><td colspan="7">${mapperDetailHTML(s)}</td></tr>`;}).join('');
 const page=mapperReview.page,shown=records.length,total=page?.total??m.totalRecords??0,matched=page?.matched??shown;
 body.innerHTML=rowHTML||'<tr><td colspan="7">No mapped activity matches these filters</td></tr>';
 $('#mapper-count').title=`Observation history: ${formatBytes(m.observationBytes||0)} of ${formatBytes(m.observationLimitBytes||1073741824)}. Collection pauses at the limit; history is preserved.`;$('#mapper-count').textContent=mapperReview.error?'Results unavailable: '+mapperReview.error:mapperReview.busy?'Loading results…':`${matched.toLocaleString()} matches of ${total.toLocaleString()} stored observations`;
 const previous=$('#mapper-results-previous'),next=$('#mapper-results-next');if(previous)previous.disabled=mapperReview.busy||!mapperReview.offset;if(next)next.disabled=mapperReview.busy||page?.nextOffset===undefined;
 const position=$('#mapper-results-position');if(position)position.textContent=shown?`${mapperReview.offset+1}–${mapperReview.offset+shown} of ${matched}`:'No matching rows';
 const activeJobs=jobs.filter(job=>job.state==='running'||job.state==='stopping');$('#mapper-state').textContent=activeJobs.length?`${activeJobs.length} active`:'Idle';$('#mapper-state').className=`chip ${activeJobs.length?'ready':''}`;$('#mapper-start-button').disabled=!connected.length;$('#mapper-stop-button').disabled=!activeJobs.length;
	if(!$('#mapper-job-grid').contains(document.activeElement))$('#mapper-job-grid').innerHTML=jobs.map(mapperJobHTML).join('')||'<div class="empty-state compact">Create one job per SDR. Each receiver can run its own range and workflow.</div>';
  if(m.config&&!$('#mapper-sheet-form').contains(document.activeElement)&&$('#mapper-sheet-form').dataset.dirty!=='true'){ $('#mapper-sheet-url').value=m.config.sheetURL||''; $('#mapper-webhook').value=m.config.webhookURL||''; $('#mapper-contributor').value=m.config.contributor||'GP-SDR'; $('#mapper-secret').value=m.config.secret||''; $('#mapper-auto-upload').checked=!!m.config.autoUpload;$('#mapper-upload-verified').checked=!!m.config.uploadVerifiedOnly;$('#mapper-upload-state').textContent=m.lastError?'Error':m.config.autoUpload?'Automatic':m.config.webhookURL?'Ready':'Off';$('#mapper-upload-detail').textContent=m.lastError||`Additions Queue · ${m.uploadedRows||0} rows sent · ${m.verifiedRecords||0} fully identified${m.lastUpload?' · '+timeAgo(m.lastUpload):''}`;}
  setMapperResultsCollapsed(mapperResultsCollapsed,false);updateMapperWorkflow();renderMapperProgress();renderMapperRF();
}

function mapperWorkflowLabel(mode){return mode==='decipher'?'Identify':mode==='discovery'?'Discovery':'Map';}
function mapperWorkflowValue(){return $('#mapper-workflow input:checked')?.value||'adaptive';}
function setMapperWorkflow(value){const normalized=['adaptive','discovery','decipher'].includes(value)?value:'adaptive',input=$(`#mapper-workflow input[value="${normalized}"]`);if(input)input.checked=true;}
function mapperBatchReadout(progress={}){const frequencies=progress.currentFrequenciesHz||[];if(!frequencies.length)return progress.currentFrequencyHz?formatFrequency(progress.currentFrequencyHz):'—';if(frequencies.length===1)return formatFrequency(frequencies[0]);return `${formatFrequency(frequencies[0])} +${frequencies.length-1}`;}
function mapperTuningLabel(tuning={}){if(!tuning.mode)return 'RF settings pending';const parts=[tuning.mode==='auto'?'Auto RF':tuning.mode==='saved'?'Saved RF':'Manual RF'];if(Number.isFinite(tuning.lnaGainDB))parts.push(`LNA ${tuning.lnaGainDB}`);if(Number.isFinite(tuning.vgaGainDB))parts.push(`VGA ${tuning.vgaGainDB}`);parts.push(`amp ${tuning.ampEnabled?'on':'off'}`);if(tuning.noiseMarginDB)parts.push(`${Number(tuning.noiseMarginDB).toFixed(1)} dB threshold`);if(tuning.decision)parts.push(tuning.decision);return parts.join(' · ');}
function mapperCoverageReadout(progress) {
  const capture = progress.captureCoverage;
  if (!capture) return 'Coverage pending';
  if (capture.outcome === 'failed' || capture.outcome === 'cancelled') return 'Latest batch unevaluated';
  const width = (capture.evaluatedHz || []).reduce((sum, [start, end]) => sum + end - start, 0);
  const details = [
    `${Number(capture.sampleSeconds).toFixed(2)} s of samples`,
    `${(width / 1e6).toFixed(3)} MHz evaluated`,
    capture.timing === 'sample_clock' ? 'Sample-clock timing' : 'RF timing unknown',
  ];
  if (Number.isFinite(progress.hostRevisitSeconds)) details.push(`Last measured batch revisit ${compactDuration(progress.hostRevisitSeconds)}`);
  return details.join(' · ');
}

function mapperJobHTML(job){const p=job.progress||{},total=Number(p.totalTargets)||0,index=Number.isInteger(p.currentIndex)?p.currentIndex:-1,totalBatches=Number(p.totalBatches)||0,batch=Number.isInteger(p.currentBatch)?p.currentBatch:-1,percent=totalBatches&&batch>=0?Math.min(100,Math.max(0,((batch+1)/totalBatches)*100)):total&&index>=0?Math.min(100,Math.max(0,((index+1)/total)*100)):0,running=job.state==='running'||job.state==='stopping',device=state.devices.find(item=>item.id===job.config.deviceID),eta=p.estimatedPassEndAt?compactDuration(Math.max(0,(new Date(p.estimatedPassEndAt)-Date.now())/1000)):'Calculating',channels=p.monitoredChannels||job.config.concurrentChannels||(job.config.mode==='decipher'?4:16),native=!!job.config.ranges?.length,paused=job.state==='paused',range=native?` · ${job.config.ranges.map(item=>`${(item.startHz/1e6).toFixed(3)}–${(item.endHz/1e6).toFixed(3)} MHz`).join(', ')}`:job.config.mode==='decipher'?' · found frequencies':` · ${(job.config.startHz/1e6).toFixed(3)}–${(job.config.endHz/1e6).toFixed(3)} MHz`,decoder=job.config.preferredDecoder&&job.config.preferredDecoder!=='auto'?job.config.preferredDecoder.toUpperCase():'Auto decoders';return `<article class="mapper-job-card ${escapeHTML(job.state)}" data-job-id="${escapeHTML(job.id)}"><div class="mapper-job-head"><h3>${escapeHTML(job.name)}</h3><span class="chip ${running?'ready':job.state==='error'?'warning':''}">${escapeHTML(job.state||'idle')}</span></div><p>${escapeHTML(device?receiverLabel(device):job.config.deviceID)} · ${mapperWorkflowLabel(job.config.mode)}${range} · up to ${channels} at once · ${escapeHTML(decoder)}</p><strong class="mapper-job-frequency">${mapperBatchReadout(p)}</strong><p title="Current receiver gain and overload decision">${escapeHTML(mapperTuningLabel(p.tuning))}</p><div class="mapper-job-progress"><i style="width:${percent}%"></i></div><div class="mapper-job-stats"><span>${Number(p.checksCompleted||0).toLocaleString()} checks</span><span>${p.passesCompleted||0} passes</span><span>${running&&!native?`ETA ${eta}`:paused?'Manual coverage pause':running?'Rotating ranges':'Ready'}</span></div><p>${escapeHTML(mapperCoverageReadout(p))}</p>${job.lastError?`<p class="mapper-job-error">${escapeHTML(job.lastError)}</p>`:''}<div class="mapper-job-actions"><button data-job-action="${running?'stop':'start'}">${running?'Stop':'Start'}</button>${paused?'<button data-job-action="stop">Cancel automatic resume</button>':''}<button data-job-action="edit" ${running||native?'disabled':''}>Edit</button><button data-job-action="duplicate" ${native?'disabled':''}>Duplicate</button><button data-job-action="export">Export</button><button data-job-action="delete" ${running?'disabled':''}>Delete</button></div></article>`;}

function mapperPeakHours(hourly=[]){
  return hourly.map((count,hour)=>({hour,count:Number(count)||0})).filter(item=>item.count>0).sort((a,b)=>b.count-a.count||a.hour-b.hour).slice(0,3).map(item=>`${String(item.hour).padStart(2,'0')}:00–${String(item.hour).padStart(2,'0')}:59 (${item.count})`).join(' · ')||'Not enough activity yet';
}

function mapperDetailHTML(record){
  const identity=record.name||record.protocolName||'Not identified';
  const source=record.identificationSource||'No RadioReference, local database, or saved-profile match';
  const callsigns=(record.callsigns||[]).join(', ')||'None decoded';
  const location=record.location?(record.location.label||`${Number(record.location.latitude).toFixed(3)}, ${Number(record.location.longitude).toFixed(3)}`):'Not recorded';
  const analysis=record.analysisSummary||(record.identificationSource?`Matched ${record.identificationSource}. The receiver classified this as ${record.protocolName||record.modulation||'an unknown signal'} with ${Math.round((record.confidence||0)*100)}% confidence.`:`Observed RF activity, but no authoritative database match is available yet. Modulation and identity remain evidence-based estimates.`);
	const analysisEvidence=(record.analysisEvidence||[]).join(' · ')||(record.analysisEngine?`Engine: ${record.analysisEngine}`:'No local waveform evidence saved yet');
  const decoder=record.candidateDecoder?`${record.candidateDecoder} · ${record.detectionStatus||'candidate'}`:'No protocol decoder selected';
  const decoderDetail=record.candidateDecoder?(record.decoderReady?'Decoder installed; awaiting a valid frame or message':'Decoder setup is required before protocol confirmation'):'No decoder target matched this frequency';
  const verification=mapperFullyIdentified(record)?`Verified · ${record.verificationReason||'authoritative evidence'}`:'Not fully identified';
  const distance=record.referenceDistanceMiles==null?'':` · ${Number(record.referenceDistanceMiles).toFixed(1)} mi from reference area`;
  return `<div class="mapper-detail-grid"><div><span>Identified as</span><strong>${escapeHTML(identity)}</strong><small>${escapeHTML(source)}</small></div><div><span>Verification</span><strong>${escapeHTML(verification)}</strong><small>${escapeHTML((record.identificationSource||'No authoritative match')+distance)}</small></div><div><span>Peak activity hours</span><strong>${escapeHTML(mapperPeakHours(record.hourlyHits))}</strong><small>${escapeHTML(record.activityTimeZone||'Receiver local time')}</small></div><div><span>Signal evidence</span><strong>${record.hits} ${record.hits===1?'hit':'hits'} · ${(100*(record.occupancy||0)).toFixed(1)}% successful checks</strong><small>Discovery ${record.discoveryHits||0}/${record.discoveryChecks||0} · Identify ${record.identifyHits||0}/${record.identifyChecks||0} · ${Number(record.strongestDBFS).toFixed(1)} dBFS peak</small></div><div><span>Classification</span><strong>${escapeHTML(record.protocolName||record.modulation||'Unknown')}</strong><small>${escapeHTML(record.modulation||'Unknown modulation')} · ${Math.round((record.confidence||0)*100)}% confidence</small></div><div><span>Decoder evidence</span><strong>${escapeHTML(decoder)}</strong><small>${escapeHTML(record.detectionEvidence||decoderDetail)}</small></div><div><span>Callsigns</span><strong>${escapeHTML(callsigns)}</strong><small>Decoded or transcript-derived identifiers</small></div><div><span>Observed</span><strong>${timeAgo(record.lastSeen)==='now'?'Now':`${timeAgo(record.lastSeen)} ago`}</strong><small>${escapeHTML(location)}</small></div><div class="mapper-detail-wide mapper-decoder-output"><span>Digital decoder output</span><pre>${escapeHTML(record.detectionEvidence||((record.analysisEvidence||[]).join('\n'))||'No valid digital frame or message has been decoded yet.')}</pre><small>Protocol names are confirmed only by valid decoder frames or authoritative reference data.</small></div><div class="mapper-detail-wide"><span>Waveform analysis</span><strong>${escapeHTML(analysis)}</strong><small>${escapeHTML(analysisEvidence)}</small></div>${record.modelSuggestion?`<div class="mapper-detail-wide"><span>Model suggestion</span><strong>${escapeHTML(record.modelSuggestion.summary||'Unverified')}</strong><small>${escapeHTML(record.modelSuggestion.engine||'')}</small></div>`:''}<div class="mapper-detail-wide"><span>Offline transcription</span><strong>${record.lastTranscript?escapeHTML(record.lastTranscript):'No speech transcript is available yet.'}</strong><small>${record.lastTranscript?'Processed locally; no API key or cloud service used.':'Enable Dictate voice in Identify mode and install the offline model.'}</small></div><div class="mapper-detail-wide mapper-confirm-row"><button type="button" class="mapper-confirm-sample" data-frequency-hz="${record.frequencyHz}" data-record-id="${escapeHTML(record.id||'')}">Confirm label for learning</button><small>Add only a label you verified from decoded content, known audio, or another reliable source.</small></div></div>`;
}

function setMapperListenInput(seconds){
  const options=[86400,3600,60,1],unit=options.find(value=>seconds>=value&&seconds%value===0)||1;
  $('#mapper-listen-unit').value=String(unit); $('#mapper-listen-value').value=Math.max(1,seconds/unit);
}

function setMapperDwellInput(milliseconds){
  const bounded=Math.max(100,Math.min(7*86400000,Number(milliseconds)||500)),options=[86400000,3600000,60000,1000],unit=options.find(value=>bounded>=value&&bounded%value===0)||1000;
  $('#mapper-dwell-unit').value=String(unit);$('#mapper-dwell-value').value=Math.max(.1,bounded/unit);
}

function mapperDwellMilliseconds(){return Math.round(Number($('#mapper-dwell-value').value)*Number($('#mapper-dwell-unit').value));}

function mapperActiveJobs(){return (state.mapper?.jobs||[]).filter(job=>job.progress?.running);}
function mapperSpectrumJob(){const active=mapperActiveJobs(),snapshot=state.spectrum;if(!active.length)return null;if(!snapshot)return active[0];return active.find(job=>(job.progress?.currentFrequenciesHz||[]).some(frequency=>frequency>=snapshot.startFrequencyHz&&frequency<=snapshot.endFrequencyHz))||active[0];}

function setMapperResultsCollapsed(collapsed,persist=true){mapperResultsCollapsed=!!collapsed;const panel=$('#mapper-results-panel'),content=$('#mapper-results-content'),button=$('#mapper-results-toggle');if(!panel||!content||!button)return;panel.classList.toggle('collapsed',mapperResultsCollapsed);content.hidden=mapperResultsCollapsed;button.textContent=mapperResultsCollapsed?'Expand':'Collapse';button.setAttribute('aria-expanded',String(!mapperResultsCollapsed));if(persist)localStorage.setItem('gpsdr-mapper-results-collapsed',String(mapperResultsCollapsed));}

function renderMapperRF(){
  const active=mapperActiveJobs(),deviceIDs=new Set(active.map(job=>job.config?.deviceID).filter(Boolean)),items=(state.spectra||[]).filter(snapshot=>deviceIDs.has(snapshot.deviceID)),root=$('#mapper-rf-grid'),badge=$('#mapper-rf-state');if(!root||!badge)return;
  badge.textContent=active.length?`${items.length}/${active.length} live`:'Waiting';badge.className=`chip ${active.length?'ready':''}`;
  $('#mapper-rf-detail').textContent=active.length?'Every active Mapper receiver is shown at the same time':'Start a Mapper job to watch its receivers';
  root.className=items.length?'rf-monitor-grid':'rf-monitor-grid empty-state compact';
  root.innerHTML=items.length?items.map((snapshot,index)=>{const device=state.devices.find(item=>item.id===snapshot.deviceID),deviceName=device?receiverLabel(device):snapshot.deviceID,job=active.find(item=>item.config?.deviceID===snapshot.deviceID),age=Math.max(0,(Date.now()-new Date(snapshot.capturedAt))/1000),frequencies=job?.progress?.currentFrequenciesHz||[];return `<article class="rf-monitor-card"><div><strong>${escapeHTML(job?.name||deviceName)}</strong><small>${escapeHTML(deviceName)} · ${(snapshot.sampleRateHz/1e6).toFixed(2)} MS/s · ${age<2?'live':`${Math.round(age)}s old`}</small></div><label>Spectrum · ${frequencies.length} channel${frequencies.length===1?'':'s'}</label><canvas data-mapper-spectrum-index="${index}" height="170"></canvas><label>Waterfall</label><canvas class="rf-waterfall" data-mapper-waterfall-index="${index}" height="120"></canvas><div class="frequency-axis"><span>${formatFrequency(snapshot.startFrequencyHz)}</span><span>${formatFrequency(snapshot.centerFrequencyHz)}</span><span>${formatFrequency(snapshot.endFrequencyHz)}</span></div></article>`;}).join(''):(active.length?'Waiting for the first IQ frame from each receiver.':'Start a Mapper job to watch its receivers.');
  items.forEach((snapshot,index)=>{drawReceiverSpectrum(root.querySelector(`[data-mapper-spectrum-index="${index}"]`),snapshot);drawReceiverWaterfall(root.querySelector(`[data-mapper-waterfall-index="${index}"]`),snapshot);});
}

function renderMapperProgress(){renderFieldCollection();
  const m=state.mapper||{},jobs=m.jobs||[],active=jobs.filter(job=>job.progress?.running),records=m.records||[],running=active.length>0,progresses=active.map(job=>job.progress||{});
  const percents=progresses.map(p=>{const total=Number(p.totalTargets)||0,index=Number.isInteger(p.currentIndex)?p.currentIndex:-1,batches=Number(p.totalBatches)||0,batch=Number.isInteger(p.currentBatch)?p.currentBatch:-1;return batches&&batch>=0?100*(batch+1)/batches:total&&index>=0?100*(index+1)/total:0;}),percent=percents.length?percents.reduce((a,b)=>a+b,0)/percents.length:0;
  const channelCount=progresses.reduce((sum,p)=>sum+(p.currentFrequenciesHz?.length||0),0);
  $('#mapper-current-frequency').textContent=running?`${active.length} receiver${active.length===1?'':'s'} live`:'—';
  $('#mapper-current-detail').textContent=running?`${channelCount} channels in current batches · all jobs combined`:'Waiting to start';
  const list=$('#mapper-active-job-list');if(list)list.innerHTML=active.length?active.map(job=>{const p=job.progress||{},receiver=state.devices.find(device=>device.id===job.config?.deviceID),receiverName=receiver?receiverLabel(receiver):(job.config?.deviceID||'Receiver'),snapshot=(state.spectra||[]).find(item=>item.deviceID===job.config?.deviceID),frequencies=p.currentFrequenciesHz||[],batch=Number.isInteger(p.currentBatch)?p.currentBatch:0;return `<div class="mapper-active-row"><div><span>${escapeHTML(mapperWorkflowLabel(p.mode||job.config?.mode))}</span><strong>${escapeHTML(job.name||'Mapper job')}</strong><small>Pass ${(p.passesCompleted||0)+1} · batch ${batch+1} of ${p.totalBatches||'—'}</small></div><div><span>${escapeHTML(receiverName)}</span><strong>${snapshot?.sampleRateHz?`${(snapshot.sampleRateHz/1e6).toFixed(2)} MS/s`:'Preparing'}</strong><small>${snapshot?.centerFrequencyHz?`Centered ${formatFrequency(snapshot.centerFrequencyHz)} · ${escapeHTML(mapperTuningLabel(p.tuning||{}))}`:'Waiting for IQ'}</small></div><div><span>Channels being checked now</span><div class="mapper-channel-list">${frequencies.length?frequencies.map((frequency,index)=>`<span title="Software VFO ${index+1} of ${frequencies.length}">${formatFrequency(frequency)}</span>`).join(''):'<small>Preparing next batch</small>'}</div></div></div>`;}).join(''):'<div class="empty-state compact">Create or start a Mapper job.</div>';
  $('#mapper-pass-progress').textContent=String(active.length);
  $('#mapper-pass-count').textContent=`${new Set(active.map(job=>job.config.deviceID)).size} receivers assigned`;
  const checks=jobs.reduce((sum,job)=>sum+Number(job.progress?.checksCompleted||0),0),passes=jobs.reduce((sum,job)=>sum+Number(job.progress?.passesCompleted||0),0);$('#mapper-checks').textContent=checks.toLocaleString();
  $('#mapper-passes').textContent=`${passes} completed ${passes===1?'pass':'passes'}`;
  const hits=m.totalHits??records.reduce((sum,item)=>sum+(Number(item.hits)||0),0);
  $('#mapper-hits').textContent=hits.toLocaleString();
  const identified=Number(m.verifiedRecords)||0,analyzed=Number(m.analyzedRecords)||0;$('#mapper-identified').textContent=identified.toLocaleString();$('#mapper-identified-detail').textContent='Authoritative matches or valid decoded frames';$('#mapper-analyzed').textContent=analyzed.toLocaleString();$('#mapper-analyzed-detail').textContent=`${(Number(m.candidateRecords)||0).toLocaleString()} candidates · not verified`;
  const lastActivity=progresses.map(p=>p.lastActivityAt).filter(Boolean).sort().at(-1),activityAge=lastActivity?timeAgo(lastActivity):'';$('#mapper-last-activity').textContent=activityAge?(activityAge==='now'?'Activity now':`Last activity ${activityAge} ago`):'No activity yet';
  const earliestStart=progresses.map(p=>p.startedAt).filter(Boolean).sort()[0];$('#mapper-elapsed').textContent=earliestStart?durationBetween(earliestStart,null):'—';
	const etaDates=progresses.map(p=>p.estimatedPassEndAt&&new Date(p.estimatedPassEndAt)).filter(Boolean),eta=etaDates.length?new Date(Math.max(...etaDates.map(value=>value.getTime()))):null,remaining=eta?Math.max(0,(eta.getTime()-Date.now())/1000):0;
	$('#mapper-eta').textContent=running&&eta?compactDuration(remaining):running?'Calculating':'—';
	$('#mapper-eta-time').textContent=running&&eta?`Estimated ${eta.toLocaleTimeString([], {hour:'numeric',minute:'2-digit'})}`:running?'Available after the first channel':'No active pass';
  $('#mapper-channel-time').textContent=running?`${active.length} active job${active.length===1?'':'s'}`:'—';
  const track=$('.mapper-progress-track');track.setAttribute('aria-valuenow',String(Math.round(percent)));$('#mapper-progress-bar').style.width=`${percent}%`;
  renderMapperRF();
}

function updateMapperWorkflow(){const workflow=mapperWorkflowValue(),identify=workflow==='decipher',adaptive=workflow==='adaptive',detail=$('#mapper-workflow-detail');$$('.mapper-discovery-control').forEach(control=>control.classList.toggle('hidden',identify));$$('.mapper-identify-control').forEach(control=>control.classList.toggle('hidden',!identify));$('#mapper-step').disabled=identify;$('#mapper-dwell-value').disabled=identify;$('#mapper-dwell-unit').disabled=identify;$('#mapper-listen-wrap').classList.toggle('hidden',!identify);$('#mapper-transcribe-wrap').classList.toggle('hidden',!(identify||adaptive));$('#mapper-start-caption').textContent=identify?'Filter start · MHz':'Start · MHz';$('#mapper-end-caption').textContent=identify?'Filter end · MHz':'End · MHz';$('#mapper-job-name').placeholder=identify?'Known-channel identification':adaptive?'General-purpose map':'UHF discovery';$('#mapper-start-button').textContent=identify?'Start identify':adaptive?'Start mapping':'Start discovery';detail.classList.toggle('identify',identify);detail.innerHTML=identify?'<strong>Identify</strong> focuses on one previously detected frequency at a time for maximum decoder, transcription, and classification accuracy.':adaptive?'<strong>Map</strong> repeatedly sweeps the selected range, detects activity, classifies and decodes it locally, records speech when enabled, and manages IQ evidence after analysis.':'<strong>Discovery</strong> prioritizes RF collection: one wide capture measures up to 512 channels, stores active evidence, and queues expensive analysis for later.';updateMapperGainControls();}

function applyMapperWorkflowDefaults(){const workflow=mapperWorkflowValue(),device=state.devices.find(item=>item.id===$('#mapper-device').value);$('#mapper-concurrent').value='0';if(workflow==='discovery'){$('#mapper-dwell-value').value='0.1';$('#mapper-dwell-unit').value='1000';$('#mapper-analysis-policy').value='manual';$('#mapper-transcribe').checked=false;$('#mapper-rate').value=device?.kind==='HackRF'?'20000000':'0';}else if(workflow==='decipher'){$('#mapper-analysis-policy').value='live';$('#mapper-transcribe').checked=true;$('#mapper-concurrent').value='1';}else{$('#mapper-analysis-policy').value='live';$('#mapper-transcribe').checked=true;$('#mapper-rate').value='0';}}

function updateMapperScheduleControls(){const enabled=$('#mapper-schedule-enabled').checked;$$('.mapper-schedule-control').forEach(control=>control.classList.toggle('hidden',!enabled));}

function setContextControls(selector,enabled){$$(selector).forEach(group=>{group.classList.toggle('auto-controlled',!enabled);group.querySelectorAll('input,select').forEach(control=>control.disabled=!enabled);});}
function updateMapperGainControls(){setContextControls('.mapper-manual-gain',$('#mapper-gain-mode').value==='manual');setContextControls('.mapper-manual-margin',$('#mapper-sensitivity').value==='manual');}

function renderRangeSync() {
  const sync = state.rangeSync; if (!sync) return;
  const form = $('#range-sync-form');
  if (!form.contains(document.activeElement)&&form.dataset.dirty!=='true') {
    $('#range-sync-url').value = sync.config.sheetURL || '';
    $('#range-sync-interval').value = String(sync.config.intervalMinutes || 360);
    $('#range-sync-enabled').checked = !!sync.config.enabled;
  }
  const badge = $('#range-sync-state');
  badge.textContent = sync.syncing ? 'Syncing' : sync.lastError ? 'Needs attention' : sync.lastSync ? 'Current' : sync.config.enabled ? 'Waiting' : 'Off';
  badge.className = `chip ${sync.lastError ? 'warning' : sync.lastSync && !sync.syncing ? 'ready' : ''}`;
  $('#range-sync-now').disabled = sync.syncing || !sync.config.sheetURL;
  const detail = $('#range-sync-detail');
  if (sync.syncing) detail.textContent = 'Downloading range updates…';
  else if (sync.lastError) detail.textContent = sync.lastError;
  else if (sync.lastSync) detail.textContent = `${sync.profileCount} profiles · ${sync.rangeCount} ranges · updated ${timeAgo(sync.lastSync)}${sync.usingCache ? ' · cached' : ''}`;
  else detail.textContent = sync.config.sheetURL ? 'Ready to sync.' : 'Paste a shared sheet link to begin.';
  detail.classList.toggle('error', !!sync.lastError);
}

function renderStatus() {
  const status = state.status;
  if (!status) return;
  $('#side-dot').classList.toggle('live', status.running);
  $('#side-status').textContent = status.running ? status.mode : 'Ready';
  $('#metric-devices').textContent = status.connectedDeviceCount;
  $('#metric-signals').textContent = state.signals.length;
  $('#metric-events').textContent = status.eventCount;
  $('#metric-session').textContent = durationSince(status.startedAt);
  $('#metric-mode').textContent = status.running ? status.activeProfileName || status.mode : 'idle';
	const address=$('#setting-address'); address.textContent=status.webAddress; address.href=status.webAddress;
  $('#setting-version').textContent = status.version;
  $('#setting-access').textContent=state.access?.passwordEnabled?'Password sign-in':state.access?.tokenRequired?'Protected service access':state.access?.authenticated?'Local access':'Access status unavailable';
  const platform=status.systemHealth||{};$('#setting-architecture').textContent=`${({linux:'Linux',darwin:'macOS',windows:'Windows'})[platform.os]||platform.os||'Platform not reported'}${platform.architecture?` · ${platform.architecture.toUpperCase()}`:''}`;
  renderAppUpdate();
  $('#demo-banner').classList.toggle('hidden', !(status.running && status.simulatorEnabled));
  const runtimeError = $('#runtime-error');
  runtimeError.textContent = status.lastError || '';
  runtimeError.classList.toggle('hidden', !status.lastError);
  const health=$('#health-notices'), notices=status.healthNotices||[];
  health.textContent=notices.map(item=>item.message).join(' ');
  health.classList.toggle('hidden',!notices.length);
  health.classList.toggle('error',notices.some(item=>item.level==='warning'));
  const storage=status.storage||{};
  $('#storage-total').textContent=formatBytes(storage.totalBytes);
  $('#storage-images').textContent=formatBytes(storage.imageBytes||0);$('#storage-recordings').textContent=formatBytes(storage.recordingBytes);
  $('#storage-iq').textContent=formatBytes(storage.iqBytes);
  $('#storage-iq-archive').textContent=formatBytes(storage.iqArchiveBytes||0);
  $('#storage-iq-pending').textContent=formatBytes(storage.iqPendingBytes);
  $('#storage-iq-retained').textContent=formatBytes(storage.iqRetainedBytes);
  $('#storage-iq-quarantine').textContent=formatBytes(storage.iqQuarantineBytes);
  $('#storage-journal').textContent=formatBytes((storage.journalBytes||0)+(storage.profileBytes||0));
  const storageForm=$('#storage-policy-form'),policy=storage.policy||{};if(storageForm&&!storageForm.contains(document.activeElement)){const gb=1024**3,mb=1024**2;$('#storage-auto-cleanup').checked=!!policy.autoCleanup;$('#storage-auto-remove-rejected').checked=policy.autoRemoveQuarantine!==false;$('#storage-rejected-hours').value=String(policy.quarantineRetentionHours||24);$('#storage-max-days').value=String(policy.maxCaptureDays??30);$('#storage-recording-cap').value=String(Math.round(Number(policy.recordingCapBytes||0)/gb));$('#storage-iq-cap').value=String(Math.round(Number(policy.iqCapBytes||0)/gb));$('#storage-capture-journal-cap').value=String(Math.round(Number(policy.captureJournalCapBytes??(128*mb))/mb));}
  $('#storage-clean-now').disabled=!!storage.cleanupRunning;
  const cleanup=storage.lastCleanup||{},cleanupText=cleanup.completedAt?` · last cleanup ${timeAgo(cleanup.completedAt)} ago${cleanup.bytesFreed?` · freed ${formatBytes(cleanup.bytesFreed)}`:''}`:'';
  $('#storage-checked').textContent=storage.checkedAt?`Measured ${timeAgo(storage.checkedAt)} ago · GP-SDR-owned folders only${cleanupText}`:'Calculating local storage…';
  const toggle = $('#survey-toggle');
  toggle.classList.toggle('running', status.running);
  toggle.querySelector('span:last-child').textContent = status.running ? 'Stop' : 'Start';
  toggle.title = status.running ? 'Stop the active survey' : 'Start the selected scan profile';
  $('#spectrum-label').textContent = status.running ? status.activeProfileName : 'Waiting for receiver';
  renderPiPowerHatStatus();
  renderGlobalPowerStatus();
}

function liveTaskCard({kind, title, detail, meta='', stateLabel='Running', receiver='', stop=false, openView='live', mapperPage='', decoderID=''}) {
  const open = `<button type="button" data-live-task-action="open" data-live-task-view="${escapeHTML(openView)}"${mapperPage?` data-live-task-mapper-page="${escapeHTML(mapperPage)}"`:''}${decoderID?` data-live-task-decoder-id="${escapeHTML(decoderID)}"`:''}>Open</button>`;
  const stopButton = stop ? `<button type="button" class="danger" data-live-task-action="stop" data-live-task-kind="${escapeHTML(kind)}">Stop</button>` : '';
  return `<article class="live-task-card"><div class="live-task-card-head"><span class="chip ready">${escapeHTML(stateLabel)}</span><strong>${escapeHTML(title)}</strong></div><p>${escapeHTML(detail)}</p><small>${escapeHTML([receiver,meta].filter(Boolean).join(' · '))}</small><div class="live-task-actions">${open}${stopButton}</div></article>`;
}

function renderLiveOverview() {
  const root=$('#live-task-overview'),summary=$('#live-task-summary'),badge=$('#live-task-state'),quick=$('#live-quick-controls');
  if(!root||!summary||!badge)return;
  const status=state.status||{},jobs=(state.mapper?.jobs||[]),activeJobs=jobs.filter(job=>job.state==='running'||job.state==='stopping'||job.progress?.running),cards=[];
  const profile=(state.profiles||[]).find(item=>item.id===status.activeProfileID);
  const deviceIDs=profile?.deviceAssignments?.map(item=>item.deviceID).filter(Boolean)||[];
  const receiverNames=deviceIDs.map(id=>state.devices.find(device=>device.id===id)).filter(Boolean).map(device=>receiverLabel(device)).join(', ');
  if(status.running){
    const p25Active=String(status.mode||'').toLowerCase().includes('p25')||state.p25Status?.running;
    cards.push(liveTaskCard({kind:'runtime',title:p25Active?'P25 receiver':'Receiver session',detail:status.activeProfileName||status.mode||'Active receiver session',meta:p25Active?(state.p25Status?.locked?'Control channel locked':'Waiting for control channel'):`${status.mode||'Receiving'} · ${durationSince(status.startedAt)}`,receiver:receiverNames,openView:p25Active?'decoders':'tuner',decoderID:p25Active?'p25':'',stop:true}));
  }
  for(const job of activeJobs){
    const progress=job.progress||{},device=state.devices.find(item=>item.id===job.config?.deviceID),frequencies=progress.currentFrequenciesHz||[],kind=job.config?.mode==='decipher'?'Identify':job.config?.mode==='discovery'?'Discovery':'Mapper';
    cards.push(liveTaskCard({kind:`mapper:${job.id}`,title:job.name||kind,detail:frequencies.length?`Checking ${frequencies.map(formatFrequency).join(', ')}`:'Preparing next capture batch',meta:`${mapperWorkflowLabel(job.config?.mode)} · ${(progress.checksCompleted||0).toLocaleString()} checks`,receiver:device?receiverLabel(device):job.config?.deviceID||'',stateLabel:job.state==='stopping'?'Stopping':'Running',openView:'mapper',mapperPage:job.config?.mode==='decipher'?'identify':job.config?.mode==='discovery'?'discovery':'overview',stop:true}));
  }
  const analysis=state.analysisStatus||{};
  if(analysis.running)cards.push(liveTaskCard({kind:'analysis',title:'Stored capture analysis',detail:analysis.current?.frequencyHz?`Analyzing ${formatFrequency(analysis.current.frequencyHz)}`:'Analyzing stored captures',meta:`${analysis.completed||0} complete · ${analysis.pending||0} queued`,stateLabel:'Computing',openView:'mapper',mapperPage:'analysis',stop:true}));
  const liveWork = analysis.liveAnalysis?.active || [];
  for (const item of liveWork) {
    const target = item.target==='home'?'Home PC':item.target==='local'?'Local model':'';
    cards.push(liveTaskCard({kind:'live-analysis',title:'Live adaptive analysis',detail:formatFrequency(item.frequencyHz),meta:[item.stage,target].filter(Boolean).join(' · '),stateLabel:'Working',openView:'mapper',mapperPage:'analysis'}));
  }
  if(!cards.length){
    root.className='live-task-grid empty-state compact';
    root.innerHTML='<div><strong>No active work</strong><small>Start a Band Monitor, Decoder, Mapper job, or Tuner session to control it here.</small></div>';
    summary.textContent='No receivers or jobs are running'; badge.textContent='Idle'; badge.className='chip';
  }else{
    root.className='live-task-grid'; root.innerHTML=cards.join('');
    summary.textContent=`${cards.length} active ${cards.length===1?'task':'tasks'} · combined receiver and compute status`;
    badge.textContent=`${cards.length} active`; badge.className='chip ready';
  }
  const isQuickTune=!!status.running&&status.activeProfileID==='quick-tune';
  if(quick){quick.hidden=!isQuickTune;if(!isQuickTune)quick.open=false;}
}

function renderAppUpdate(){const native=window.gpsdrNativeCapabilities?.includes('appUpdater'),update=state.appUpdate||{},badge=$('#app-update-state'),button=$('#app-update-button'),detail=$('#app-update-detail'),release=$('#app-update-release'),notes=$('#app-update-notes'),notesBody=$('#app-update-notes-body');if(!badge)return;const labels={checking:'Checking',available:'Available',current:'Up to date',downloading:'Downloading',installing:'Installing',error:'Error'};badge.textContent=labels[update.state]||(native?'Not checked':'Manual package');badge.className=`chip ${update.state==='current'?'ready':update.state==='error'?'warning':''}`;button.disabled=['checking','downloading','installing'].includes(update.state);button.textContent=update.state==='available'?`Install ${update.version}`:update.state==='error'?'Try again':'Check for updates';detail.textContent=update.message||(native?'Updates require a publisher-signed manifest, newer version and matching Apple signing identity. The previous app and your data are preserved.':'Automatic installation requires a native macOS build with a configured publisher key and signing identity. Other builds use a verified manual package.');release.classList.toggle('hidden',!update.releaseURL);if(update.releaseURL)release.href=update.releaseURL;notes.classList.toggle('hidden',!update.notes);notesBody.textContent=update.notes||'';}

window.gpsdrNativeUpdateResult=result=>{state.appUpdate=result||{};renderAppUpdate();if(result?.state==='error')toast(result.message||'Update failed',true);};

function renderProfileSelect() {
  const select = $('#active-profile');
  const signature = state.profiles.map(p => p.id).join();
  if (select.dataset.signature !== signature) {
    select.innerHTML = state.profiles.map(profile => `<option value="${escapeHTML(profile.id)}">${escapeHTML(profile.name)}</option>`).join('');
    select.dataset.signature = signature;
  }
  select.value = state.status?.activeProfileID || state.selectedProfileID || '';
  select.disabled = !!state.status?.running;
}

function renderLatest() {
  const root = $('#latest-event');
  const event = state.events[0];
  if (!event) { root.className = 'empty-state compact'; root.textContent = 'No activity yet'; return; }
  root.className = 'latest';
  root.innerHTML = `
    <div class="latest-frequency">${formatFrequency(event.frequencyHz)}</div>
    <div class="latest-meta">
      <span class="chip">${escapeHTML(event.label || 'Unlabeled')}</span>
      <span class="chip">${escapeHTML(event.protocolName || event.modulation)}</span>
      <span class="chip">${event.signalDBFS.toFixed(0)} dBFS</span>
      ${event.simulated ? '<span class="chip demo">DEMO</span>' : ''}
    </div>
    ${event.analysis?`<div class="latest-analysis">${escapeHTML(event.analysis.summary||'Waveform analysis complete')}</div>`:''}
    ${event.modelSuggestion?`<div class="latest-analysis">Model suggestion · ${escapeHTML(event.modelSuggestion.summary||'Unverified')}</div>`:''}
    <div class="latest-transcript">${escapeHTML(event.transcript || 'No transcript')}${imageReviewHTML(event)}${event.callsigns?.length?` · ${escapeHTML(event.callsigns.join(', '))}`:''}</div>
    ${event.audioPath ? `<button class="play-event" data-event-id="${escapeHTML(event.id)}" title="Play or pause this recording">▶ Recording</button>` : ''}`;
}

function renderMixer() {
  const root = $('#mixer-list');
  if (!state.mixer.length) { root.className = 'mixer-list empty-state compact'; root.textContent = 'Start a channel profile'; return; }
  const query = ($('#mixer-search')?.value || '').trim().toLowerCase();
  const filtered = state.mixer.filter(item => {
    if (!query) return true;
    const detail = item.talkgroupID ? `tg ${item.talkgroupID} ${item.systemName || 'p25'}` : formatFrequency(item.channel.frequencyHz);
    return [item.channel.name, detail, item.channel.mode, item.channel.decoder].some(value => String(value || '').toLowerCase().includes(query));
  }).sort((left, right) => {
    if (state.mixerOrder === 'recent') return new Date(right.lastHeardAt || 0) - new Date(left.lastHeardAt || 0) || (right.eventCount || 0) - (left.eventCount || 0);
    if (state.mixerOrder === 'heard') return (right.eventCount || 0) - (left.eventCount || 0) || Number(right.active) - Number(left.active);
    if (state.mixerOrder === 'frequency') return (left.channel.frequencyHz || 0) - (right.channel.frequencyHz || 0);
    if (state.mixerOrder === 'name') return String(left.channel.name || '').localeCompare(String(right.channel.name || ''));
    return Number(right.active) - Number(left.active) || new Date(right.lastHeardAt || 0) - new Date(left.lastHeardAt || 0) || (right.eventCount || 0) - (left.eventCount || 0);
  });
  root.className = 'mixer-list';
  root.innerHTML = filtered.length ? mixerRows(filtered) : '<div class="empty-state compact">No matching channels</div>';
  applyMixerGains();
}

function mixerRows(items) {
  return items.map(item => {
    const activity = item.talkgroupID ? `${item.eventCount || 0} received${item.lastHeardAt ? ` · ${timeAgo(item.lastHeardAt)} ago` : ''}` : '';
    const detail = item.talkgroupID ? `TG ${item.talkgroupID} · ${item.systemName || 'P25'}${item.encrypted ? ' · encrypted' : ''}${activity ? ` · ${activity}` : ''}` : `${shortFrequency(item.channel.frequencyHz)} MHz`;
    return `
    <div class="mixer-row ${item.active ? 'active' : ''}" data-mixer-id="${escapeHTML(item.id)}">
      <div class="channel-name" title="${escapeHTML(item.channel.name)} · ${escapeHTML(detail)}"><strong>${escapeHTML(item.channel.name)}${item.discovered ? ' <span class="discovered-mark">new</span>' : ''}</strong><small>${escapeHTML(detail)}</small></div>
      <div class="level-meter" title="Current audio level"><i style="width:${Math.round(item.level * 100)}%"></i></div>
      <button class="mini-toggle mixer-mute ${item.muted ? 'on' : ''}" title="Mute this ${item.talkgroupID ? 'talkgroup' : 'channel'}${item.talkgroupID&&state.p25Status?.taggedTalkgroupAudio?' in browser playback; recording continues':''}">M</button>
      <button class="mini-toggle mixer-solo ${item.solo ? 'on' : ''}" title="Hear only this ${item.talkgroupID ? 'talkgroup' : 'channel'}${item.talkgroupID&&state.p25Status?.taggedTalkgroupAudio?' in browser playback':''}">S</button>
      ${item.talkgroupID&&!state.p25Status?.taggedTalkgroupAudio?'<span class="p25-native-audio" title="P25 receiver audio is streamed through GP-SDR. Talkgroup mute and solo control eligibility; isolated per-talkgroup audio routing is not available yet.">P25 stream</span>':`<span class="mixer-sliders"><input class="mixer-volume" type="range" min="0" max="1" step="0.05" value="${item.volume}" title="Channel volume" aria-label="Volume for ${escapeHTML(item.channel.name)}"><input class="mixer-pan" type="range" min="-1" max="1" step="0.1" value="${item.pan||0}" title="Stereo pan" aria-label="Pan for ${escapeHTML(item.channel.name)}"></span>`}
    </div>`;
  }).join('');
}

function bandProfiles(){ return state.profiles.filter(profile => profile.channels?.length > 0 && !profile.p25Systems?.length); }
function latestEventForFrequency(frequencyHz){ return state.events.find(event => Math.abs(Number(event.frequencyHz)-Number(frequencyHz)) < 1000); }
function bandMonitorIsRunning(){return Boolean(state.status?.running&&state.status.activeProfileID===$('#band-profile')?.value&&bandProfiles().some(profile=>profile.id===state.status.activeProfileID));}
let bandWindowCenterHz=0, bandStarting=false;
function bandReceiverSettings(){const device=state.devices.find(item=>item.id===$('#band-device').value),hackrf=device?.kind==='HackRF';return {centerFrequencyHz:bandWindowCenterHz,sampleRateHz:Number($('#band-rate').value),gainDB:Number($('#band-gain').value),lnaGainDB:hackrf?Number($('#band-lna').value):0,vgaGainDB:hackrf?Number($('#band-vga').value):0,ampEnabled:hackrf&&$('#band-amp').checked,autoGain:$('#band-auto-gain').checked,squelchDB:Number($('#band-squelch').value),dcRemoval:$('#band-dc').checked};}
async function startBandMonitor(){
  if(bandStarting)return;
  const profileID=$('#band-profile').value,deviceID=$('#band-device').value;
  if(!profileID||!deviceID)return toast('Choose a ready receiver and channel bank first',true);
  bandStarting=true;
  renderBandMonitor();
  try{await api('/api/control/start',{method:'POST',body:JSON.stringify({profileID,deviceID,controls:bandReceiverSettings()})});state.selectedProfileID=profileID;await startLiveAudio();await refreshAll();setView('band');}
  finally{bandStarting=false;renderBandMonitor();}
}
function renderBandMonitor(){
  const profileSelect=$('#band-profile'),deviceSelect=$('#band-device');if(!profileSelect||!deviceSelect)return;
  const profiles=bandProfiles(),prior=profileSelect.value;
  profileSelect.innerHTML=profiles.map(profile=>`<option value="${escapeHTML(profile.id)}">${escapeHTML(profile.name)} · ${profile.channels.length}</option>`).join('');
  profileSelect.value=profiles.some(profile=>profile.id===prior)?prior:(profiles.find(profile=>profile.id==='be8e8ba2-ef4d-47f4-875f-f489bc8d894b')?.id||profiles[0]?.id||'');
  const connected=state.devices.filter(device=>device.connected&&device.available),oldDevice=deviceSelect.value;
  deviceSelect.innerHTML=connected.map(device=>`<option value="${escapeHTML(device.id)}">${escapeHTML(receiverLabel(device))}</option>`).join('');if(connected.some(device=>device.id===oldDevice))deviceSelect.value=oldDevice;
  const profile=profiles.find(item=>item.id===profileSelect.value),running=state.status?.running&&state.status.activeProfileID===profile?.id;
  const channels=running?state.mixer:(profile?.channels||[]).map(channel=>({id:channel.id,channel,muted:false,solo:false,volume:.8,pan:0,active:false,level:0}));
  const query=($('#band-search')?.value||'').trim().toLowerCase();
  const decorated=channels.map(item=>({item,event:latestEventForFrequency(item.channel.frequencyHz)})).filter(({item,event})=>{const code=event?.ctcssHz?`${Number(event.ctcssHz).toFixed(1)} hz`:'';return !query||[item.channel.name,shortFrequency(item.channel.frequencyHz),code].some(value=>String(value||'').toLowerCase().includes(query));}).sort((a,b)=>Number(b.item.active)-Number(a.item.active)||new Date(b.event?.startedAt||0)-new Date(a.event?.startedAt||0)||(a.item.channel.frequencyHz-b.item.channel.frequencyHz));
  $('#band-state').textContent=running?'Monitoring':'Idle';$('#band-state').className=`chip ${running?'ready':''}`;$('#band-channel-count').textContent=running?channels.length:(profile?.channels?.length||0);$('#band-channel-count-caption').textContent=running?`in range · ${profile?.channels?.length||0} in list`:'in selected list';$('#band-active-count').textContent=channels.filter(item=>item.active).length;
  const lastTone=decorated.find(entry=>entry.event?.ctcssHz)?.event?.ctcssHz;$('#band-last-code').textContent=lastTone?`${Number(lastTone).toFixed(1)} Hz`:'—';
  if(profile?.channels?.length){const values=profile.channels.map(channel=>channel.frequencyHz),span=Math.max(...values)-Math.min(...values),spectrumSpan=Number(state.spectrum?.endFrequencyHz)-Number(state.spectrum?.startFrequencyHz),displaySpan=running&&spectrumSpan>0?spectrumSpan:span;$('#band-capture-width').textContent=`${(displaySpan/1e6).toFixed(2)} MHz`;$('#band-capture-caption').textContent=running&&spectrumSpan>0?'current receiver span':'full list span';}
  const snapshot=state.spectrum;
  const selectedDevice=connected.find(device=>device.id===deviceSelect.value)||connected[0];
  if(snapshot?.binsDBFS?.length&&running&&selectedDevice){$('#band-spectrum-caption').textContent=`${receiverLabel(selectedDevice)} · ${Number(snapshot.sampleRateHz/1e6).toFixed(2)} MS/s`;$('#band-spectrum-start').textContent=formatFrequency(snapshot.startFrequencyHz);$('#band-spectrum-mid').textContent=formatFrequency(snapshot.centerFrequencyHz);$('#band-spectrum-end').textContent=formatFrequency(snapshot.endFrequencyHz);}else{$('#band-spectrum-caption').textContent='Start monitoring to view the shared capture';$('#band-spectrum-start').textContent='—';$('#band-spectrum-mid').textContent='—';$('#band-spectrum-end').textContent='—';}
  $('#band-start').disabled=running||bandStarting||!profile||!connected.length;$('#band-start').textContent=bandStarting?'Starting…':'Monitor channels in range';$('#band-stop').disabled=!running;
  const applied=$('#band-applied-state'),telemetry=state.status?.receiverTelemetry;
  if(applied){
    const plan=running&&state.status?.bandWindow;
    const telemetryMatches=running&&telemetry&&telemetry.deviceID===selectedDevice?.id;
    applied.classList.toggle('warning',!!(telemetryMatches&&(telemetry.overloaded||telemetry.inputWarning)));
    if(telemetryMatches){
      const gain=selectedDevice?.kind==='HackRF'?`LNA ${telemetry.lnaGainDB} dB · VGA ${telemetry.vgaGainDB} dB · amp ${telemetry.ampEnabled?'on':'off'}`:telemetry.autoGain?'automatic gain':`gain ${Number(telemetry.gainDB||0).toFixed(1)} dB`;
      const health=telemetry.inputWarning|| (telemetry.overloaded?'overload detected':telemetry.signalDetected?'signal present':'receiving');
      applied.innerHTML=`<span>Configured receiver state</span><strong>${(Number(telemetry.sampleRateHz||0)/1e6).toFixed(2)} MS/s · ${escapeHTML(gain)} · ${escapeHTML(health)}</strong>`;
    }else if(running){applied.innerHTML='<span>Configured receiver state</span><strong>Waiting for the first receiver telemetry frame…</strong>';}
    else{applied.innerHTML='<span>Configured receiver state</span><strong>Start monitoring to confirm the active receiver settings.</strong>';}
    if(plan){const note=document.createElement('small');note.textContent=`${plan.selectedChannels} of ${plan.totalEnabledChannels} enabled memories · applied ${(plan.appliedRateHz/1e6).toFixed(2)} MS/s · ${plan.note}`;applied.append(note);$('#band-channel-count').textContent=plan.selectedChannels;$('#band-capture-width').textContent=`${((plan.endHz-plan.startHz)/1e6).toFixed(2)} MHz`;$('#band-capture-caption').textContent='usable selected capture window';}
  }
  const root=$('#band-channel-list');root.className='band-channel-list';root.innerHTML=decorated.length?decorated.map(({item,event})=>{const tone=event?.ctcssHz?`CTCSS ${Number(event.ctcssHz).toFixed(1)} Hz`:'No code detected';return `<div class="band-channel-row ${item.active?'active':''}" data-mixer-id="${escapeHTML(item.id)}"><div class="band-channel-number">${escapeHTML(String(item.channel.name||'').match(/\d+/)?.[0]||'—')}</div><div class="channel-name"><strong>${escapeHTML(item.channel.name)}</strong><small>${shortFrequency(item.channel.frequencyHz)} MHz · ${escapeHTML(String(item.channel.mode||'NFM').toUpperCase())}</small></div><div class="band-tone ${event?.ctcssHz?'detected':''}"><strong>${escapeHTML(tone)}</strong><small>${item.active?'Receiving now':event?timeAgo(event.startedAt)+' ago':'Not heard'}</small></div><div class="level-meter"><i style="width:${Math.round((item.level||0)*100)}%"></i></div><button class="mini-toggle mixer-mute ${item.muted?'on':''}" title="Mute this channel">M</button><button class="mini-toggle mixer-solo ${item.solo?'on':''}" title="Hear only this channel">S</button><input class="mixer-volume" type="range" min="0" max="1" step="0.05" value="${item.volume??.8}" aria-label="Volume for ${escapeHTML(item.channel.name)}"></div>`;}).join(''):'<div class="empty-state compact">No matching channels</div>';applyMixerGains();
}

function renderSignals() {
  const filter = ($('#signal-search').value || '').toLowerCase();
  const rows = state.signals.filter(signal => [formatFrequency(signal.frequencyHz), signal.label, signal.protocolName, signal.modulation]
    .some(value => String(value || '').toLowerCase().includes(filter)));
  $('#signals-body').innerHTML = rows.length ? rows.map(signal => `
    <tr><td class="frequency">${formatFrequency(signal.frequencyHz)}</td>
    <td>${escapeHTML(signal.label || 'Unlabeled')}</td>
    <td><span class="chip">${escapeHTML(signal.protocolName || signal.modulation)}</span></td>
    <td>${signal.eventCount}</td><td>${timeAgo(signal.lastSeen)}</td>
    <td><button class="row-action share-signal" data-frequency="${signal.frequencyHz}" data-label="${escapeHTML(signal.label || '')}" data-mode="${escapeHTML(signal.modulation)}" title="Share this frequency as a profile">⇧</button></td></tr>`).join('')
    : '<tr><td colspan="6" class="empty-state compact">No discovered signals</td></tr>';
}

function imageReviewHTML(event){return (event.decoderMessages||[]).map((message,index)=>message.artifactType==='image/png'?`<a class="image-review-link" href="/api/images?id=${encodeURIComponent(event.id)}&index=${index}${serverToken?'&token='+encodeURIComponent(serverToken):''}" target="_blank" rel="noopener">Review ${escapeHTML(message.protocol||'decoded')} image</a>`:'').join('');}
function renderEvents() {
  $('#events-body').innerHTML = state.events.length ? state.events.map(event => `
    <tr><td>${new Date(event.startedAt).toLocaleTimeString([], {hour:'2-digit', minute:'2-digit', second:'2-digit'})}${event.simulated ? ' · Demo' : ''}</td>
    <td class="frequency">${formatFrequency(event.frequencyHz)}</td><td>${escapeHTML(event.protocolName || event.modulation)}${event.talkgroupID?`<small>TG ${event.talkgroupID}${event.sourceRadioID?` · Radio ${event.sourceRadioID}`:''}${event.encrypted?' · Encrypted':''}</small>`:''}${event.ctcssHz?`<small>CTCSS ${Number(event.ctcssHz).toFixed(1)} Hz</small>`:''}</td>
    <td>${event.signalDBFS.toFixed(0)} dBFS</td><td>${event.durationSeconds.toFixed(1)}s</td>
    <td class="transcript" title="${escapeHTML(event.transcript || '')}">${escapeHTML(event.transcript || '—')}${imageReviewHTML(event)}</td>
    <td>${event.audioPath ? `<button class="row-action play-event" data-event-id="${escapeHTML(event.id)}" title="Play or pause this recording">▶</button>` : ''}<button class="row-action learn-event" data-event-id="${escapeHTML(event.id)}" title="Confirm this event as a labeled example for local signal intelligence">✓</button></td></tr>`).join('')
    : '<tr><td colspan="7" class="empty-state compact">No events logged</td></tr>';
}

let eventSearchTimer;
async function searchEvents() {
  clearTimeout(eventSearchTimer);
  eventSearchTimer = setTimeout(async()=>{
    try {
      const query=$('#event-search').value.trim();
      state.events=await api(`/api/events?limit=500${query?`&q=${encodeURIComponent(query)}`:''}`);
      renderEvents();
    } catch(error) { toast(error.message,true); }
  },180);
}

function renderProfiles() {
  $('#profile-grid').innerHTML = state.profiles.length ? state.profiles.map(profile => `
    <article class="profile-card ${profile.id === state.selectedProfileID ? 'selected' : ''}" data-profile-id="${escapeHTML(profile.id)}">
      <div class="card-top"><div><h3>${escapeHTML(profile.name)}</h3><p>${escapeHTML(profile.summary || 'Custom scan configuration')}</p></div>${profile.builtIn ? '<span class="chip">Built-in</span>' : ''}</div>
      <div class="profile-stats"><div><span>Ranges</span><strong>${(profile.ranges||[]).length}</strong></div><div><span>Channels</span><strong>${(profile.channels||[]).length}</strong></div><div><span>P25</span><strong>${(profile.p25Systems || []).length}</strong></div><div><span>Receivers</span><strong>${(profile.deviceAssignments||[]).length}</strong></div></div>
      <div class="card-actions">
        <button class="select-profile" title="Use this profile">Use</button>
        <button class="${profile.builtIn ? 'duplicate-profile' : 'edit-profile'}" title="${profile.builtIn ? 'Make an editable copy' : 'Edit this profile'}">${profile.builtIn ? 'Duplicate' : 'Edit'}</button>
        <button class="export-profile" title="Download this profile for sharing">Export</button>
      </div>
    </article>`).join('') : '<div class="empty-state">No profiles yet. Create one or import a shared channel bank.</div>';
}

function renderGlobalPowerStatus() {
  const power=state.status?.powerHat, bar=$('#power-status');
  if(!bar)return;
  bar.hidden=!(power?.available||power?.error);
  if(bar.hidden)return;
  const label=$('#power-status-label'), readings=$('#power-status-readings');
  bar.classList.toggle('warning',!power.available);
  if(!power.available){label.textContent='⚠ Power unavailable';readings.textContent=power.error||'Telemetry unavailable · retrying';return;}
  const battery=Math.max(0,Math.min(100,Number(power.batteryPercentage)||0));
  label.textContent=`${power.charging?'⚡ ':''}${battery.toFixed(0)}% · ${power.powerSource||'Unknown'} · ${Number(power.outputPower).toFixed(1)} W`;
  readings.innerHTML=`<strong>PiPower5</strong><p>${escapeHTML(power.charging?'Charging':power.inputPluggedIn?'External input connected':'Battery operation')}</p><dl><dt>Input</dt><dd>${Number(power.inputVoltage).toFixed(2)} V · ${Number(power.inputCurrent).toFixed(2)} A · ${Number(power.inputPower).toFixed(2)} W</dd><dt>Output</dt><dd>${Number(power.outputVoltage).toFixed(2)} V · ${Number(power.outputCurrent).toFixed(2)} A · ${Number(power.outputPower).toFixed(2)} W</dd><dt>Battery</dt><dd>${Number(power.batteryVoltage).toFixed(2)} V · ${Number(power.batteryCurrent).toFixed(2)} A</dd></dl><small>${power.updatedAt?`Updated ${escapeHTML(timeAgo(power.updatedAt))} ago`:'Live telemetry'}</small>`;
}

function decoderQualificationHTML(decoder) {
  const evidence = decoder.modeFixtures?.length
    ? decoder.modeFixtures.map(item => [item.mode, item.level, item.detail].map(escapeHTML).join(' · ')).join('<br>')
    : escapeHTML(decoder.fixtureEvidence || 'Fixture evidence pending');
  return `<p class="decoder-qualification">Discovered · ${decoder.installed?'yes':'no'}<br>Adapter · ${escapeHTML(decoder.adapterStatus || (decoder.supported?'defined':'unsupported'))}<br>${escapeHTML(decoder.inputContract||'')}<br>${evidence}<br>RF · ${escapeHTML(decoder.rfAcceptance||'Pending')}<br>Audio · ${escapeHTML(decoder.audioAcceptance||'Pending')}${decoder.limitations?`<br>${escapeHTML(decoder.limitations)}`:''}</p>`;
}

function renderHardware() {
  const powerHat=state.status?.powerHat, powerCard=(powerHat?.available||powerHat?.error)?piPowerHatHTML(powerHat):'', systemCard=systemHealthHTML(state.status?.systemHealth);
  $('#device-grid').innerHTML = state.devices.length||powerCard||systemCard ? state.devices.map(device => `
    <article class="hardware-card"><div class="hardware-title"><i class="${device.healthWarning ? 'optional' : device.connected ? 'ready' : device.available ? 'optional' : ''}"></i><h3>${escapeHTML(device.name)}</h3></div>
		<p>${escapeHTML(hardwareActivityText(device))}</p>
      <div class="hardware-detail">${escapeHTML(hardwareCapabilityText(device))}<br>${escapeHTML(hardwareRangeText(device))}<br>${device.firmwareVersion?`${escapeHTML(device.firmwareVersion)} · `:''}${escapeHTML(device.driver)}${device.serial ? ` · ${escapeHTML(device.serial)}` : ''}${device.helperArchitecture ? ` · ${escapeHTML(device.helperArchitecture)}` : ''}</div>
      ${device.healthWarning?`<div class="hardware-warning" role="status">⚠ ${escapeHTML(device.healthWarning)}</div>`:''}
	  ${plutoConnectionControl(device)}
      ${hardwareTelemetryHTML(device)}
      <footer><span>${escapeHTML(device.kind)}</span><span>${device.connected ? (device.healthWarning ? 'Connected · warning' : device.available ? 'Ready' : 'Unavailable') : device.available ? 'Driver ready' : 'Driver needed'}</span></footer>
      ${device.connected ? calibrationControls(device) : ''}
      ${device.connected || device.available ? '' : setupActions(device.kind === 'HackRF' ? 'hackrf' : device.kind === 'RTL-SDR' ? 'rtlsdr' : device.kind === 'PlutoSDR' ? 'plutosdr' : 'soapysdr')}</article>`).join('')+powerCard : '<div class="empty-state">No receiver drivers were detected. Install one below, then refresh.</div>';
  $('#decoder-grid').innerHTML = state.decoders.length ? state.decoders.map(decoder => `
    <article class="hardware-card"><div class="hardware-title"><i class="${decoder.state}"></i><h3>${escapeHTML(decoder.name)}</h3></div>
      <p>${escapeHTML(decoder.note)}</p>${decoderQualificationHTML(decoder)}<footer><span>${escapeHTML(decoder.standards.join(' · '))}</span><span>${decoder.state === 'ready' ? (decoder.id==='analog'?'Built in':'Tool found') : decoder.state==='unsupported'?'Incompatible here':'Tool missing'}</span></footer>
      <div class="card-actions decoder-card-actions"><button class="open-decoder" data-decoder-id="${escapeHTML(decoder.id)}" title="Open the ${escapeHTML(decoder.name)} workspace">Open</button></div>
      ${decoder.state === 'ready' || decoder.id === 'analog' ? '' : setupActions(decoder.id)}</article>`).join('') : '<div class="empty-state">Decoder status is unavailable.</div>';
	$('#device-grid').innerHTML += systemCard;
 $('#measurement-capabilities').innerHTML=(state.capabilities||[]).map(item=>`<article class="hardware-card"><h3>${escapeHTML(item.name)}</h3><p>${item.supported?'Supported':'Unsupported or unaccepted'} · ${escapeHTML(item.fixtureEvidence)}</p><small>${escapeHTML(item.rfAcceptance)}</small></article>`).join('');
 const delivery=state.delivery;
 $('#delivery-summary').textContent=delivery?`${delivery.version} · ${delivery.primaryTarget} · ${delivery.sourceID==='unrecorded'?'Source identity unrecorded':`Source ${delivery.sourceID.slice(0,12)}`} · ${delivery.toolchain}`:'Release identity unavailable';
 $('#delivery-capabilities').innerHTML=(delivery?.features||[]).map(item=>`<article class="hardware-card"><h3>${escapeHTML(item.name)}</h3><strong>${escapeHTML(item.state)}</strong><p>${escapeHTML(item.detail)}</p></article>`).join('');

  renderSetupJob();
	updateReceiverCapabilityControls();
  const remoteList=$('#remote-list'); if(remoteList) remoteList.innerHTML=state.remoteReceivers.map(item=>`<div class="remote-row"><span><strong>${escapeHTML(item.name)}</strong><small>${escapeHTML(item.host)}:${item.port}</small></span><button class="remove-remote" data-remote-id="${escapeHTML(item.id)}" title="Remove this remote receiver">Remove</button></div>`).join('')||'<span class="empty-state compact">No remote receivers saved</span>';
}

function systemHealthHTML(health){
  if(!health?.available)return '';
  const memoryTotal=Number(health.memoryTotalBytes||0),memoryAvailable=Number(health.memoryAvailableBytes||0),memoryUsed=memoryTotal?Math.max(0,memoryTotal-memoryAvailable):0;
  const storageTotal=Number(health.storageTotalBytes||0),storageFree=Number(health.storageFreeBytes||0),storageUsed=storageTotal?Math.max(0,storageTotal-storageFree):0;
  const percent=(used,total)=>total?`${Math.round(used/total*100)}%`:'—', bytes=value=>value?formatBytes(value):'Unavailable', temps=(health.temperatures||[]).map(item=>`${escapeHTML(item.name)} ${Number(item.celsius).toFixed(1)} °C`).join(' · ')||'Unavailable';
  return `<article id="system-health-card" class="hardware-card system-health-card"><div class="hardware-title"><i class="ready"></i><h3>System health</h3></div><p>Read-only host metrics · updated ${health.updatedAt?timeAgo(health.updatedAt):'now'}</p><div class="system-health-grid"><div><span>CPU load</span><strong>${Number.isFinite(Number(health.load1))?Number(health.load1).toFixed(2):'—'}</strong><small>${health.cpuCount||'—'} logical CPUs</small></div><div><span>Memory</span><strong>${percent(memoryUsed,memoryTotal)}</strong><small>${bytes(memoryUsed)} / ${bytes(memoryTotal)}</small></div><div><span>Storage</span><strong>${percent(storageUsed,storageTotal)}</strong><small>${bytes(storageFree)} free</small></div><div><span>Temperature</span><strong>${temps}</strong><small>thermal sensors</small></div><div><span>GPU</span><strong>${escapeHTML(health.gpu||'Unavailable')}</strong><small>platform graphics</small></div><div><span>Uptime</span><strong>${health.uptimeSeconds?compactDuration(health.uptimeSeconds):'—'}</strong><small>host uptime</small></div></div></article>`;
}

function piPowerHatHTML(power){if(!power.available)return `<article id="power-hat-card" data-power-error="true" class="hardware-card power-hat-card"><div class="hardware-title"><i class="warning"></i><h3>PiPower5 power HAT</h3></div><p>${escapeHTML(power.error||'Telemetry unavailable')}</p><footer><span>Readings unavailable · retrying automatically</span></footer></article>`;const battery=Math.max(0,Math.min(100,Number(power.batteryPercentage)||0)),source=power.powerSource||'Unknown';return `<article id="power-hat-card" class="hardware-card power-hat-card"><div class="hardware-title"><i class="ready"></i><h3>PiPower5 power HAT</h3></div><p id="power-hat-source">${escapeHTML(source)} power · ${power.charging?'charging':power.inputPluggedIn?'external input connected':'battery operation'}</p><div class="power-hat-battery"><span><i id="power-hat-level" style="width:${battery}%"></i></span><strong id="power-hat-percent">${battery.toFixed(0)}%</strong></div><dl class="power-hat-readings"><dt>Input</dt><dd id="power-hat-input">${Number(power.inputVoltage).toFixed(2)} V · ${Number(power.inputCurrent).toFixed(2)} A · ${Number(power.inputPower).toFixed(2)} W</dd><dt>Output</dt><dd id="power-hat-output">${Number(power.outputVoltage).toFixed(2)} V · ${Number(power.outputCurrent).toFixed(2)} A · ${Number(power.outputPower).toFixed(2)} W</dd><dt>Battery</dt><dd id="power-hat-battery">${Number(power.batteryVoltage).toFixed(2)} V · ${Number(power.batteryCurrent).toFixed(2)} A</dd></dl><footer><span>Pi power</span><span id="power-hat-updated">${power.updatedAt?`Updated ${timeAgo(power.updatedAt)} ago`:'Live telemetry'}</span><a href="http://${location.hostname}:34001/" target="_blank" rel="noopener">Open full PiPower dashboard</a></footer></article>`;}
function renderPiPowerHatStatus(){const power=state.status?.powerHat,card=$('#power-hat-card');if(!power?.available){if(power?.error){if(card)card.outerHTML=piPowerHatHTML(power);else if(state.view==='hardware')renderHardware();}else card?.remove();return;}if(card?.dataset.powerError){card.outerHTML=piPowerHatHTML(power);return;}if(!card){if(state.view==='hardware')renderHardware();return;}const battery=Math.max(0,Math.min(100,Number(power.batteryPercentage)||0));$('#power-hat-source').textContent=`${power.powerSource||'Unknown'} power · ${power.charging?'charging':power.inputPluggedIn?'external input connected':'battery operation'}`;$('#power-hat-level').style.width=`${battery}%`;$('#power-hat-percent').textContent=`${battery.toFixed(0)}%`;$('#power-hat-input').textContent=`${Number(power.inputVoltage).toFixed(2)} V · ${Number(power.inputCurrent).toFixed(2)} A · ${Number(power.inputPower).toFixed(2)} W`;$('#power-hat-output').textContent=`${Number(power.outputVoltage).toFixed(2)} V · ${Number(power.outputCurrent).toFixed(2)} A · ${Number(power.outputPower).toFixed(2)} W`;$('#power-hat-battery').textContent=`${Number(power.batteryVoltage).toFixed(2)} V · ${Number(power.batteryCurrent).toFixed(2)} A`;$('#power-hat-updated').textContent=power.updatedAt?`Updated ${timeAgo(power.updatedAt)} ago`:'Live telemetry';}

function setCapabilityVisibility(id,visible){const control=$('#'+id),container=control?.closest('label');if(container)container.classList.toggle('capability-hidden',!visible);if(control)control.disabled=!visible;}
function updateReceiverCapabilityControls(){
	for(const [prefix,selector] of [['live','live-radio-device'],['tuner','tuner-device'],['band','band-device'],['mapper','mapper-device']]){
		const device=state.devices.find(item=>item.id===$('#'+selector)?.value),hackrf=device?.kind==='HackRF';
		for(const suffix of ['lna','vga','amp'])setCapabilityVisibility(`${prefix}-${suffix}`,hackrf);
		if(prefix==='mapper')setCapabilityVisibility('mapper-amp-mode',hackrf);
		const rate=$('#'+prefix+'-rate');
		if(rate&&device){for(const option of rate.options){const value=Number(option.value),maximum=Number(device.sampleRateLimit||device.driverSampleRateMaximumHz||0),minimum=Math.max(Number(device.sampleRateMinimumHz||0),hackrf?8e6:0),unsupported=value>0&&((maximum>0&&value>maximum)||(minimum>0&&value<minimum));option.disabled=unsupported;option.hidden=unsupported;}if(rate.selectedOptions[0]?.disabled)rate.value='0';}
		if(prefix==='live'||prefix==='tuner')setCapabilityVisibility(`${prefix}-bias`,hackrf);
	}
	updateFPVControls();
}

function plutoConnectionControl(device){
 if(device.kind!=='PlutoSDR'||!device.transports?.length)return '';
 return `<label class="hardware-mode">Connection<select class="pluto-connection-mode" data-device-id="${escapeHTML(device.id)}" ${state.status?.running?'disabled':''}>${device.transports.some(option=>option.uri===device.transport)?'':`<option value="" selected disabled>Saved connection unavailable</option>`}${device.transports.map(option=>`<option value="${escapeHTML(option.uri)}" ${option.uri===device.transport?'selected':''}>${escapeHTML(option.label)}</option>`).join('')}</select><small>${escapeHTML(device.transport||'Driver-selected connection')} · saved on the Pi</small></label>`;
}
$('#device-grid').addEventListener('change',async event=>{
 const select=event.target.closest('.pluto-connection-mode');if(!select)return;
 select.disabled=true;
 try{await api('/api/devices/pluto-transport',{method:'PUT',body:JSON.stringify({deviceID:select.dataset.deviceId,uri:select.value})});await refreshAll();toast('Pluto connection saved');}catch(error){toast(error.message,true);renderHardware();}finally{select.disabled=false;}
});

function hardwareRangeText(device){return device.frequencyMinimumHz&&device.frequencyMaximumHz?`${formatFrequency(device.frequencyMinimumHz)}–${formatFrequency(device.frequencyMaximumHz)} nominal · ${device.frequencyRangeNote||'model-dependent range'}`:'Frequency range reported by the installed driver';}

function hardwareCapabilityText(device){
  const channels = Number.isInteger(device.receiveChannels) && device.receiveChannels >= 0
    ? `${device.receiveChannels} RX channel${device.receiveChannels === 1 ? '' : 's'}`
    : '';
  if (device.kind !== 'PlutoSDR') {
    const controls = device.kind === 'HackRF' ? 'LNA 0–40 dB · VGA 0–62 dB · RF amp · antenna power · 8–20 MS/s in GP-SDR' : device.kind === 'RTL-SDR' ? 'Tuner AGC/manual gain · PPM correction · 0.225–3.2 MS/s' : 'SoapySDR gain · PPM and device-specific controls';
    return [channels, controls].filter(Boolean).join(' · ');
  }
  const rates=device.sampleRateMinimumHz&&device.driverSampleRateMaximumHz?`${(device.sampleRateMinimumHz/1e6).toFixed(3)}–${(device.driverSampleRateMaximumHz/1e6).toFixed(2)} MS/s capture range`:'';
  return [channels,device.supportsAGC?'AGC + manual gain':'manual gain',rates,device.filterBandwidthLimitHz?`filters to ${(device.filterBandwidthLimitHz/1e6).toFixed(0)} MHz`:'',device.transport?`via ${device.transport}`:''].filter(Boolean).join(' · ');
}

function hardwareActivityText(device) {
  const mapperJob=(state.mapper?.jobs||[]).find(job=>job.config?.deviceID===device.id&&(job.state==='running'||job.state==='stopping'));
  if(mapperJob)return `Mapper · ${mapperJob.name} · ${mapperJob.progress?.mode||mapperJob.config?.mode||'active'}`;
  const p25Receivers=state.integrations?.p25?.receiverDeviceIDs||[];
  const telemetryDeviceID=state.status?.receiverTelemetry?.deviceID;
  if(device.connected&&(p25Receivers.includes(device.id)||telemetryDeviceID===device.id))return `Streaming · ${state.status.mode}`;
  return device.note||'Connected and ready for assignment.';
}

function hardwareTelemetryHTML(device) {
  const telemetry=state.status?.receiverTelemetry;
  if(!telemetry||telemetry.deviceID!==device.id)return '';
  const snr=Number(telemetry.signalDBFS)-Number(telemetry.noiseDBFS), stateText=telemetry.overloaded?'Overloaded':telemetry.signalDetected?'Signal':'Noise only';
  return `<div class="hardware-live"><span>${escapeHTML(stateText)}</span><strong>${Number(telemetry.signalDBFS).toFixed(1)} dBFS</strong><small>SNR ${snr.toFixed(1)} dB · noise ${Number(telemetry.noiseDBFS).toFixed(1)} · ${Number(telemetry.sampleRateHz/1e6).toFixed(1)} MS/s${state.status.droppedSamples?` · ${state.status.droppedSamples} drops`:''}</small>${telemetry.inputWarning?`<small class="hardware-warning">⚠ ${escapeHTML(telemetry.inputWarning)}</small>`:''}</div>`;
}

function calibrationControls(device) {
  const c = device.calibration;
  const reference = c?.referenceHz ? c.referenceHz / 1e6 : state.spectrum?.centerFrequencyHz ? state.spectrum.centerFrequencyHz / 1e6 : 98.1;
  const status = c ? `${c.ppmCorrection >= 0 ? '+' : ''}${c.ppmCorrection} PPM · Q ${c.iqGain.toFixed(3)} · ${c.iqPhase >= 0 ? '+' : ''}${c.iqPhase.toFixed(1)}° · ${Math.round(c.confidence*100)}%` : 'Not calibrated';
  return `<div class="calibration-box" data-calibration-device="${escapeHTML(device.id)}">
    <div><strong>Calibration</strong><span>${escapeHTML(status)}</span></div>
    <label>Reference · MHz<input class="calibration-reference" type="number" min="0.001" step="0.000001" value="${reference}" title="Known active carrier used to measure frequency and I/Q error"></label>
    <div class="calibration-actions"><button class="auto-calibration" title="Measure, save, and apply calibration for this receiver">Auto calibrate</button><button class="edit-calibration" title="Save the displayed tuner PPM and I/Q controls for this receiver">Save current</button>${c ? '<button class="reset-calibration" title="Remove saved calibration">Reset</button>' : ''}</div>
  </div>`;
}

function updateCharacterizationRangeControls(){const mode=$('#characterization-range-mode')?.value||'receiver';$$('.characterization-antenna-range').forEach(item=>item.classList.toggle('hidden',mode!=='antenna'));$$('.characterization-custom-range').forEach(item=>item.classList.toggle('hidden',mode!=='custom'));}
function updateCharacterizationGainControls(){const saved=$('#characterization-use-calibration')?.checked;for(const id of ['characterization-gain','characterization-lna','characterization-vga','characterization-amp']){const control=$('#'+id);if(control)control.disabled=!!saved||!!state.characterization?.running;}}

function renderCharacterization(){
  const form=$('#characterization-form');if(!form)return;const status=state.characterization||{},results=status.results||[],connected=state.devices.filter(device=>device.connected&&device.available&&device.kind!=='Remote');
  const selected=new Set($$('#characterization-devices input:checked').map(input=>input.value));
  $('#characterization-devices').innerHTML=connected.length?connected.map((device,index)=>`<label title="${escapeHTML(device.frequencyRangeNote||'Receiver tuning range')}"><input type="checkbox" value="${escapeHTML(device.id)}" ${selected.size?selected.has(device.id)?'checked':'':index<2?'checked':''}><span><strong>${escapeHTML(receiverLabel(device,connected))}</strong><small>${device.frequencyMinimumHz&&device.frequencyMaximumHz?`${formatFrequency(device.frequencyMinimumHz)}–${formatFrequency(device.frequencyMaximumHz)}`:'Driver-defined range'}</small></span></label>`).join(''):'<span>No connected receivers</span>';
  const running=!!status.running,total=results.reduce((sum,item)=>sum+Number(item.totalPoints||0),0),complete=results.reduce((sum,item)=>sum+Number(item.completedPoints||0),0),percent=total?Math.round(complete/total*100):0;
  $('#characterization-state').textContent=running?`${percent}%`:(results.length?'Complete':'Idle');$('#characterization-state').className=`chip ${running?'ready':''}`;$('#characterization-stop').disabled=!running;$('#characterization-start-button').disabled=running||!connected.length;$('#characterization-clear').disabled=running||!results.length;$('#characterization-export').disabled=!results.some(item=>item.points?.length);
  form.querySelectorAll('input,select').forEach(control=>control.disabled=running);$('#characterization-progress-bar').style.width=`${percent}%`;
  const eta=status.expectedCompletionAt?new Date(status.expectedCompletionAt):null;$('#characterization-detail').textContent=running?`${complete} of ${total} points · ${eta?`about ${compactDuration(Math.max(0,(eta-Date.now())/1000))} remaining`:'calculating'} · receivers run in parallel`:status.lastError||status.measurementNotice||'Ambient comparison only; laboratory sensitivity requires a calibrated source.';
  $('#characterization-results').innerHTML=results.map((result,index)=>{const points=result.points||[],progress=result.totalPoints?Math.round(result.completedPoints/result.totalPoints*100):0,current=result.currentFrequencyHz?` · now ${formatFrequency(result.currentFrequencyHz)}`:'';return `<article class="characterization-result ${result.error?'error':''}"><div class="characterization-result-head"><div><h3>${escapeHTML(result.deviceName)}</h3><span>${escapeHTML(result.deviceKind)} · ${formatFrequency(result.testedMinimumHz)}–${formatFrequency(result.testedMaximumHz)}${current}</span></div><strong>${progress}%</strong></div><canvas data-characterization-chart="${index}" height="150" aria-label="Observed response across tested frequencies"></canvas><div class="characterization-metrics"><div><span>Best observed</span><strong>${result.bestObservedFrequencyHz?formatFrequency(result.bestObservedFrequencyHz):'—'}</strong></div><div><span>Average noise</span><strong>${points.length?Number(result.averageNoiseDBFS).toFixed(1)+' dBFS':'—'}</strong></div><div><span>Detected</span><strong>${result.detectedPoints||0} / ${result.completedPoints||0}</strong></div><div><span>Overloaded</span><strong>${result.overloadedPoints||0}</strong></div></div><p>${escapeHTML(result.error||result.recommendation||result.frequencyRangeNote||'Waiting for measurements')}</p></article>`;}).join('')||'<div class="empty-state compact">Select both receivers, choose a full, antenna, or custom range, then start a comparison.</div>';
  updateCharacterizationRangeControls();updateCharacterizationGainControls();requestAnimationFrame(()=>results.forEach((result,index)=>drawCharacterizationChart($(`[data-characterization-chart="${index}"]`),result.points||[])));
}

function drawCharacterizationChart(canvas,points){if(!canvas)return;const ratio=Math.min(devicePixelRatio||1,2),width=Math.max(320,canvas.clientWidth||640),height=150;canvas.width=width*ratio;canvas.height=height*ratio;const ctx=canvas.getContext('2d');ctx.scale(ratio,ratio);ctx.fillStyle='#070b10';ctx.fillRect(0,0,width,height);ctx.strokeStyle='#202a34';ctx.lineWidth=1;for(let line=1;line<4;line++){const y=line*height/4;ctx.beginPath();ctx.moveTo(0,y);ctx.lineTo(width,y);ctx.stroke();}if(points.length<2)return;const values=points.map(point=>Number(point.relativeScore)||0),noise=points.map(point=>Number(point.noiseDBFS)||-120),minNoise=Math.min(...noise),maxNoise=Math.max(...noise, minNoise+1);ctx.strokeStyle='#667584';ctx.lineWidth=1.2;ctx.beginPath();noise.forEach((value,index)=>{const x=index/(points.length-1)*width,y=height-12-(value-minNoise)/(maxNoise-minNoise)*(height-24);index?ctx.lineTo(x,y):ctx.moveTo(x,y);});ctx.stroke();ctx.strokeStyle='#49d5aa';ctx.lineWidth=2;ctx.beginPath();values.forEach((value,index)=>{const x=index/(points.length-1)*width,y=height-12-clampNumber(value,0,100)/100*(height-24);index?ctx.lineTo(x,y):ctx.moveTo(x,y);});ctx.stroke();}
function clampNumber(value,min,max){return Math.min(max,Math.max(min,value));}

function renderTuner() {
  const select = $('#tuner-device');
	const liveSelect = $('#live-radio-device');
  if (!select) return;
	updateTunerModeAvailability();
  const connected = state.devices.filter(device => device.connected && device.kind !== 'Simulator');
  const ready = connected.filter(device => device.available);
  const signature = ready.map(device => `${device.id}:${device.available}`).join();
  if (select.dataset.signature !== signature) {
    select.innerHTML = ready.length ? ready.map(device => `<option value="${escapeHTML(device.id)}">${escapeHTML(receiverLabel(device,ready))}</option>`).join('') : '<option value="">No ready receiver</option>';
		if (liveSelect) liveSelect.innerHTML = select.innerHTML;
    select.dataset.signature = signature;
  }
  const tuning = state.status?.running && state.status?.activeProfileID === 'quick-tune';
	const tunedChannel = state.mixer.find(item => item.id === 'quick-tune-channel')?.channel;
	renderTunerVFOs(tuning, tunedChannel);
	if (tuning && tunedChannel) {
		if (document.activeElement !== $('#tuner-frequency') && $('#tuner-frequency').dataset.pending !== 'true') {
			const listenMHz = (tunedChannel.frequencyHz / 1e6).toFixed(6);
			$('#tuner-frequency').value = listenMHz;
			renderTunerDigits(Number(listenMHz));
		}
		if (document.activeElement !== $('#tuner-mode')) $('#tuner-mode').value = tunedChannel.mode;
		if (document.activeElement !== $('#live-mode')) $('#live-mode').value = tunedChannel.mode;
		if (document.activeElement !== $('#tuner-bandwidth')) $('#tuner-bandwidth').value = tunedChannel.bandwidthHz / 1e3;
		if (document.activeElement !== $('#live-bandwidth')) $('#live-bandwidth').value = tunedChannel.bandwidthHz / 1e3;
	}
	const telemetry=state.status?.receiverTelemetry, receiving=!!telemetry?.signalDetected, overloaded=!!telemetry?.overloaded;
 if(!tuning)tunerRecordingInitialized=false;
 if(tuning&&telemetry&&!tunerRecordingInitialized){$('#tuner-record-audio').checked=!!telemetry.recordAudio;$('#tuner-record-iq').checked=!!telemetry.recordIQ;tunerRecordingInitialized=true;}
	for (const prefix of ['live','tuner']) { const light=$('#'+prefix+'-signal-light')?.parentElement; if(light){light.classList.toggle('active',receiving);light.classList.toggle('overloaded',overloaded);} const label=$('#'+prefix+'-signal-text'); if(label) label.textContent=overloaded?`Overload ${Number(telemetry.clippedPercent).toFixed(1)}%`:receiving?'Signal':'No signal'; }
  $('#tuner-start').disabled = !ready.length || tunerSubmitting;
	$('#tuner-start').textContent=tunerSubmitting?'Tuning…':tuning&&$('#tuner-lock-center').checked?'Apply VFO':tuning?'Retune':'Tune';
  $('#tuner-stop').disabled = !tuning;
  const hardwareMHz=state.spectrum?.centerFrequencyHz?(state.spectrum.centerFrequencyHz/1e6).toFixed(6):'starting',listenMHz=Number($('#tuner-frequency').value||0).toFixed(6);
	const intelligence=state.status?.signalAnalysis, analysisText=intelligence?.modulation&&intelligence.modulation!=='UNKNOWN'?` · ${intelligence.modulation} ${Math.round((intelligence.confidence||0)*100)}%`:'';
	const detectionActive=!!(intelligence?.modulation||intelligence?.signalFamily||intelligence?.summary);
	$('#tuner-decoder-state').textContent=detectionActive?'Evidence':'Idle';
	$('#tuner-decoder-state').className=`chip ${detectionActive?'ready':''}`;
	$('#tuner-detected-modulation').textContent=intelligence?.modulation||'—';
	$('#tuner-detected-confidence').textContent=Number.isFinite(Number(intelligence?.confidence))?`${Math.round(Number(intelligence.confidence)*100)}%`:'—';
	$('#tuner-detected-protocol').textContent=intelligence?.signalFamily||'Not confirmed';
	$('#tuner-detected-activity').textContent=detectionActive?(intelligence?.summary||'Recent evidence'):'—';
	$('#tuner-decoder-detail').textContent=detectionActive?((intelligence.evidence||[]).join(' · ')||'Waveform evidence is available; protocol confirmation still requires a valid decoder frame or authoritative match.'):'Start the tuner to expose detection and decoder evidence.';
	const appliedDevice=state.devices.find(item=>item.id===telemetry?.deviceID),applied=telemetry?.sampleRateHz?`${(telemetry.sampleRateHz/1e6).toFixed(2)} MS/s · ${appliedDevice?.kind==='HackRF'?`LNA ${telemetry.lnaGainDB} · VGA ${telemetry.vgaGainDB} · amp ${telemetry.ampEnabled?'on':'off'}`:`gain ${Number(telemetry.gainDB).toFixed(1)} dB`}`:'';
	$('#tuner-status').textContent = state.status?.lastError || (tuning ? `Hardware ${hardwareMHz} MHz · Listen ${listenMHz} MHz${applied?` · Configured ${applied}`:''}${analysisText}${telemetry?.recordAudio?' · Saving audio':''}${telemetry?.recordIQ?' · Saving original IQ':''}` : ready.length ? 'Ready to tune.' : connected.length ? 'A receiver is connected but its driver is not ready. Open Hardware and refresh it.' : 'Connect a receiver, then refresh Hardware.');
  const snapshot = state.spectrum;
  if (snapshot?.binsDBFS?.length) {
		const sorted=[...snapshot.binsDBFS].sort((a,b)=>a-b),noise=sorted[Math.floor(sorted.length*.25)]??-120,peak=Math.max(...snapshot.binsDBFS),snr=Math.max(0,peak-noise);
    $('#tuner-center').textContent = formatFrequency(snapshot.centerFrequencyHz);
		if(tuning&&document.activeElement!==$('#tuner-hardware-center'))$('#tuner-hardware-center').value=(snapshot.centerFrequencyHz/1e6).toFixed(6);
    $('#tuner-span').textContent = `${(snapshot.sampleRateHz / 1e6).toFixed(2)} MS/s · ${snapshot.binsDBFS.length} bins · ~${snr.toFixed(1)} dB SNR`;
    $('#waterfall-start').textContent = formatFrequency(snapshot.startFrequencyHz);
    $('#waterfall-mid').textContent = formatFrequency(snapshot.centerFrequencyHz);
    $('#waterfall-end').textContent = formatFrequency(snapshot.endFrequencyHz);
		$('#live-waterfall-start').textContent = formatFrequency(snapshot.startFrequencyHz);
		$('#live-waterfall-mid').textContent = formatFrequency(snapshot.centerFrequencyHz);
		$('#live-waterfall-end').textContent = formatFrequency(snapshot.endFrequencyHz);
  }
}

function tunerPassbandContains(frequencyHz) {
  const snapshot=state.spectrum, bandwidth=Number($('#tuner-bandwidth')?.value||12.5)*1000;
  return !!(snapshot?.startFrequencyHz && frequencyHz-bandwidth/2>=snapshot.startFrequencyHz && frequencyHz+bandwidth/2<=snapshot.endFrequencyHz);
}
function renderTunerVFOs(tuning, primary) {
  const list=$('#tuner-vfo-list'); if(!list)return;
  const items=[{id:'primary',frequencyHz:Number(primary?.frequencyHz||$('#tuner-frequency')?.value*1e6||0),mode:primary?.mode||$('#tuner-mode')?.value||'auto',primary:true},...tunerVFOs];
  list.innerHTML=items.map(item=>`<div class="tuner-vfo-card ${item.primary?'selected':''}" data-vfo-id="${escapeHTML(item.id)}"><button class="tuner-vfo-select" type="button" data-vfo-select="${escapeHTML(item.id)}"><strong>${formatFrequency(item.frequencyHz)}</strong><small>${escapeHTML(String(item.mode).toUpperCase())}${item.primary?' · main':''}</small></button><span class="tuner-vfo-state">${tuning?'Ready':'Queued'}</span>${item.primary?'':'<button class="tuner-vfo-delete" type="button" data-vfo-delete="'+escapeHTML(item.id)+'" title="Remove this virtual tuner" aria-label="Remove virtual tuner">×</button>'}</div>`).join('');
}
function addTunerVFO(frequencyHz) {
  if(!Number.isFinite(frequencyHz)||!tunerPassbandContains(frequencyHz)) return toast('That frequency is outside the active receiver bandwidth.',true);
  if(tunerVFOs.some(item=>Math.abs(item.frequencyHz-frequencyHz)<1)||Math.abs(Number($('#tuner-frequency').value)*1e6-frequencyHz)<1)return toast('That frequency is already tuned.');
  tunerVFOs.push({id:crypto.randomUUID(),frequencyHz,mode:$('#tuner-mode').value,bandwidthHz:Number($('#tuner-bandwidth').value)*1000});
  renderTuner(); toast(`Added virtual tuner at ${formatFrequency(frequencyHz)}`);
}
function selectTunerVFO(id){const item=tunerVFOs.find(vfo=>vfo.id===id);if(!item)return;setTunerListenFrequency(item.frequencyHz,{apply:!!(state.status?.running&&state.status?.activeProfileID==='quick-tune'),preserveCenter:true});$('#tuner-mode').value=item.mode;$('#tuner-bandwidth').value=item.bandwidthHz/1000;renderTuner();}

function tunerRequest() {
  const deviceID=$('#tuner-device').value,device=state.devices.find(item=>item.id===deviceID),hackrf=device?.kind==='HackRF';
  return {deviceID,frequencyHz:Number($('#tuner-frequency').value)*1e6,mode:$('#tuner-mode').value,
    bandwidthHz:Number($('#tuner-bandwidth').value)*1000,sampleRateHz:Number($('#tuner-rate').value),gainDB:Number($('#tuner-gain').value),
    lnaGainDB:hackrf?Number($('#tuner-lna').value):0,vgaGainDB:hackrf?Number($('#tuner-vga').value):0,ppmCorrection:Number($('#tuner-ppm').value),
    ampEnabled:hackrf&&$('#tuner-amp').checked,antennaPower:hackrf&&$('#tuner-bias').checked,iqDCRemoval:$('#tuner-dc').checked,
    iqGain:Number($('#tuner-iq-gain').value),iqPhase:Number($('#tuner-iq-phase').value),iqSwap:$('#tuner-iq-swap').checked,
    autoGain:$('#tuner-agc').checked,squelchDB:Number($('#tuner-squelch').value),monitorOpen:$('#tuner-monitor-open').checked,
    recordAudio:$('#tuner-record-audio').checked,recordIQ:$('#tuner-record-iq').checked,noiseReduction:$('#tuner-noise').value,useCalibration:$('#tuner-use-calibration').checked,lockCenter:$('#tuner-lock-center').checked,
    hardwareCenterHz:$('#tuner-lock-center').checked&&state.status?.running&&state.status?.activeProfileID==='quick-tune'?(state.spectrum?.centerFrequencyHz||0):(Number($('#tuner-hardware-center').value)*1e6||0)};
}

const decoderModeMap={digital:'dsd-fme',dmr:'dmr',p25:'dsd-fme',nxdn:'nxdn',nxdn48:'nxdn48',nxdn96:'nxdn96','d-star':'d-star',ysf:'ysf',m17:'m17',pocsag:'multimon-ng',acars:'acarsdec','ads-b':'dump1090','rtl-433':'rtl-433',ais:'ais'};
function decoderForSelectedMode(mode){return decoderModeMap[String(mode||'').toLowerCase()]||'';}
function updateTunerModeAvailability(){
	const select=$('#tuner-mode'); if(!select)return;
	const ready=new Set(state.decoders.filter(decoder=>decoder.state==='ready').map(decoder=>decoder.id));
	for(const option of select.options){
		const decoder=decoderForSelectedMode(option.value),available=!decoder||ready.has(decoder);
		option.disabled=!available;
		option.title=available?'':`${option.text} requires its decoder in Hardware`;
	}
	const selected=select.selectedOptions[0];
	if(selected?.disabled){
		tunerModeAvailabilityNote=`${selected.text} is not ready on this box. Switched to Auto; open Hardware to repair or refresh the decoder.`;
		select.value='auto';
		const liveMode=$('#live-mode'); if(liveMode)liveMode.value='auto';
	}
	const note=$('#tuner-mode-note');
	if(note){note.textContent=tunerModeAvailabilityNote;note.classList.toggle('hidden',!tunerModeAvailabilityNote);}
}
function profileModeOptions(){return '<option value="auto">Auto</option><option value="am">AM</option><option value="nfm">NFM</option><option value="wfm">WFM</option><option value="digital">Digital auto</option><option value="dmr">DMR</option><option value="p25">P25 conventional</option><option value="nxdn">NXDN</option><option value="nxdn48">NXDN48</option><option value="d-star">D-STAR</option><option value="ysf">YSF</option><option value="m17">M17</option>'}
function profileDecoderOptions(){return '<option value="">Auto / analog</option><option value="dmr">DMR · DSD-FME</option><option value="dsd-fme">Digital voice · DSD-FME</option><option value="nxdn">NXDN · DSD-FME</option><option value="d-star">D-STAR · DSD-FME</option><option value="ysf">YSF · DSD-FME</option><option value="m17">M17 · DSD-FME</option><option value="rtl-433">rtl_433 sensors</option><option value="dump1090">ADS-B / Mode S</option><option value="multimon-ng">POCSAG / FLEX</option><option value="acarsdec">ACARS</option><option value="ais">AIS</option>'}

function decoderMatchesEvent(decoder, event) {
  const identity = `${event.protocolName || ''} ${event.modulation || ''}`.toLowerCase();
  if (decoder.id === 'analog') return !event.protocolName && ['am','nfm','wfm','fm'].includes(String(event.modulation || '').toLowerCase());
  if (decoder.id === 'p25') return identity.includes('p25');
  return (event.decoderMessages || []).some(message => message.decoderID === decoder.id);
}

function decoderMatchesConfig(decoderID,value){value=String(value||'').toLowerCase();if(decoderID==='dsd-fme')return ['dsd-fme','dmr','nxdn','nxdn48','nxdn96','d-star','ysf','m17'].includes(value);return value===decoderID;}

function renderDecoders(polling=false) {
  const nav = $('#decoder-nav'), detail = $('#decoder-detail');
  if (!nav || !detail) return;
  // Preserve an open menu or focused control across polling updates.
  if (detail.contains(document.activeElement) && document.activeElement.matches('input,select,textarea')) return;
  if (state.decoders.length && !state.decoders.some(item => item.id === state.selectedDecoderID)) state.selectedDecoderID = state.decoders[0].id;
  nav.innerHTML = state.decoders.map(decoder => `<button class="decoder-nav-item ${decoder.id === state.selectedDecoderID ? 'active' : ''}" data-decoder-id="${escapeHTML(decoder.id)}" aria-pressed="${decoder.id === state.selectedDecoderID}">
    <i class="${escapeHTML(decoder.state)}"></i><span><strong>${escapeHTML(decoder.name)}</strong><small>${escapeHTML(decoder.standards.slice(0,2).join(' · '))}</small></span></button>`).join('');
  const decoder = state.decoders.find(item => item.id === state.selectedDecoderID);
  if (!decoder) { detail.innerHTML = '<div class="empty-state">No decoders found</div>'; return; }
  if (decoder.id === 'p25') {
    if(polling&&Date.now()-(state.p25LastRender||0)<1500)return;
    state.p25LastRender=Date.now();
    const focused=detail.contains(document.activeElement)&&document.activeElement.matches('button')?{id:document.activeElement.id,eventID:document.activeElement.dataset.eventId}:null;
    detail.innerHTML = renderP25DecoderWorkspace();
    if(focused){const button=focused.id?document.getElementById(focused.id):[...detail.querySelectorAll('[data-event-id]')].find(item=>item.dataset.eventId===focused.eventID);button?.focus({preventScroll:true});}
    return;
  }
  const events = state.events.filter(event => decoderMatchesEvent(decoder,event)).slice(0,12);
  const relevantProfiles = state.profiles.filter(profile => decoder.id === 'p25' ? (profile.p25Systems || []).length :
	profile.channels.some(channel => decoder.id === 'analog' ? ['am','nfm','wfm','fm','auto'].includes(channel.mode) : decoderMatchesConfig(decoder.id,channel.decoder)) ||
	profile.ranges.some(range => decoderMatchesConfig(decoder.id,range.decoder)));
  const setup = decoder.state === 'ready' || decoder.id === 'analog' ? '' : setupActions(decoder.id);
  const p25 = decoder.id === 'p25' ? renderP25DecoderWorkspace() : '';
  detail.innerHTML = `<article class="panel decoder-hero">
    <div><div class="decoder-heading"><i class="${escapeHTML(decoder.state)}"></i><h2>${escapeHTML(decoder.name)}</h2><span class="chip">${decoder.state === 'ready' ? (decoder.id==='analog'?'Built in':'Tool found') : decoder.state==='unsupported'?'Incompatible here':'Tool missing'}</span></div>
	<p>${escapeHTML(decoder.note)}</p>${decoderQualificationHTML(decoder)}<div class="decoder-standards">${decoder.standards.map(item=>`<span>${escapeHTML(item)}</span>`).join('')}</div></div><div class="card-actions"><button class="decoder-new-profile" data-decoder-config="${escapeHTML(decoder.id)}" title="Create a channel or range configuration for this decoder">New configuration</button>${setup}</div></article>
    ${p25}
    <div class="decoder-columns">
      <article class="panel"><div class="panel-head"><div><h2>Profiles</h2><span>Configurations using this decoder</span></div></div><div class="decoder-profile-list">${relevantProfiles.length ? relevantProfiles.map(profile=>`<button class="decoder-profile" data-profile-id="${escapeHTML(profile.id)}"><span><strong>${escapeHTML(profile.name)}</strong><small>${escapeHTML(profile.summary || '')}</small></span><b>Use</b></button>`).join('') : '<div class="empty-state compact">No matching profiles</div>'}</div></article>
	  <article class="panel"><div class="panel-head"><div><h2>Recent activity</h2><span>${decoder.id==='analog'?'Recent analog observations':'Events with decoder output'}</span></div></div><div class="decoder-event-list">${events.length ? events.map(event=>{const message=event.decoderMessages?.find(item=>item.decoderID===decoder.id),details=message?[message.timeSlot?`Slot ${message.timeSlot}`:'',message.colorCode?`CC ${message.colorCode}`:'',message.talkgroup?`TG ${message.talkgroup}`:'',message.sourceID?`Source ${message.sourceID}`:'',message.encrypted?'Encrypted':''].filter(Boolean).join(' · '):'';return `<div><span><strong>${escapeHTML(event.label || formatFrequency(event.frequencyHz))}</strong><small>${formatFrequency(event.frequencyHz)} · ${timeAgo(event.startedAt)}${details?` · ${escapeHTML(details)}`:''}</small></span><b>${escapeHTML(message?.protocol || event.modulation)}</b>${imageReviewHTML(event)}</div>`;}).join('') : '<div class="empty-state compact">No decoded activity yet</div>'}</div></article>
    </div>`;
}

function renderP25DecoderWorkspace() {
  const status = state.p25Status || {};
	const p25Running=status.state==='running';
	const p25Audio=status.audioState==='receiving'?`Receiving ${status.audioSampleRateHz?`${status.audioSampleRateHz/1000} kHz`:''}`:status.audioState==='idle'?'No recent PCM':status.audioState==='waiting'?'Waiting for voice':'Not running';
  const profile = state.profiles.find(item=>item.id===((p25Running?status.profileID:null)||state.p25ProfileID||status.profileID||state.status?.activeProfileID)) || state.profiles.find(item=>(item.p25Systems||[]).length);
	const activeP25DeviceIDs=status.state==='running' ? (status.receiverDeviceIDs||[]) : [];
	const activeP25DeviceID=activeP25DeviceIDs[0]||'';
	const displayedP25DeviceID=activeP25DeviceID||state.p25DeviceID;
  const multiReceiverMode=state.p25DeviceID==='__multi__'||activeP25DeviceIDs.length>1;
  const availableP25Receivers=state.devices.filter(item=>item.connected&&item.available);
  const receiverPlanLabel=activeP25DeviceIDs.length ? `${activeP25DeviceIDs.length} assigned receiver${activeP25DeviceIDs.length===1?'':'s'}` : multiReceiverMode ? `${state.p25ReceiverIDs.length} selected receiver${state.p25ReceiverIDs.length===1?'':'s'}` : state.p25DeviceID ? '1 selected receiver' : profile?.deviceAssignments?.length ? `${profile.deviceAssignments.length} profile receiver${profile.deviceAssignments.length===1?'':'s'}` : 'No receiver assignments';
  const multiReceiverChoices=multiReceiverMode&&!p25Running ? `<fieldset class="p25-receiver-plan"><legend>Receiver plan <small>${escapeHTML(receiverPlanLabel)}</small></legend><div>${availableP25Receivers.map(item=>`<label class="check-line"><input class="p25-receiver-plan-choice" type="checkbox" value="${escapeHTML(item.id)}" ${state.p25ReceiverIDs.includes(item.id)?'checked':''}>${escapeHTML(receiverLabel(item))}</label>`).join('')}</div><label class="p25-control-preference">Preferred control receiver<select id="p25-control-receiver"><option value="">Automatic</option>${availableP25Receivers.filter(item=>state.p25ReceiverIDs.includes(item.id)).map(item=>`<option value="${escapeHTML(item.id)}" ${state.p25ControlDeviceID===item.id?'selected':''}>${escapeHTML(receiverLabel(item))}</option>`).join('')}</select></label><small>OP25 assigns control and voice roles to selected receivers. Receiver count does not guarantee simultaneous call capacity.</small></fieldset>` : '';
  const talkgroups = state.mixer.filter(item => item.talkgroupID && (!state.p25ActiveOnly||item.active) && (!state.p25Search||[item.talkgroupID,item.channel?.name].join(' ').toLowerCase().includes(state.p25Search.toLowerCase()))).sort((left, right) => {
    if (!!left.active !== !!right.active) return left.active ? -1 : 1;
    const leftTime = left.lastHeardAt ? new Date(left.lastHeardAt).getTime() : 0;
    const rightTime = right.lastHeardAt ? new Date(right.lastHeardAt).getTime() : 0;
    if (state.p25Order === 'heard') return (right.eventCount || 0) - (left.eventCount || 0) || rightTime - leftTime || (left.talkgroupID || 0) - (right.talkgroupID || 0);
    return rightTime - leftTime || (right.eventCount || 0) - (left.eventCount || 0) || (left.talkgroupID || 0) - (right.talkgroupID || 0);
  });
  const active = talkgroups.filter(item => item.active).length;
  const connected = state.devices.filter(item=>item.connected);
  const calibrated = connected.filter(item=>item.calibration).length;
  const voiceSetup=setupComponent('p25-voice')?.state==='ready'?'':setupActions('p25-voice');
  const audioAction=`<button id="p25-audio-monitor" class="secondary" title="Listen to or mute live audio in this browser; recording continues independently">${liveAudio.controller?'Mute this browser':'Listen in this browser'}</button>`;
  const archiveSettings=state.p25ArchiveDrafts[profile?.id]||profile?.settings||{};
  const archiveControls=`<fieldset class="p25-archive"><legend>Recording preferences</legend><label class="check-line"><input id="p25-archive-calls" type="checkbox" ${archiveSettings.p25ArchiveCalls?'checked':''}>Save unencrypted calls</label><label class="check-line"><input id="p25-transcribe-calls" type="checkbox" ${archiveSettings.transcribeVoice?'checked':''}>Transcribe saved calls</label><small>Encrypted calls are never archived. Audio and transcription stay on this box; transcription processes one call at a time.</small></fieldset>`;
  const tabs=[['operate','Operate'],['setup','Setup'],['diagnostics','Diagnostics'],['recordings','Recordings']];
  const systems=(profile?.p25Systems||[]).filter(system=>system.enabled);
  const activeCalls=(status.receivers||[]).filter(receiver=>receiver.state==='following'||receiver.state==='encrypted');
  const currentControl=(status.receivers||[]).find(receiver=>receiver.state==='control_locked');
  const reception=currentControl?'Control decoded':p25Running?(status.reception==='unknown'?'Reception unconfirmed':'Searching for control'):status.state==='error'?'Decoder stopped with an error':'Stopped';
  const panel=(id,body)=>`<section id="p25-panel-${id}" class="p25-workspace-panel" aria-labelledby="p25-tab-${id}" ${state.p25WorkspaceTab===id?'':'hidden'}>${body}</section>`;
  const operating=`<div class="p25-current-system"><strong>${escapeHTML(systems.map(system=>system.name).join(' · ')||'No enabled system')}</strong><button data-p25-tab="recordings" aria-controls="p25-panel-recordings">Review recordings</button></div><div class="p25-operating-summary"><div><span>Control reception</span><strong>${reception}</strong><small>${currentControl?formatFrequency(currentControl.frequencyHz):'A configured frequency is not proof of reception.'}</small></div><div><span>Receiver plan</span><strong>${escapeHTML(receiverPlanLabel)}</strong><small>Roles are assigned by the decoder.</small></div><div><span>Active call assignments</span><strong>${activeCalls.length}</strong><small>${activeCalls.length?activeCalls.map(call=>`TG ${call.talkgroupID||'unknown'}${call.state==='encrypted'?' · Encrypted':''}`).join(' · '):'Waiting for decoded calls'}</small></div><div><span>Archive</span><strong>${archiveSettings.p25ArchiveCalls?'Save unencrypted calls':'Recording off'}</strong><small>${archiveSettings.transcribeVoice&&archiveSettings.p25ArchiveCalls?'Transcription requested':'Transcription off'}</small></div></div><p class="p25-session-note" role="status">${escapeHTML(status.note||'Choose a system and receiver plan, then start P25.')}${status.capacity?'<br>'+escapeHTML(`${status.capacity.receiverChannels} decoder outputs · ${status.capacity.controlCoverageChannels} needed for control coverage · up to ${status.capacity.voiceOutputsWithControl} voice outputs while preserving control. ${status.capacity.note}`):''}</p>

    <div class="panel-head"><div><h2>Talkgroups</h2><span>${active ? `${active} active · ` : ''}${status.taggedTalkgroupAudio?'Tagged talkgroup audio · listening controls do not stop recording':'Talkgroup activity · mixed audio routing remains under validation'}</span></div><div class="p25-mixer-tools"><input id="p25-search" class="p25-search" type="search" aria-label="Search talkgroups" placeholder="Talkgroup or name" value="${escapeHTML(state.p25Search)}"><label class="check-line"><input id="p25-active-only" type="checkbox" ${state.p25ActiveOnly?'checked':''}>Active only</label><label>Order<select id="p25-order" title="Order calls by latest activity or total received"><option value="recent" ${state.p25Order === 'recent' ? 'selected' : ''}>Most recent</option><option value="heard" ${state.p25Order === 'heard' ? 'selected' : ''}>Most received</option></select></label><button class="decoder-mute-all icon-button" title="Mute or unmute every P25 talkgroup">M</button></div></div>
    <div class="mixer-list p25-mixer">${talkgroups.length ? mixerRows(talkgroups) : '<div class="empty-state compact">No talkgroups yet. Start P25 and wait for decoded control or call activity.</div>'}</div>`;
  const setup=`<div class="p25-setup-grid"><label>Receiver plan<select id="p25-receiver-choice" ${p25Running?'disabled':''}><option value="">Profile assignments</option><option value="__multi__" ${multiReceiverMode?'selected':''}>Choose multiple receivers</option>${availableP25Receivers.map(item=>`<option value="${escapeHTML(item.id)}" ${!multiReceiverMode&&displayedP25DeviceID===item.id?'selected':''}>One receiver · ${escapeHTML(receiverLabel(item))}</option>`).join('')}</select><small>${escapeHTML(receiverPlanLabel)}</small></label><div class="p25-radio-summary">Each receiver has its own tuning settings below. HackRF stays at 8 MS/s or higher.</div></div>${multiReceiverChoices}${renderP25ReceiverSetup(profile,status)}<fieldset class="p25-editable-settings" ${p25Running?'disabled':''}>${archiveControls}</fieldset><div class="p25-site-list"><h3>Saved receiver assignments</h3><div class="p25-assignment-summary">${(profile?.deviceAssignments||[]).map(item=>`<p><strong>${escapeHTML(receiverLabel(state.devices.find(device=>device.id===item.deviceID)||{name:item.deviceID||'Automatic receiver'}))}</strong> · ${escapeHTML(p25RoleLabel(item.role))} · ${escapeHTML(systems.find(system=>[system.id,system.name].includes(item.target))?.name||item.target||'Automatic system')}</p>`).join('')||'<p>No receivers assigned. Choose a receiver plan above.</p>'}</div><h3>System and control candidates</h3>${systems.map(system=>`<article><strong>${escapeHTML(system.name)}</strong><p>${(system.controlChannelsHz||[]).map(formatFrequency).join(' · ')||'No control candidates configured'}</p><small>Source: saved profile. Candidates are not confirmed live control channels.</small></article>`).join('')||'<p>No enabled P25 system in this profile.</p>'}<button id="p25-edit-system" ${profile&&!p25Running?'':'disabled'}>${profile?.builtIn?'Copy and edit system':'Edit system and talkgroups'}</button><p>${p25Running?'Stop P25 before changing its system, receivers or recording preferences.':'Changes apply when you start P25. Auto capture rate uses each receiver’s supported rate.'}</p></div>${voiceSetup}`;
  const diagnostics=`<div class="p25-metrics"><div><span>Engine</span><strong>${escapeHTML(status.engine || 'Bundled')}</strong></div><div><span>Reception</span><strong>${escapeHTML(status.reception || status.state || 'setup')}</strong></div><div><span>Control channel</span><strong>${status.controlChannelHz ? formatFrequency(status.controlChannelHz) : 'Searching'}</strong>${status.controlChannelHz ? `<small>${status.controlSource === 'decoded' || status.controlSource === 'OP25 decoded control messages' ? 'Decoded current' : 'Configured primary'}</small>` : ''}</div><div><span>Decoder PCM</span><strong>${escapeHTML(p25Audio)}</strong><small>${status.audioFrames||0} frame${status.audioFrames===1?'':'s'} from OP25</small></div><div><span>Audio identity</span><strong>${escapeHTML(status.audioIdentity||'Not reported by this decoder')}</strong><small>${status.nativeAudioPackets||0} tagged packets · ${status.suppressedAudioPackets||0} unsafe or incompatible packets suppressed</small></div><div><span>Capture width</span><strong>${status.captureRateHz ? `${status.captureRateHz/1e6} MS/s` : status.receivers?.length ? 'Per receiver' : 'Auto'}</strong></div><div><span>Front end</span><strong>${escapeHTML(status.receivers?.length>1 ? 'See receiver status' : status.frontendState || 'Starting…')}</strong></div><div><span>Talkgroups</span><strong>${talkgroups.length}</strong></div><div><span>Calibration</span><strong>${calibrated}/${connected.length}</strong></div></div><p class="hardware-detail">${escapeHTML(status.note || '')} · Saved calibration supplies defaults; explicit receiver settings can override them. Configuration is not hardware readback.</p>${voiceSetup}${renderP25Diagnostics(status)}${renderP25ReceiverStatus(status)}`;
  return `<article class="panel p25-overview"><header class="p25-operation-header"><div><h2>P25 field console</h2><span>${p25Running?'Session running':'Session stopped'} · ${escapeHTML(reception)}</span></div><div class="p25-session-actions"><button id="p25-workspace-start" class="primary" ${profile&&!p25Running?'':'disabled'}>${p25Running?'P25 running':'Start P25'}</button><button id="p25-workspace-stop" ${p25Running?'':'disabled'}>Stop P25</button>${audioAction}</div></header><div class="p25-primary-settings"><label>System profile<select id="p25-profile-choice" ${p25Running?'disabled':''}>${state.profiles.filter(item=>(item.p25Systems||[]).length).map(item=>`<option value="${escapeHTML(item.id)}" ${profile?.id===item.id?'selected':''}>${escapeHTML(item.name)}</option>`).join('')}</select></label><label class="check-line p25-silent-choice"><input id="p25-silent-mode" type="checkbox" ${archiveSettings.p25SilentMode?'checked':''} ${p25Running?'disabled':''}><span>Start with audio muted<small>Recording works with live audio muted.</small></span></label></div><nav class="p25-workspace-tabs" aria-label="P25 workspace">${tabs.map(([id,label])=>`<button id="p25-tab-${id}" data-p25-tab="${id}" aria-controls="p25-panel-${id}" aria-pressed="${state.p25WorkspaceTab===id}">${label}</button>`).join('')}</nav>${panel('operate',operating)}${panel('setup',setup)}${panel('diagnostics',diagnostics)}${panel('recordings',renderP25RecentRecordings())}</article>`;

}

function renderP25RecentRecordings() {
  return `<div class="p25-recordings-head"><div><h3>Saved P25 calls</h3><p>Search saved calls across the journal by system, talkgroup, transcript or date (YYYY-MM-DD).</p></div><label>Find a recording<input id="p25-recording-search" type="search" value="${escapeHTML(state.p25RecordingSearch)}" placeholder="System, TG, date or text"></label><button id="p25-recordings-refresh" ${state.p25RecordingsBusy?'disabled':''}>Refresh recent</button></div><p id="p25-recordings-status" class="hardware-detail" role="status">${escapeHTML(p25RecordingsStatus())}</p><div id="p25-recordings-results">${renderP25RecordingCards()}</div><button id="p25-recordings-older" ${state.p25RecordingsNext&&!state.p25RecordingsBusy?'':'disabled'}>Load older calls</button><button id="p25-open-history">Open full activity history</button>`;
}

function p25RecordingsStatus() {
  if(state.p25RecordingsError)return state.p25RecordingsError;
  if(state.p25RecordingsBusy)return 'Loading saved calls…';
  if(!state.p25RecordingsUpdated)return 'Open Recordings to load saved calls.';
  return `${state.p25Recordings.length} calls shown · Updated ${new Date(state.p25RecordingsUpdated).toLocaleTimeString()}${state.p25RecordingsExpanded?' · Older history open; use Refresh recent for new calls.':' · Refreshes every 5 seconds while this view is open.'}`;
}

function renderP25RecordingCards() {
  return `<div class="p25-recordings-list">${state.p25Recordings.map(event=>`<article><div><strong>${escapeHTML(event.label||`Talkgroup ${event.talkgroupID||'unknown'}`)}</strong><span>${escapeHTML(event.systemName||'System not recorded')} · TG ${event.talkgroupID||'unknown'}${event.p25TDMASlot!=null?` · Slot ${Number(event.p25TDMASlot)+1}`:''}</span><small>${escapeHTML(new Date(event.startedAt).toLocaleString())} · ${(event.recordedDurationSeconds??event.durationSeconds)>0?`${Number(event.recordedDurationSeconds??event.durationSeconds).toFixed(1)} s`:'Duration unknown'} · ${escapeHTML(receiverLabel(state.devices.find(device=>device.id===event.deviceID)||{name:event.deviceID||'Receiver unknown'}))}</small>${event.p25NativeCallID?'<p class="hardware-detail">Call identity carried by decoder audio packets.</p>':''}${event.recovered?'<p class="hardware-detail">Recovered interrupted recording · the last part of the audio may be missing.</p>':event.p25AudioIncomplete?'<p class="hardware-detail">Partial recording · an audio queue gap was detected.</p>':''}<p>${escapeHTML(event.transcript||({pending:'Transcription queued',running:'Transcribing',complete:'Transcription complete',no_speech:'No speech detected',failed:'Transcription failed'}[event.transcriptionState]||'Transcription not queued'))}</p>${event.transcriptionError?`<p>${escapeHTML(event.transcriptionError)}</p>`:''}${(event.transcriptionState==='failed'||(!event.transcriptionState&&!event.transcript))&&event.audioAvailable?`<button data-p25-transcription-retry="${escapeHTML(event.id)}">${event.transcriptionState==='failed'?'Retry transcription':'Queue transcription'}</button>`:''}${event.audioAvailable===false||!event.audioPath?'<p>Audio unavailable · call details preserved.</p>':''}</div><button ${event.audioAvailable===false||!event.audioPath?'disabled':''} class="play-event" data-event-id="${escapeHTML(event.id)}" aria-pressed="${recordingPlayer.dataset.eventId===event.id&&!recordingPlayer.paused}">${recordingPlayer.dataset.eventId===event.id&&!recordingPlayer.paused?'Pause':'Play recording'}</button></article>`).join('')||`<div class="empty-state compact">${state.p25RecordingsBusy?'Loading saved calls…':state.p25RecordingSearch?'No recordings match this search.':'No saved P25 calls yet. Enable saving in Setup, then wait for an unencrypted decoded call.'}</div>`}</div>`;
}

let p25RecordingsRequest=0;
async function refreshP25Recordings(older=false) {
  if(older&&(!state.p25RecordingsNext||state.p25RecordingsBusy))return;
  const request=++p25RecordingsRequest, query=state.p25RecordingSearch, before=older?state.p25RecordingsNext:'';
  state.p25RecordingsBusy=true;state.p25RecordingsError='';updateP25RecordingsView();
  try {
    const page=await api(`/api/p25/recordings?limit=50&q=${encodeURIComponent(query)}${before?`&before=${encodeURIComponent(before)}`:''}`);
    if(request!==p25RecordingsRequest)return;
    const calls=older?[...state.p25Recordings,...page.calls]:page.calls;
    state.p25Recordings=[...new Map(calls.map(call=>[call.id,call])).values()];state.p25RecordingsError=page.queueError?`Transcription queue: ${page.queueError}`:'';state.p25RecordingsNext=state.p25Recordings.length>=500?'':page.nextBefore||'';state.p25RecordingsExpanded=older;state.p25RecordingsUpdated=Date.now();
  }catch(error){if(request===p25RecordingsRequest)state.p25RecordingsError=`Could not load calls: ${error.message}. Use Refresh recent to retry.`;}
  finally{if(request===p25RecordingsRequest){state.p25RecordingsBusy=false;updateP25RecordingsView();}}
}

function updateP25RecordingsView() {
  const results=$('#p25-recordings-results');if(!results)return;
  const focused=results.contains(document.activeElement)?document.activeElement.dataset.eventId:null;
  results.innerHTML=renderP25RecordingCards();
  if(focused)[...results.querySelectorAll('[data-event-id]')].find(button=>button.dataset.eventId===focused)?.focus({preventScroll:true});
  $('#p25-recordings-status').textContent=p25RecordingsStatus();
  $('#p25-recordings-refresh').disabled=state.p25RecordingsBusy;$('#p25-recordings-older').disabled=state.p25RecordingsBusy||!state.p25RecordingsNext;
}

function p25RoleLabel(role) {return role==='control'?'Preferred control':/^voice(?:-\d+)?$/.test(role)?'Voice / shared scheduler':role==='automatic'?'Automatic':role||'Automatic';}

function renderP25ReceiverSetup(profile,status) {
  const ids=status.state==='running'?(status.receiverDeviceIDs||[]):state.p25DeviceID==='__multi__'?state.p25ReceiverIDs:state.p25DeviceID?[state.p25DeviceID]:(status.receiverDeviceIDs?.length?status.receiverDeviceIDs:(profile?.deviceAssignments||[]).map(item=>item.deviceID));
  const receivers=state.devices.filter(device=>ids.includes(device.id));
  const device=receivers.find(device=>device.id===state.p25TuningDeviceID)||receivers[0];
  if(!device)return '<p class="p25-session-note">Choose receivers to see their tuning controls.</p>';
  const key=`${profile?.id}:${device.id}`,settings=state.p25TuningDrafts[key]||profile?.settings?.p25Receivers?.[device.id]||{},hackrf=device.kind==='HackRF',running=status.state==='running';
  const current=status.receivers?.find(receiver=>receiver.deviceID===device.id);
  return `<section class="p25-receiver-setup"><h3>Per-receiver tuning · OP25</h3><label>Receiver to configure<select id="p25-tuning-receiver">${receivers.map(item=>`<option value="${escapeHTML(item.id)}" ${device.id===item.id?'selected':''}>${escapeHTML(receiverLabel(item))}</option>`).join('')}</select></label><fieldset id="p25-receiver-tuning" data-device-id="${escapeHTML(device.id)}" ${running?'disabled':''}><div class="p25-tuning-grid"><label>Capture rate<select data-p25-setting="sampleRateHz">${p25RateOptions(settings.sampleRateHz||0,device.id).replace('Auto · match receiver','Use profile default')}</select></label>${hackrf?`<label>LNA gain (dB)<input data-p25-setting="lnaGainDB" type="number" min="0" max="40" step="8" placeholder="Use profile default" value="${settings.lnaGainDB??''}"></label><label>VGA gain (dB)<input data-p25-setting="vgaGainDB" type="number" min="0" max="62" step="2" placeholder="Use profile default" value="${settings.vgaGainDB??''}"></label><label>RF amplifier<select data-p25-setting="ampEnabled"><option value="">Use profile default</option><option value="off" ${settings.ampEnabled===false?'selected':''}>Off</option><option value="on" ${settings.ampEnabled===true?'selected':''}>On</option></select></label>`:`<label>${device.kind==='PlutoSDR'?'PGA':'LNA'} gain (dB)<input data-p25-setting="gainDB" type="number" min="0" max="${device.kind==='PlutoSDR'?73:49}" step="1" placeholder="Use profile default" value="${settings.gainDB??''}"></label>`}<label>Frequency correction (ppm)<input data-p25-setting="ppmCorrection" type="number" min="-200" max="200" step="1" placeholder="Saved calibration" value="${settings.ppmCorrection??''}"></label></div><div class="p25-tuning-actions"><button id="p25-tuning-save">Save receiver settings</button><button id="p25-tuning-reset">Use profile defaults</button></div></fieldset><p id="p25-tuning-note">${running?'Stop P25 to change tuning.':state.p25TuningDrafts[key]?'Unsaved receiver settings. Save before starting.':'Saved settings apply at the next start; other receivers keep their settings.'} ${hackrf?'HackRF minimum: 8 MS/s.':''}</p>${current?`<p>Current decoder configuration: ${(current.configuredRateHz/1e6).toFixed(3)} MS/s · ${escapeHTML(current.configuredGains)} · ${current.configuredPPM} ppm. Hardware readback is not available.</p>`:''}</section>`;
}

function collectP25ReceiverSettings() {
  const settings={};for(const input of $$('#p25-receiver-tuning [data-p25-setting]')){
    if(!input.checkValidity()){input.reportValidity();throw new Error('Check receiver tuning values');}
    const key=input.dataset.p25Setting;if(input.value==='')continue;
    settings[key]=key==='ampEnabled'?input.value==='on':Number(input.value);
  }return settings;
}

async function saveP25ReceiverSettings(reset=false) {
  if(state.p25Status?.state==='running')return toast('Stop P25 before changing receiver tuning',true);
  const profile=state.profiles.find(item=>item.id===$('#p25-profile-choice')?.value),deviceID=$('#p25-receiver-tuning')?.dataset.deviceId;if(!profile||!deviceID)return;
  try {
    const settings=reset?{}:collectP25ReceiverSettings();
    let updated=profile.builtIn?await api('/api/profiles/duplicate?id='+encodeURIComponent(profile.id),{method:'POST'}):structuredClone(profile);
    updated.settings||={};updated.settings.p25Receivers||={};
    if(reset)delete updated.settings.p25Receivers[deviceID];else updated.settings.p25Receivers[deviceID]=settings;
    updated=await api('/api/profiles',{method:'POST',body:JSON.stringify(updated)});
    delete state.p25TuningDrafts[`${profile.id}:${deviceID}`];state.p25ProfileID=updated.id;state.selectedProfileID=updated.id;if(state.p25ArchiveDrafts[profile.id])state.p25ArchiveDrafts[updated.id]=state.p25ArchiveDrafts[profile.id];document.activeElement?.blur();await refreshAll();toast(reset?'Receiver uses profile defaults':'Receiver tuning saved');
  }catch(error){toast(error.message,true);}
}

for(const eventName of ['play','pause','ended'])recordingPlayer.addEventListener(eventName,()=>{
  $$('.p25-recordings-list .play-event').forEach(button=>{
    const playing=recordingPlayer.dataset.eventId===button.dataset.eventId&&!recordingPlayer.paused;
    button.textContent=playing?'Pause':'Play recording';
    button.setAttribute('aria-pressed',String(playing));
  });
});

function renderP25Diagnostics(status) {
  const running=status.state==='running',receivers=status.receivers||[];
  let steps=[];
  if(status.state==='error')steps=['The decoder exited. Read the error above, check the selected receiver is connected, then start P25 again.'];
  else if(!running)steps=['In Setup, choose the site and receivers. Save any tuning changes, then start P25.'];
  else if(status.telemetryState!=='available')steps=['Decoder status is incomplete. This does not establish RF failure. If it persists, stop and start P25; check receiver connections on Hardware.'];
  else if(!receivers.some(receiver=>receiver.state==='control_locked'))steps=['No recent control decode is confirmed. Check the selected site/control candidates, antenna connection and frequency correction. Stop before changing tuning.','An idle receiver is waiting for the scheduler. The preferred control receiver is a startup preference; OP25 can move that role.'];
  else steps=['Control messages are arriving. A voice assignment still needs decoded PCM before audio reception is established. Encrypted calls are skipped.'];
  const systemCount=new Set(receivers.map(receiver=>receiver.system).filter(Boolean)).size;
  const capacity=running&&status.engine==='OP25'&&receivers.length&&systemCount?`<h3>Configured call capacity</h3><p>${receivers.length} decoder paths · ${systemCount} needed for control coverage · up to ${Math.max(0,receivers.length-systemCount)} remaining voice paths.</p><p>Each configured path follows one control channel or voice assignment. Wider RF capture does not add decoder paths. This is the configured budget, not measured simultaneous-call performance; signal loss and Pi load can reduce it.</p>`:'';
  const number=value=>value==null?'Not reported':Number(value).toLocaleString();
  return `<section class="p25-diagnostics-summary">${capacity}<h3>Reception and recovery</h3><p>Telemetry: ${escapeHTML(status.telemetryState||'Not running')} · Last check: ${status.observedAt?escapeHTML(timeAgo(status.observedAt)):'Not available'} · Last PCM: ${status.audioLastFrameAt?escapeHTML(timeAgo(status.audioLastFrameAt)):'None this session'}</p><ul>${steps.map(step=>`<li>${escapeHTML(step)}</li>`).join('')}</ul><button data-p25-tab="setup" aria-controls="p25-panel-setup">Open receiver setup</button>${(status.systems||[]).map(system=>`<article><h4>${escapeHTML(system.system)}</h4><dl><div><dt>Last system control decode</dt><dd>${system.lastControlAt?escapeHTML(timeAgo(system.lastControlAt)):'None reported this session'}</dd></div><div><dt>Control messages</dt><dd>${number(system.controlMessages)}</dd></div><div><dt>Voice frequency updates</dt><dd>${number(system.voiceUpdates)}</dd></div></dl></article>`).join('')}<p>System totals come from OP25 and can include several receivers. Voice updates are not unique calls or an audio count. Per-radio signal strength, packet-error counts and grant totals are not reported by this adapter.</p></section>`;
}

function renderP25ReceiverStatus(status) {
  if (!status.receivers?.length) return '';
  const labels={control_locked:'Control decoded',searching:'Searching for control',idle:'Waiting for assignment',following:'Following a call',encrypted:'Encrypted call',telemetry_unavailable:'Status unavailable',unconfirmed:'Role unconfirmed',starting:'Starting'};
  return `<section class="p25-session-receivers" aria-label="Receiver status"><h3>Receiver status</h3><div class="p25-session-grid">${status.receivers.map(receiver=>`<article><h4>${escapeHTML(receiver.name||receiver.kind)}</h4><strong>${escapeHTML(labels[receiver.state]||receiver.state)}</strong><p>${escapeHTML(receiver.note||'')}</p><dl><div><dt>Tuned frequency</dt><dd>${receiver.frequencyHz?formatFrequency(receiver.frequencyHz):'Unknown'}</dd></div><div><dt>Configured rate</dt><dd>${Number(receiver.configuredRateHz)/1e6} MS/s</dd></div><div><dt>Configured gain</dt><dd>${escapeHTML(receiver.configuredGains||'Unknown')}</dd></div><div><dt>Current control decode</dt><dd>${receiver.lastControlAt?timeAgo(receiver.lastControlAt):'No current receiver attribution'}</dd></div><div><dt>Demodulator offset</dt><dd>${receiver.frequencyErrorHz!=null?`${Number(receiver.frequencyErrorHz).toFixed(0)} Hz`:'Not reported'}</dd></div><div><dt>Transport</dt><dd>${escapeHTML(receiver.transport||'Local device driver')}</dd></div><div><dt>Usable capture width</dt><dd>${receiver.usableBandwidthHz?`${(receiver.usableBandwidthHz/1e6).toFixed(3)} MHz`:'Not reported'}</dd></div><div><dt>System/site</dt><dd>${escapeHTML(receiver.system||'Unknown')}</dd></div><div><dt>Correction</dt><dd>${Number(receiver.configuredPPM)||0} ppm</dd></div>${receiver.talkgroupID?`<div><dt>Talkgroup</dt><dd>${Number(receiver.talkgroupID)}${receiver.tdmaSlot!=null?` · Slot ${Number(receiver.tdmaSlot)+1}`:''}</dd></div>`:''}</dl></article>`).join('')}</div><p class="hardware-detail">Rates and gains are the configuration sent to the decoder. Receiving a control channel or call requires separate decoded evidence.</p></section>`;
}

function p25RateOptions(configuredRate, deviceID=state.p25DeviceID) {
  const option = (rate, label) => `<option value="${rate}" ${configuredRate===rate?'selected':''}>${label}</option>`;
  const selected=state.devices.find(d=>d.id===deviceID);
	if(selected?.kind==='PlutoSDR')return option(0,'Auto · match receiver')+[1000000,2000000,2400000,5000000,10000000].filter(rate=>!selected.sampleRateLimit||rate<=selected.sampleRateLimit).map(rate=>option(rate,`${rate/1e6} MS/s`)).join('');
  const rtlRates = [[1024000,'1.024'],[1200000,'1.2'],[1440000,'1.44'],[1600000,'1.6'],[1800000,'1.8'],[1920000,'1.92'],[2048000,'2.048'],[2304000,'2.304'],[2400000,'2.4'],[2560000,'2.56'],[2880000,'2.88']];
  const hackRFRates = [[8000000,'8'],[10000000,'10'],[20000000,'20']];
  return option(0, 'Auto · match receiver') + (selected?.kind==='HackRF'?'':`<optgroup label="RTL-SDR">${rtlRates.filter(([rate])=>!selected?.sampleRateLimit||rate<=selected.sampleRateLimit).map(([rate,label])=>option(rate, `${label} MS/s`)).join('')}</optgroup>`) + (selected?.kind==='RTL-SDR'?'':`<optgroup label="HackRF">${hackRFRates.filter(([rate])=>!selected?.sampleRateLimit||rate<=selected.sampleRateLimit).map(([rate,label])=>option(rate, `${label} MS/s`)).join('')}</optgroup>`);
}

async function startP25Workspace() {
  const button=$('#p25-workspace-start');button.disabled=true;button.textContent='Starting…';
  try {
    const id=$('#p25-profile-choice').value;
    let profile=state.profiles.find(item=>item.id===id);
    if(!profile)throw new Error('Select a P25 system profile');
    if(Object.keys(state.p25TuningDrafts).some(key=>key.startsWith(profile.id+':')))throw new Error('Save or reset receiver tuning in Setup before starting');
    const selectedDeviceIDs=state.p25DeviceID==='__multi__' ? [...state.p25ReceiverIDs] : state.p25DeviceID ? [state.p25DeviceID] : [];
    const preferredControlID=$('#p25-control-receiver')?.value||'';
    if(preferredControlID && selectedDeviceIDs.includes(preferredControlID)) selectedDeviceIDs.sort((a,b)=>(a===preferredControlID?-1:0)-(b===preferredControlID?-1:0));
    const archiveCalls=$('#p25-archive-calls')?.checked!==false, transcribeCalls=!!$('#p25-transcribe-calls')?.checked, silentMode=!!$('#p25-silent-mode')?.checked;
    if(state.p25DeviceID==='__multi__' && selectedDeviceIDs.length===0)throw new Error('Select at least one receiver for the multi-receiver plan');
    if(selectedDeviceIDs.length || profile?.settings?.p25ArchiveCalls!==archiveCalls || profile?.settings?.transcribeVoice!==(archiveCalls&&transcribeCalls) || profile?.settings?.p25SilentMode!==silentMode) {
      profile=profile.builtIn?await api('/api/profiles/duplicate?id='+encodeURIComponent(id),{method:'POST'}):structuredClone(profile);
      const systems=(profile.p25Systems||[]).filter(system=>system.enabled);
      profile.settings||={}; profile.settings.p25ArchiveCalls=archiveCalls; profile.settings.transcribeVoice=archiveCalls&&transcribeCalls; profile.settings.p25SilentMode=silentMode;
      if(selectedDeviceIDs.length) profile.deviceAssignments=selectedDeviceIDs.map((deviceID,index)=>({id:crypto.randomUUID(),deviceID,role:index===0?'control':'voice',target:systems[index%systems.length]?.id||null}));
      profile=await api('/api/profiles',{method:'POST',body:JSON.stringify(profile)});
    }
    if(silentMode) stopLiveAudio(); else await startLiveAudio();
    await api('/api/control/start',{method:'POST',body:JSON.stringify({profileID:profile.id})});
    delete state.p25ArchiveDrafts[id];delete state.p25ArchiveDrafts[profile.id];
    state.selectedProfileID=state.p25ProfileID=profile.id;button.blur();await refreshAll();toast('P25 started');
  } catch(error) {toast(error.message,true);button.disabled=false;button.textContent='Start P25';}
}
document.addEventListener('click',async event=>{
  const workspaceTab=event.target.closest('[data-p25-tab]');
  if(workspaceTab){
    state.p25WorkspaceTab=workspaceTab.dataset.p25Tab;
    $$('.p25-workspace-panel').forEach(panel=>panel.hidden=panel.id!==`p25-panel-${state.p25WorkspaceTab}`);
    $$('.p25-workspace-tabs [data-p25-tab]').forEach(button=>button.setAttribute('aria-pressed',String(button.dataset.p25Tab===state.p25WorkspaceTab)));
    if(state.p25WorkspaceTab==='recordings')void refreshP25Recordings();
    return;
  }
  if(event.target.closest('#p25-tuning-save'))return saveP25ReceiverSettings();
  if(event.target.closest('#p25-tuning-reset'))return saveP25ReceiverSettings(true);
  const retry=event.target.closest('[data-p25-transcription-retry]');
  if(retry){retry.disabled=true;try{await api('/api/p25/transcription/retry?id='+encodeURIComponent(retry.dataset.p25TranscriptionRetry),{method:'POST'});await refreshP25Recordings();}catch(error){toast(error.message,true);retry.disabled=false;}return;}
  if(event.target.closest('#p25-recordings-refresh'))return refreshP25Recordings();
  if(event.target.closest('#p25-recordings-older'))return refreshP25Recordings(true);
  if(event.target.closest('#p25-edit-system')) {
    const profile=state.profiles.find(item=>item.id===$('#p25-profile-choice')?.value);
    if(profile)try { openProfileEditor(profile.builtIn?await api('/api/profiles/duplicate?id='+encodeURIComponent(profile.id),{method:'POST'}):profile); }catch(error){toast(error.message,true);}
    return;
  }
  if(event.target.closest('#p25-open-history')) {
    state.activityTab='events';
    $$('[data-activity-tab]').forEach(button=>button.classList.toggle('active',button.dataset.activityTab==='events'));
    $('#activity-signals').classList.add('hidden');$('#activity-events').classList.remove('hidden');setView('activity');return;
  }
  if(event.target.closest('#p25-audio-monitor')){
    try { if(liveAudio.controller)stopLiveAudio();else await startLiveAudio(); event.target.blur();renderDecoders();toast(liveAudio.controller?'Listening in this browser':'This browser is muted'); }
    catch(error) { toast(error.message,true); }
    return;
  }
  if(event.target.closest('#p25-workspace-start'))return startP25Workspace();
  if(event.target.closest('#p25-workspace-stop')){try{await api('/api/control/stop',{method:'POST'});event.target.blur();await refreshAll();toast('P25 stopped');}catch(error){toast(error.message,true);}}
});
document.addEventListener('change',event=>{
  const target=event.target;
  if(['p25-silent-mode','p25-archive-calls','p25-transcribe-calls'].includes(target.id)) {
    const profileID=$('#p25-profile-choice')?.value;
    if(profileID)state.p25ArchiveDrafts[profileID]={p25SilentMode:!!$('#p25-silent-mode')?.checked,p25ArchiveCalls:!!$('#p25-archive-calls')?.checked,transcribeVoice:!!$('#p25-transcribe-calls')?.checked};
    return;
  }
  if(target.matches('[data-p25-setting]')){
    const profileID=$('#p25-profile-choice')?.value,deviceID=$('#p25-receiver-tuning')?.dataset.deviceId;
    try{state.p25TuningDrafts[`${profileID}:${deviceID}`]=collectP25ReceiverSettings();$('#p25-tuning-note').textContent='Unsaved receiver settings. Save before starting.';}catch(error){toast(error.message,true);}
    return;
  }
  if(target.id==='p25-tuning-receiver')state.p25TuningDeviceID=target.value;
  else if(target.id==='p25-profile-choice')state.p25ProfileID=target.value;
  else if(target.id==='p25-receiver-choice')state.p25DeviceID=target.value;
  else if(target.id==='p25-control-receiver')state.p25ControlDeviceID=target.value;
  else if(target.classList.contains('p25-receiver-plan-choice')){state.p25ReceiverIDs=$$('.p25-receiver-plan-choice:checked').map(item=>item.value);}
  else if(target.id==='p25-active-only')state.p25ActiveOnly=target.checked;
  else if(target.id==='p25-search')state.p25Search=target.value;
  else if(target.id==='p25-recording-search'){state.p25RecordingSearch=target.value;target.blur();void refreshP25Recordings();return;}
  else return;
  target.blur();renderDecoders();
});

function renderIntegrations() {
  if (!state.integrations) return;
  const names = { dsp:'Live DSP', soapySDR:'SoapySDR', p25:'P25 trunking', transcription:'Transcription', radioReference:'RadioReference', localAI:'Local signal intelligence' };
  $('#integration-grid').innerHTML = Object.entries(names).map(([key, name]) => {
    const item = state.integrations[key] || {};
    const ready = item.state === 'ready' || item.state === 'running';
    const setupIDs = {soapySDR:'soapysdr',p25:'p25',transcription:'transcription',radioReference:'radioreference',localAI:'local-ai'};
    return `<article class="hardware-card"><div class="hardware-title"><i class="${ready ? 'ready' : item.state === 'error' ? '' : 'optional'}"></i><h3>${name}</h3></div>
      <p>${escapeHTML(item.note || 'Not configured.')}</p><footer><span class="integration-state">${escapeHTML(item.state || 'setup')}</span><span>${ready ? 'Ready' : 'Optional'}</span></footer>
      ${ready || !setupIDs[key] ? '' : setupActions(setupIDs[key])}</article>`;
  }).join('');
  renderSetupJob();
}

function setupComponent(id) { return state.setup?.components?.find(component => component.id === id); }

function setupActions(id) {
  const component = setupComponent(id); if (!component || component.state === 'ready') return '';
  const busy = state.setup?.job?.state === 'installing';
  return `<div class="setup-actions">
    ${component.installable ? `<button class="primary install-component" data-component-id="${escapeHTML(id)}" ${busy ? 'disabled' : ''} title="Install ${escapeHTML(component.name)} with the detected package manager">${busy && state.setup.job.componentID === id ? 'Installing…' : 'Install'}</button>` : ''}
    <button class="guide-component" data-component-id="${escapeHTML(id)}" title="Show setup instructions">How to</button>
  </div>`;
}

function renderSetupJob() {
  const root = $('#setup-job'); if (!root) return;
  const job = state.setup?.job;
  root.classList.toggle('hidden', !job);
  if (!job) return;
  root.className = `setup-job ${job.state === 'error' ? 'error' : ''}`;
  root.innerHTML = `<strong>${escapeHTML(setupComponent(job.componentID)?.name || job.componentID)}</strong><span>${escapeHTML(job.message)}</span>`;
}

function openSetupGuide(id) {
  const component = setupComponent(id); if (!component) return;
  $('#setup-dialog-title').textContent = component.name;
  $('#setup-guide').textContent = component.guide;
  const command = $('#setup-command'); command.textContent = component.command || ''; command.classList.toggle('hidden', !component.command);
  const link = $('#setup-link'); link.href = component.guideURL || '#'; link.classList.toggle('hidden', !component.guideURL);
  $('#setup-dialog').showModal();
}

function applyMixerGains() {
  const solo = state.mixer.some(item => item.solo);
	const highestActivePriority=Math.max(0,...state.mixer.filter(item=>item.active&&!item.muted).map(item=>Number(item.channel?.priority)||0));
  for (const item of state.mixer) {
    const gain = liveAudio.gains.get(item.id);
    if (!gain) continue;
		const ducked=highestActivePriority>(Number(item.channel?.priority)||0),target=item.muted||(solo&&!item.solo)?0:item.volume*(ducked?.18:1);
    gain.gain.setTargetAtTime(target, liveAudio.context.currentTime, .015);
		const panner=liveAudio.panners.get(item.id);if(panner)panner.pan.setTargetAtTime(Number(item.pan)||0,liveAudio.context.currentTime,.015);
  }
}

function applyMasterAudio(save = true) {
  masterAudio.volume = Math.max(0, Math.min(1, Number(masterAudio.volume) || 0));
  if (save) localStorage.setItem('gpsdr-master-audio-v1', JSON.stringify(masterAudio));
  const target = masterAudio.muted ? 0 : masterAudio.volume;
  if (liveAudio.masterGain && liveAudio.context) liveAudio.masterGain.gain.setTargetAtTime(target, liveAudio.context.currentTime, .015);
  recordingPlayer.volume = masterAudio.volume;
  recordingPlayer.muted = masterAudio.muted;
  const wrap = $('.master-audio'), button = $('#master-mute'), slider = $('#master-volume'), value = $('#master-volume-value');
  if (wrap) wrap.classList.toggle('muted', masterAudio.muted);
  if (button) { button.textContent = masterAudio.muted ? '🔇' : masterAudio.volume < .45 ? '🔉' : '🔊'; button.setAttribute('aria-pressed', String(masterAudio.muted)); button.title = masterAudio.muted ? 'Unmute all GP-SDR audio' : 'Mute all GP-SDR audio'; }
  if (slider && document.activeElement !== slider) slider.value = masterAudio.volume;
  if (value) value.textContent = `${Math.round(masterAudio.volume * 100)}%`;
}

function audioMixerID(channelID){if(/^p25s:[A-Za-z0-9_-]+:\d+:/.test(channelID))return channelID.split(':').slice(0,3).join(':');return /^p25:\d+:/.test(channelID)?channelID.split(':').slice(0,2).join(':'):channelID;}

function channelGain(channelID) {
 channelID=audioMixerID(channelID);
  let gain = liveAudio.gains.get(channelID);
  if (!gain) {
		gain = liveAudio.context.createGain();
    if(channelID.startsWith('p25:')||channelID.startsWith('p25s:'))gain.gain.value=0;
		if(liveAudio.context.createStereoPanner){const panner=liveAudio.context.createStereoPanner();gain.connect(panner);panner.connect(liveAudio.masterGain);liveAudio.panners.set(channelID,panner);}else gain.connect(liveAudio.masterGain);
    liveAudio.gains.set(channelID, gain); applyMixerGains();
  }
  return gain;
}

function clearScheduledAudio(channelID) {
  const ids = channelID === undefined ? [...liveAudio.sources.keys()] : [channelID];
  for (const id of ids) {
    const sources = liveAudio.sources.get(id);
    liveAudio.sources.delete(id);
    liveAudio.nextTimes.delete(id);
    for (const source of sources || []) {
      source.onended = null;
      try { source.stop(); } catch (_) {}
    source.disconnect();
    }
  }
}

function scheduleAudioFrame(channelID, sampleRate, pcm) {
  if (!liveAudio.context || !pcm.length || sampleRate < 8000) return;
  const buffer = liveAudio.context.createBuffer(1, pcm.length, sampleRate);
  const output = buffer.getChannelData(0);
  for (let index=0; index<pcm.length; index++) output[index] = pcm[index] / 32768;
  const now = liveAudio.context.currentTime, previous = liveAudio.nextTimes.get(channelID) || now;
	// A small lead absorbs LAN/browser jitter. Preserve queued continuity through
	// ordinary bursts, but discard a genuinely stale or runaway backlog.
	const minimumLead=.06, maximumBacklog=.75;
	if (previous > now + maximumBacklog) clearScheduledAudio(channelID);
	const start = previous < now - .08 || previous > now + maximumBacklog ? now + minimumLead : (previous <= now ? now + minimumLead : previous);
  const source = liveAudio.context.createBufferSource(); source.buffer = buffer; source.connect(channelGain(channelID));
  let sources = liveAudio.sources.get(channelID);
  if (!sources) { sources = new Set(); liveAudio.sources.set(channelID, sources); }
  sources.add(source);
  source.onended = () => { sources.delete(source); source.disconnect(); if (!sources.size && liveAudio.sources.get(channelID) === sources) {liveAudio.sources.delete(channelID);if(audioMixerID(channelID)!==channelID)liveAudio.nextTimes.delete(channelID);} };
  source.start(start); liveAudio.nextTimes.set(channelID, start + buffer.duration);
}

async function startLiveAudio() {
  const AudioContextClass = window.AudioContext || window.webkitAudioContext;
  if (!AudioContextClass) return;
  if (!liveAudio.context) {
    liveAudio.context = new AudioContextClass({latencyHint:'interactive'});
    liveAudio.masterGain = liveAudio.context.createGain();
    liveAudio.masterGain.connect(liveAudio.context.destination);
    applyMasterAudio(false);
  }
  await liveAudio.context.resume();
	const audioState=$('#audio-state'); if(audioState) audioState.textContent=liveAudio.context.state==='running'?'Audio ready':'Audio blocked';
  if (liveAudio.controller) return;
  const controller = new AbortController(); liveAudio.controller = controller;
  void pumpLiveAudio(controller);
}

async function pumpLiveAudio(controller) {
  const headers = serverToken ? {'X-GP-SDR-Token':serverToken} : {};
  let failures=0;
  try {
    while(!controller.signal.aborted){
      try{
        const response = await fetch('/api/live-audio', {headers, signal:controller.signal});
        if (!response.ok || !response.body) throw new Error('Live audio stream is unavailable');
        let receivedAudio=false; const audioState=$('#audio-state'); if(audioState)audioState.textContent='Audio connected · waiting for voice';
        const reader = response.body.getReader(); let pending = new Uint8Array(0);
        while (true) {
          const {value,done} = await reader.read(); if (done) throw new Error('Live audio stream ended');
          const joined = new Uint8Array(pending.length + value.length); joined.set(pending); joined.set(value,pending.length); pending=joined;
          while (pending.length >= 10) {
            const header = new DataView(pending.buffer,pending.byteOffset,pending.byteLength);
            const idLength=header.getUint16(0,true), sampleRate=header.getUint32(2,true), count=header.getUint32(6,true);
            const packetLength=10+idLength+count*2; if(count>10000000) throw new Error('Invalid live audio frame'); if(pending.length<packetLength) break;
            const channelID=new TextDecoder().decode(pending.slice(10,10+idLength)); const pcm=new Int16Array(count);
            const samples=new DataView(pending.buffer,pending.byteOffset+10+idLength,count*2);
            for(let index=0;index<count;index++) pcm[index]=samples.getInt16(index*2,true);
            scheduleAudioFrame(channelID,sampleRate,pcm); pending=pending.slice(packetLength);
            if(!receivedAudio){receivedAudio=true;failures=0;if(audioState)audioState.textContent=`Audio receiving · ${sampleRate/1000} kHz`;}
          }
        }
      }catch(error){
        if(error.name==='AbortError'||controller.signal.aborted)break;
        clearScheduledAudio();
        failures++; const audioState=$('#audio-state'); if(audioState)audioState.textContent='Audio reconnecting…';
        if(failures===1)toast('Live audio interrupted; reconnecting…',true);
        await new Promise(resolve=>setTimeout(resolve,Math.min(2000,400*failures)));
      }
    }
  } finally { if (liveAudio.controller === controller) liveAudio.controller = null; }
}

function stopLiveAudio() {
  liveAudio.controller?.abort(); liveAudio.controller=null; clearScheduledAudio(); liveAudio.nextTimes.clear();
}

function drawSpectrumCanvas(canvas) {
  if (!canvas || !canvas.isConnected || canvas.offsetParent === null) return;
  const ratio = window.devicePixelRatio || 1;
  const width = Math.max(600, canvas.clientWidth);
  const height = canvas.clientHeight;
  if (!Number.isFinite(width) || !Number.isFinite(height) || width <= 0 || height <= 0) return;
  if (canvas.width !== width * ratio || canvas.height !== height * ratio) {
    canvas.width = width * ratio; canvas.height = height * ratio;
  }
  const ctx = canvas.getContext('2d'); ctx.setTransform(ratio,0,0,ratio,0,0); ctx.clearRect(0,0,width,height);
  ctx.strokeStyle = '#1b222b'; ctx.lineWidth = 1;
  for (let x = 0; x <= width; x += width / 10) { ctx.beginPath(); ctx.moveTo(x,0); ctx.lineTo(x,height); ctx.stroke(); }
  const gridStepY = height / 5;
  for (let y = 0; y <= height; y += gridStepY) { ctx.beginPath(); ctx.moveTo(0,y); ctx.lineTo(width,y); ctx.stroke(); }
	if(canvas.id==='tuner-spectrum'&&state.spectrum){const center=Number($('#tuner-frequency').value)*1e6,bandwidth=Number($('#tuner-bandwidth').value)*1e3,start=state.spectrum.startFrequencyHz,end=state.spectrum.endFrequencyHz,x1=(center-bandwidth/2-start)/(end-start)*width,x2=(center+bandwidth/2-start)/(end-start)*width;ctx.fillStyle='rgba(73,213,170,.08)';ctx.fillRect(Math.max(0,x1),0,Math.min(width,x2)-Math.max(0,x1),height);ctx.strokeStyle='rgba(73,213,170,.45)';ctx.strokeRect(Math.max(0,x1),.5,Math.min(width,x2)-Math.max(0,x1),height-1);}
	if(canvas.id==='mapper-spectrum'&&state.spectrum){const frequencies=mapperSpectrumJob()?.progress?.currentFrequenciesHz||[],start=state.spectrum.startFrequencyHz,end=state.spectrum.endFrequencyHz;ctx.font='9px -apple-system,system-ui,sans-serif';frequencies.forEach((frequency,index)=>{if(frequency<start||frequency>end)return;const x=(frequency-start)/(end-start)*width;ctx.beginPath();ctx.moveTo(x,0);ctx.lineTo(x,height);ctx.strokeStyle='rgba(248,183,82,.78)';ctx.lineWidth=1;ctx.stroke();ctx.fillStyle='rgba(248,202,120,.95)';ctx.fillText(String(index+1),Math.min(width-14,x+3),12+(index%2)*11);});}
	if(canvas.id!=='mapper-spectrum'&&displayPrefs.markers&&state.spectrum){const seen=new Set(),sourceProfiles=canvas.id==='band-spectrum'?state.profiles.filter(profile=>profile.id===$('#band-profile')?.value):state.profiles,channels=sourceProfiles.flatMap(profile=>profile.channels||[]).filter(channel=>channel.enabled!==false&&channel.frequencyHz>=state.spectrum.startFrequencyHz&&channel.frequencyHz<=state.spectrum.endFrequencyHz&&(!seen.has(Math.round(channel.frequencyHz))&&seen.add(Math.round(channel.frequencyHz)))).slice(0,canvas.id==='band-spectrum'?96:24);ctx.font='9px -apple-system,system-ui,sans-serif';for(const channel of channels){const x=(channel.frequencyHz-state.spectrum.startFrequencyHz)/(state.spectrum.endFrequencyHz-state.spectrum.startFrequencyHz)*width;ctx.beginPath();ctx.moveTo(x,0);ctx.lineTo(x,height);ctx.strokeStyle=canvas.id==='band-spectrum'?'rgba(73,213,170,.42)':'rgba(90,152,223,.28)';ctx.lineWidth=1;ctx.stroke();if(canvas.id==='band-spectrum'&&channels.length>36)continue;ctx.save();ctx.translate(x+3,10);ctx.rotate(Math.PI/2);ctx.fillStyle='rgba(151,164,180,.8)';ctx.fillText(String(channel.name||'Channel').slice(0,22),0,0);ctx.restore();}}
	const sourceBins = state.spectrum?.binsDBFS || [];
	const desired=Math.min(displayPrefs.detail,sourceBins.length), stride=Math.max(1,Math.floor(sourceBins.length/Math.max(1,desired)));
	let bins=sourceBins.filter((_,index)=>index%stride===0).slice(0,desired);
	const old=spectrumHistory.get(canvas); if(old?.length===bins.length && displayPrefs.smoothing>0){const weight=displayPrefs.smoothing/100;bins=bins.map((value,index)=>value*(1-weight)+old[index]*weight);} spectrumHistory.set(canvas,bins);
	let peaks=spectrumPeaks.get(canvas);if(!peaks||peaks.length!==bins.length)peaks=[...bins];else if(displayPrefs.peakHold)peaks=peaks.map((value,index)=>Math.max(value,bins[index]));else peaks=[...bins];spectrumPeaks.set(canvas,peaks);
	const points = bins.length || 180;
	if(displayPrefs.peakHold&&peaks.length){ctx.beginPath();for(let i=0;i<peaks.length;i++){const x=i/(peaks.length-1)*width,normalized=normalizeSpectrumDB(peaks[i]),y=height-8-normalized*(height-18);i?ctx.lineTo(x,y):ctx.moveTo(x,y);}ctx.strokeStyle='rgba(248,183,82,.72)';ctx.lineWidth=1;ctx.setLineDash([3,3]);ctx.stroke();ctx.setLineDash([]);}
  ctx.beginPath();
  for (let i = 0; i < points; i++) {
    const x = i / (points - 1) * width;
    const db = bins.length ? bins[i] : -110;
    const normalized = normalizeSpectrumDB(db);
    const y = height - 8 - normalized * (height - 18);
    i ? ctx.lineTo(x,y) : ctx.moveTo(x,y);
  }
  const gradient = ctx.createLinearGradient(0,0,width,0); gradient.addColorStop(0,'#3f9e86'); gradient.addColorStop(.5,'#55e0b6'); gradient.addColorStop(1,'#5a98df');
  ctx.strokeStyle = state.status?.running||mapperActiveJobs().length ? gradient : '#39434f'; ctx.lineWidth = 1.4; ctx.stroke();
  ctx.lineTo(width,height); ctx.lineTo(0,height); ctx.closePath();
  const fill = ctx.createLinearGradient(0,0,0,height); fill.addColorStop(0,'rgba(73,213,170,.2)'); fill.addColorStop(1,'rgba(73,213,170,0)'); ctx.fillStyle = fill; ctx.fill();
	const cursor=spectrumCursors.get(canvas);if(cursor){const x=cursor.fraction*width;ctx.beginPath();ctx.moveTo(x,0);ctx.lineTo(x,height);ctx.strokeStyle='rgba(255,255,255,.72)';ctx.lineWidth=1;ctx.stroke();}
}

function normalizeSpectrumDB(db){return Math.max(0,Math.min(1,(db-displayPrefs.floor)/(displayPrefs.ceiling-displayPrefs.floor)));}

function drawSpectrum() {
  drawSpectrumCanvas($('#spectrum'));
  drawSpectrumCanvas($('#tuner-spectrum'));
  drawSpectrumCanvas($('#mapper-spectrum'));
  drawSpectrumCanvas($('#band-spectrum'));
}

function waterfallColor(db) {
  const value = normalizeSpectrumDB(db);
  if (value < .25) return [3, 10 + value * 80, 24 + value * 100];
  if (value < .55) return [15, 45 + value * 210, 105 + value * 150];
  if (value < .8) return [45 + value * 190, 210, 150 - value * 70];
  return [255, 232 - value * 80, 120 - value * 90];
}

function drawWaterfall() {
	for(const canvas of [$('#live-waterfall'),$('#waterfall'),$('#mapper-waterfall'),$('#band-waterfall')]) drawWaterfallCanvas(canvas);
}

function drawWaterfallCanvas(canvas) {
	const snapshot = state.spectrum;
	if (!canvas || canvas.offsetParent === null || !snapshot?.binsDBFS?.length || snapshot.capturedAt === canvas.dataset.lastFrame) return;
	const ratio = (window.devicePixelRatio || 1)*displayPrefs.quality, width = Math.max(450, Math.floor(canvas.clientWidth * ratio)), height = Math.max(1, Math.floor(canvas.clientHeight * ratio));
	if (canvas.width !== width || canvas.height !== height) { canvas.width = width; canvas.height = height; canvas.dataset.lastFrame = ''; }
  const ctx = canvas.getContext('2d');
	const rowHeight=Math.max(2,Math.ceil(ratio*2));
	ctx.drawImage(canvas, 0, 0, width, height - rowHeight, 0, rowHeight, width, height - rowHeight);
	const image = ctx.createImageData(width, rowHeight);
  for (let x=0; x<width; x++) {
    const index = Math.min(snapshot.binsDBFS.length-1, Math.floor(x / width * snapshot.binsDBFS.length));
    const [red,green,blue] = waterfallColor(snapshot.binsDBFS[index]);
    for (let row=0; row<image.height; row++) { const offset=(row*width+x)*4; image.data[offset]=red; image.data[offset+1]=green; image.data[offset+2]=blue; image.data[offset+3]=255; }
  }
	ctx.putImageData(image,0,0); canvas.dataset.lastFrame = snapshot.capturedAt;
}

function emptyProfile() {
  return { schemaVersion: 1, id: crypto.randomUUID(), name: '', summary: '', ranges: [], channels: [],
    deviceAssignments: [{id: crypto.randomUUID(), deviceID: null, role: 'automatic', target: null}],
    p25Systems: [], settings: {noiseMarginDB:8,revisitSeconds:20,recordAudio:true,recordIQForUnknown:true,transcribeVoice:false,maxRecordingDays:30,p25SampleRateHz:0}, builtIn:false };
}

function openProfileEditor(profile = emptyProfile()) {
  state.editingProfile = structuredClone(profile);editorChannelOffset=0;$('#editor-channel-search').value='';
  $('#profile-dialog-title').textContent = profile.name ? 'Edit profile' : 'New profile';
  $('#profile-name').value = profile.name; $('#profile-summary').value = profile.summary || '';
  state.editingProfile.p25Systems ||= [];
  $('#record-audio').checked = profile.settings?.recordAudio !== false;
  $('#record-iq').checked = profile.settings?.recordIQForUnknown !== false;
  $('#transcribe-voice').checked = !!profile.settings?.transcribeVoice;
  $('#recording-retention').value = String(profile.settings?.maxRecordingDays ?? 30);
  $('#p25-sample-rate').value = String(profile.settings?.p25SampleRateHz || 0);
  renderEditorRows(); $('#profile-dialog').showModal();
}

function setEditorDecoderValue(select,value) {
  value ||= '';if(value&&![...select.options].some(option=>option.value===value))select.add(new Option(value,value));select.value=value;
}

let editorChannelOffset=0;
function renderEditorRows() {
 const profile=state.editingProfile,query=$('#editor-channel-search').value.trim().toLowerCase(),matching=profile.channels.filter(channel=>!query||[channel.name,channel.mode,channel.frequencyHz,channel.frequencyHz/1e6].join(' ').toLowerCase().includes(query));
 editorChannelOffset=Math.min(editorChannelOffset,Math.max(0,Math.floor((matching.length-1)/50)*50));
 const visibleChannels=matching.slice(editorChannelOffset,editorChannelOffset+50);
 $('#editor-channel-position').textContent=`${matching.length?editorChannelOffset+1:0}–${editorChannelOffset+visibleChannels.length} of ${matching.length} matching channels · ${profile.channels.length} total`;
 $('#editor-channel-previous').disabled=!editorChannelOffset;$('#editor-channel-next').disabled=editorChannelOffset+50>=matching.length;
 $('#ranges-editor').innerHTML = profile.ranges.length ? profile.ranges.map(range => `
    <div class="editor-row" data-id="${escapeHTML(range.id)}"><input data-key="name" value="${escapeHTML(range.name)}" placeholder="Name" title="Range name">
      <input data-key="startHz" type="number" value="${range.startHz / 1e6}" step="0.0001" placeholder="Start MHz" title="Start frequency in MHz">
      <input data-key="endHz" type="number" value="${range.endHz / 1e6}" step="0.0001" placeholder="End MHz" title="End frequency in MHz">
      <input data-key="stepHz" type="number" value="${range.stepHz / 1000}" step="0.001" placeholder="Step kHz" title="Channel step in kHz">
	  <select data-key="preferredMode" title="Preferred modulation or digital protocol">${profileModeOptions()}</select>
	  <select data-key="decoder" title="Decoder used for activity in this range">${profileDecoderOptions()}</select>
      <button type="button" class="remove-row" title="Remove range">×</button></div>`).join('') : '<div class="editor-empty">No sweep ranges</div>';
  profile.ranges.forEach(range => { const row = $(`#ranges-editor [data-id="${CSS.escape(range.id)}"]`); if (row) { row.querySelector('[data-key="preferredMode"]').value = range.preferredMode; setEditorDecoderValue(row.querySelector('[data-key="decoder"]'),range.decoder); } });
  $('#channels-editor').innerHTML = visibleChannels.length ? visibleChannels.map(channel => `
    <div class="editor-row channel" data-id="${escapeHTML(channel.id)}"><input data-key="name" value="${escapeHTML(channel.name)}" placeholder="Name" title="Channel name">
      <input data-key="frequencyHz" type="number" value="${channel.frequencyHz / 1e6}" step="0.0001" placeholder="MHz" title="Frequency in MHz">
	  <select data-key="mode" title="Modulation or digital protocol">${profileModeOptions()}</select>
	  <select data-key="decoder" title="Decoder for this channel">${profileDecoderOptions()}</select>
			<input class="channel-priority" data-key="priority" type="number" min="0" max="100" step="1" value="${Number(channel.priority)||0}" placeholder="Priority" title="Higher-priority active channels automatically duck lower-priority audio">
      <button type="button" class="remove-row" title="Remove channel">×</button></div>`).join('') : '<div class="editor-empty">No fixed channels</div>';
  visibleChannels.forEach(channel => { const row = $(`#channels-editor [data-id="${CSS.escape(channel.id)}"]`); if (row) { row.querySelector('[data-key="mode"]').value = channel.mode; setEditorDecoderValue(row.querySelector('[data-key="decoder"]'),channel.decoder); } });
  $('#assignments-editor').innerHTML = profile.deviceAssignments.map(item => `
    <div class="editor-row assignment" data-id="${escapeHTML(item.id)}"><select data-key="role" title="Receiver role"><option value="automatic">Automatic</option><option value="discovery">Discovery sweep</option><option value="control">Trunk control</option><option value="voice">Trunk voice</option><option value="channelBank">Wideband bank</option><option value="parked">Parked channel</option></select>
      <select data-key="deviceID" title="Pin this role to a receiver"><option value="">Any compatible receiver</option>${state.devices.filter(d=>d.available).map(d=>`<option value="${escapeHTML(d.id)}">${escapeHTML(receiverLabel(d,state.devices))}</option>`).join('')}</select>
      <select data-key="target" title="P25 system for this receiver"><option value="">Automatic system</option>${(profile.p25Systems||[]).map(system=>`<option value="${escapeHTML(system.id)}" ${[system.id,system.name].includes(item.target)?'selected':''}>${escapeHTML(system.name)}</option>`).join('')}${item.target&&!(profile.p25Systems||[]).some(system=>[system.id,system.name].includes(item.target))?`<option value="${escapeHTML(item.target)}" selected>${escapeHTML(item.target)}</option>`:''}</select><button type="button" class="remove-row" title="Remove receiver role">×</button></div>`).join('');
  profile.deviceAssignments.forEach(item => { const row = $(`#assignments-editor [data-id="${CSS.escape(item.id)}"]`); if (row) { row.querySelector('[data-key="role"]').value = /^voice-\d+$/.test(item.role)?'voice':item.role; row.querySelector('[data-key="deviceID"]').value = item.deviceID || ''; } });
  $('#p25-editor').innerHTML = profile.p25Systems.length ? profile.p25Systems.map(system => `
    <div class="editor-row p25" data-id="${escapeHTML(system.id)}">
      <input data-key="name" value="${escapeHTML(system.name)}" placeholder="System name" title="P25 system name">
      <input data-key="controlChannelsHz" value="${system.controlChannelsHz.map(frequency => (frequency/1e6).toFixed(6)).join(', ')}" placeholder="Control MHz" title="Comma-separated control channels in MHz">
      <input data-key="nac" value="${escapeHTML(system.nac || '')}" placeholder="NAC" title="Network access code, such as 0x123">
      <input data-key="wacn" value="${escapeHTML(system.wacn || '')}" placeholder="WACN" title="Wide area communications network ID">
      <input data-key="systemID" value="${escapeHTML(system.systemID || '')}" placeholder="SysID" title="P25 system ID">
      <input data-key="talkgroups" value="${escapeHTML((system.talkgroups || []).map(talkgroup=>`${talkgroup.id}:${talkgroup.name}:${talkgroup.mode || (talkgroup.encrypted ? 'DE' : 'D')}`).join(', '))}" placeholder="TGID:Name:Mode" title="Optional talkgroups, such as 101:Dispatch:D, 202:Tactical:DE; E marks encrypted">
      <label class="compact-check" title="Control channel carries Phase 2 TDMA signaling"><input data-key="tdmaControl" type="checkbox" ${system.tdmaControl ? 'checked' : ''}> TDMA CC</label>
      <button type="button" class="remove-row" title="Remove P25 system">×</button>
    </div>`).join('') : '<div class="editor-empty">No P25 systems</div>';
}

function collectChannelEditorRow(row, original = {}) {
  const mode=row.querySelector('[data-key="mode"]').value;
  return {...original,
    id:row.dataset.id,name:row.querySelector('[data-key="name"]').value.trim()||'Channel',
    frequencyHz:Number(row.querySelector('[data-key="frequencyHz"]').value)*1e6,
    bandwidthHz:mode===original.mode&&original.bandwidthHz?original.bandwidthHz:(mode==='wfm'?180000:mode==='am'?12000:12500),
    mode,decoder:row.querySelector('[data-key="decoder"]').value.trim()||decoderForSelectedMode(mode)||null,
    enabled:original.enabled!==false,priority:Number(row.querySelector('[data-key="priority"]')?.value)||0
  };
}

function collectEditor() {
  const profile = state.editingProfile;
  profile.name = $('#profile-name').value.trim(); profile.summary = $('#profile-summary').value.trim();
  profile.ranges = $$('#ranges-editor .editor-row').map(row => ({
    id: row.dataset.id, name: row.querySelector('[data-key="name"]').value.trim() || 'Range',
    startHz: Number(row.querySelector('[data-key="startHz"]').value) * 1e6,
    endHz: Number(row.querySelector('[data-key="endHz"]').value) * 1e6,
    stepHz: Number(row.querySelector('[data-key="stepHz"]').value) * 1e3,
	  dwellMilliseconds: decoderForSelectedMode(row.querySelector('[data-key="preferredMode"]').value)?2500:180, preferredMode: row.querySelector('[data-key="preferredMode"]').value, decoder:row.querySelector('[data-key="decoder"]').value.trim()||decoderForSelectedMode(row.querySelector('[data-key="preferredMode"]').value)||null, enabled: true
  }));
  profile.channels = $$('#channels-editor .editor-row').map(row => collectChannelEditorRow(row,profile.channels.find(item=>item.id===row.dataset.id)));
  profile.deviceAssignments = $$('#assignments-editor .editor-row').map(row => ({
    ...profile.deviceAssignments.find(item=>item.id===row.dataset.id),
    id: row.dataset.id, role: row.querySelector('[data-key="role"]').value,
    deviceID: row.querySelector('[data-key="deviceID"]').value || null, target:row.querySelector('[data-key="target"]').value||null
  }));
  profile.p25Systems = $$('#p25-editor .editor-row').map(row => ({
    id: row.dataset.id, name: row.querySelector('[data-key="name"]').value.trim() || 'P25 system',
    controlChannelsHz: row.querySelector('[data-key="controlChannelsHz"]').value.split(',').map(value=>Number(value.trim())*1e6).filter(value=>Number.isFinite(value)&&value>0),
    nac: row.querySelector('[data-key="nac"]').value.trim(), wacn: row.querySelector('[data-key="wacn"]').value.trim(),
    systemID: row.querySelector('[data-key="systemID"]').value.trim(), tdmaControl:row.querySelector('[data-key="tdmaControl"]').checked,
    talkgroups: row.querySelector('[data-key="talkgroups"]').value.split(',').map(value=>{
      const parts=value.split(':'), id=Number(parts.shift()?.trim());
      if(!Number.isInteger(id)||id<1)return null;
      let mode=(parts.length>1?parts.pop().trim():'D').toUpperCase()||'D';
      const name=parts.join(':').trim()||`Talkgroup ${id}`;
      return {id,name,mode,encrypted:mode.includes('E'),enabled:true};
    }).filter(Boolean), enabled:true
  }));
  profile.settings.recordAudio = $('#record-audio').checked;
  profile.settings.recordIQForUnknown = $('#record-iq').checked;
  profile.settings.transcribeVoice = $('#transcribe-voice').checked;
  profile.settings.maxRecordingDays = Number($('#recording-retention').value);
  profile.settings.p25SampleRateHz = Number($('#p25-sample-rate').value) || 0;
  return profile;
}

function downloadJSON(value, filename) {
  const url = URL.createObjectURL(new Blob([JSON.stringify(value, null, 2)], {type:'application/json'}));
  const link = document.createElement('a'); link.href = url; link.download = filename; link.click(); URL.revokeObjectURL(url);
}

function shareFrequency(frequencyHz, label, modulation) {
  const profile = emptyProfile();
  profile.name = label || `${shortFrequency(frequencyHz)} MHz`;
  profile.summary = 'Shared GP-SDR channel';
  profile.ranges = [];
  const modeMap = {AM:'am',NFM:'nfm',WFM:'wfm',Digital:'digital',Unknown:'auto',Burst:'auto'};
  profile.channels = [{id:crypto.randomUUID(),name:profile.name,frequencyHz,bandwidthHz:12500,mode:modeMap[modulation]||'auto',decoder:null,enabled:true,priority:5}];
  downloadJSON(profile, `GP-SDR-${shortFrequency(frequencyHz)}MHz.json`);
  toast('Channel profile exported');
}

function referenceRange() {
  const selected = $('#reference-range').value;
  return selected === 'custom' ? Number($('#custom-range').value) : Number(selected);
}

function renderReferenceResults() {
  const result = state.referenceResult;
  if (!result) return;
  const channels = result.channels || [], systems = result.p25Systems || [];
  $('#reference-status').textContent = `${result.location.city || 'ZIP ' + result.location.zip} · ${result.radiusMiles} miles · ${result.counties.length} counties`;
  $('#reference-results').classList.remove('hidden');
  $('#reference-results').innerHTML = `
    <section class="reference-group"><h3>Channels · ${channels.length}</h3><div class="reference-list">
      ${channels.length ? channels.map((channel,index)=>`<label class="reference-item"><input type="checkbox" data-reference-kind="channel" value="${index}" checked>
        <span><strong>${escapeHTML(channel.name || 'Unlabeled')}</strong><small>${escapeHTML(channel.county)} · ${escapeHTML(channel.mode.toUpperCase())}</small></span><span>${shortFrequency(channel.frequencyHz)}</span></label>`).join('') : '<div class="editor-empty">No conventional channels</div>'}
    </div></section>
    <section class="reference-group"><h3>P25 systems · ${systems.length}</h3><div class="reference-list">
      ${systems.length ? systems.map((system,index)=>`<label class="reference-item"><input type="checkbox" data-reference-kind="p25" value="${index}" checked>
        <span><strong>${escapeHTML(system.name)}</strong><small>${(system.talkgroups || []).length} talkgroups · encrypted disabled</small></span><span>${system.controlChannelsHz.length} CC</span></label>`).join('') : '<div class="editor-empty">No nearby P25 sites</div>'}
    </div></section>`;
  $('#reference-import').disabled = channels.length + systems.length === 0;
}

async function importReferenceSelection() {
  const result = state.referenceResult;
  if (!result) return;
  const channelIndexes = $$('[data-reference-kind="channel"]:checked').map(input=>Number(input.value));
  const systemIndexes = $$('[data-reference-kind="p25"]:checked').map(input=>Number(input.value));
  if (!channelIndexes.length && !systemIndexes.length) return toast('Select at least one item', true);
  const baseName = `${result.location.city || result.location.zip} · ${result.radiusMiles} mi`;
  const referenceArea={provider:'RadioReference',latitude:result.location.latitude,longitude:result.location.longitude,radiusMiles:result.radiusMiles,label:baseName,importedAt:new Date().toISOString()};
  const profiles = [];
  if (channelIndexes.length) {
    const profile = emptyProfile();
    profile.name = baseName + ' · Channels';
    profile.summary = 'RadioReference location import';
    profile.referenceArea=referenceArea;
    profile.channels = channelIndexes.map(index => {
      const channel = result.channels[index];
      return {id:crypto.randomUUID(),name:channel.name||channel.description||'Channel',frequencyHz:channel.frequencyHz,
        bandwidthHz:channel.mode==='wfm'?180000:12500,mode:channel.mode,decoder:null,enabled:true,priority:5};
    });
    profiles.push(profile);
  }
  if (systemIndexes.length) {
    for (const index of systemIndexes) {
      const system = result.p25Systems[index];
      const profile = emptyProfile();
      profile.name = `${baseName} · ${system.name}`;
      profile.summary = 'RadioReference P25 location import';
      profile.referenceArea=referenceArea;
      profile.channels = [];
      profile.deviceAssignments = [
        {id:crypto.randomUUID(),deviceID:null,role:'control',target:'P25 control'},
        {id:crypto.randomUUID(),deviceID:null,role:'voice',target:'P25 voice'}
      ];
      profile.p25Systems = [{id:crypto.randomUUID(),name:system.name,controlChannelsHz:system.controlChannelsHz,nac:system.nac||'',
        wacn:system.wacn||'',systemID:system.systemID||'',tdmaControl:false,talkgroups:system.talkgroups||[],enabled:true}];
      profiles.push(profile);
    }
  }
  try {
    for (const profile of profiles) await api('/api/profiles',{method:'POST',body:JSON.stringify(profile)});
    $('#reference-dialog').close(); toast(profiles.length === 1 ? 'Profile imported' : `${profiles.length} profiles imported`); await refreshAll();
  } catch (error) { toast(error.message,true); }
}

document.addEventListener('click', async event => {
  const dialogCancel = event.target.closest('dialog button[value="cancel"]');
  if (dialogCancel) { event.preventDefault(); dialogCancel.closest('dialog').close(); return; }
  const guide = event.target.closest('.guide-component');
  if (guide) { openSetupGuide(guide.dataset.componentId); return; }
  const install = event.target.closest('.install-component');
  if (install) {
    install.disabled = true;
    try {
      await api('/api/setup/install',{method:'POST',body:JSON.stringify({componentID:install.dataset.componentId})});
      if (install.closest('#missing-components-dialog')) { $('#missing-components-dialog').close(); setView('hardware'); }
      toast('Installation started'); await refreshAll();
    } catch (error) { toast(error.message,true); await refreshAll(); }
    return;
  }
  const liveTaskAction=event.target.closest('[data-live-task-action]');if(liveTaskAction){
    const action=liveTaskAction.dataset.liveTaskAction;
    try{
      if(action==='open'){
        const decoderID=liveTaskAction.dataset.liveTaskDecoderId;
        if(decoderID)state.selectedDecoderID=decoderID;
        const view=liveTaskAction.dataset.liveTaskView||'live',mapperPage=liveTaskAction.dataset.liveTaskMapperPage;
        view==='mapper'?setMapperPage(mapperPage||'overview'):setView(view);
        if(view==='decoders')renderDecoders();
      }else if(action==='stop'){
        liveTaskAction.disabled=true;
        const kind=liveTaskAction.dataset.liveTaskKind||'';
        if(kind==='runtime')await api('/api/control/stop',{method:'POST',body:'{}'});
        else if(kind==='analysis')await api('/api/analysis/stop',{method:'POST',body:'{}'});
        else if(kind.startsWith('mapper:'))await api('/api/mapper/jobs/stop',{method:'POST',body:JSON.stringify({id:kind.slice('mapper:'.length)})});
        toast('Stop requested');await refreshAll();
      }
    }catch(error){toast(error.message,true);liveTaskAction.disabled=false;}
    return;
  }
  const nav = event.target.closest('.nav-item'); if (nav) {if(nav.dataset.decoderId){state.selectedDecoderID=nav.dataset.decoderId;setView('decoders');renderDecoders();history.replaceState(null,'',`#decoder/${encodeURIComponent(state.selectedDecoderID)}`);return;}return nav.dataset.view==='mapper'?setMapperPage(nav.dataset.mapperPage||'overview'):setView(nav.dataset.view);}
  const removeRemote=event.target.closest('.remove-remote'); if(removeRemote){try{await api('/api/remote-receivers?id='+encodeURIComponent(removeRemote.dataset.remoteId),{method:'DELETE'});toast('Remote receiver removed');await refreshAll();}catch(error){toast(error.message,true);}return;}
	const decoderConfig=event.target.closest('[data-decoder-config]');if(decoderConfig){const id=decoderConfig.dataset.decoderConfig,mode=id==='dsd-fme'?'dmr':id==='p25'?'p25':id==='multimon-ng'?'pocsag':id==='acarsdec'?'acars':id==='analog'?'nfm':'auto',decoder=id==='analog'?'':id==='p25'?'dsd-fme':id;const profile=emptyProfile();profile.name=id==='dsd-fme'?'DMR channels':`${state.decoders.find(item=>item.id===id)?.name||id} channels`;profile.summary='Custom decoder channel bank';profile.channels=[{id:crypto.randomUUID(),name:'New channel',frequencyHz:450e6,bandwidthHz:12500,mode,decoder:decoder||null,enabled:true,priority:5}];openProfileEditor(profile);return;}
  const decoderLink = event.target.closest('[data-decoder-id]');
  if (decoderLink) {
    state.selectedDecoderID = decoderLink.dataset.decoderId; setView('decoders'); renderDecoders();
    history.replaceState(null,'',`#decoder/${encodeURIComponent(state.selectedDecoderID)}`); return;
  }
  const tab = event.target.closest('[data-activity-tab]'); if (tab) {
    state.activityTab = tab.dataset.activityTab; $$('.segmented button').forEach(b=>b.classList.toggle('active',b===tab));
    $('#activity-signals').classList.toggle('hidden',state.activityTab!=='signals'); $('#activity-events').classList.toggle('hidden',state.activityTab!=='events'); return;
  }
  const calibrationBox = event.target.closest('[data-calibration-device]');
  if (calibrationBox) {
    const deviceID = calibrationBox.dataset.calibrationDevice;
    const device = state.devices.find(item => item.id === deviceID);
    const referenceHz = Number(calibrationBox.querySelector('.calibration-reference').value) * 1e6;
    const button = event.target.closest('button');
    if (!button) return;
    button.disabled = true;
    try {
      if (button.classList.contains('auto-calibration')) {
        button.textContent = 'Measuring…';
        const result = await api('/api/calibrations/auto',{method:'POST',body:JSON.stringify({deviceID,referenceHz,sampleRateHz:2400000,lnaGainDB:Number($('#tuner-lna').value),vgaGainDB:Number($('#tuner-vga').value)})});
        toast(`Calibration saved · ${result.ppmCorrection >= 0 ? '+' : ''}${result.ppmCorrection} PPM`);
      } else if (button.classList.contains('edit-calibration')) {
        await api('/api/calibrations',{method:'PUT',body:JSON.stringify({deviceID,deviceKind:device.kind,serial:device.serial||'',referenceHz,ppmCorrection:Number($('#tuner-ppm').value),iqGain:Number($('#tuner-iq-gain').value),iqPhase:Number($('#tuner-iq-phase').value),iqSwap:$('#tuner-iq-swap').checked,dcRemoval:$('#tuner-dc').checked,lnaGainDB:Number($('#tuner-lna').value),vgaGainDB:Number($('#tuner-vga').value),ampEnabled:$('#tuner-amp').checked,confidence:1,signalToNoiseDB:0,source:'manual'})});
        toast('Calibration saved and enabled');
      } else if (button.classList.contains('reset-calibration')) {
        await api('/api/calibrations?deviceID='+encodeURIComponent(deviceID),{method:'DELETE'});
        toast('Calibration reset');
      }
      await refreshAll();
    } catch (error) { toast(error.message,true); button.disabled=false; if(button.classList.contains('auto-calibration'))button.textContent='Auto calibrate'; }
    return;
  }
  const card = event.target.closest('[data-profile-id]');
  try {
    if (event.target.closest('.decoder-profile')) { state.selectedProfileID = card.dataset.profileId; renderProfileSelect(); renderProfiles(); toast('Profile selected'); return; }
    if (event.target.closest('.select-profile')) { state.selectedProfileID = card.dataset.profileId; renderProfiles(); renderProfileSelect(); return; }
    if (event.target.closest('.duplicate-profile')) { await api(`/api/profiles/duplicate?id=${card.dataset.profileId}`,{method:'POST'}); toast('Editable copy created'); return refreshAll(); }
    if (event.target.closest('.edit-profile')) { return openProfileEditor(state.profiles.find(p=>p.id===card.dataset.profileId)); }
    if (event.target.closest('.export-profile')) { window.location.href = `/api/profiles/export?id=${card.dataset.profileId}${serverToken ? `&token=${encodeURIComponent(serverToken)}` : ''}`; return; }
    const share = event.target.closest('.share-signal'); if (share) return shareFrequency(Number(share.dataset.frequency),share.dataset.label,share.dataset.mode);
    const learn=event.target.closest('.learn-event');if(learn){const item=state.events.find(entry=>entry.id===learn.dataset.eventId);if(item)confirmLearningSample(item);return;}
    const play = event.target.closest('.play-event'); if (play) {
      if (recordingPlayer.dataset.eventId === play.dataset.eventId && !recordingPlayer.paused) recordingPlayer.pause();
      else {
        recordingPlayer.dataset.eventId = play.dataset.eventId;
        recordingPlayer.src = '/api/audio?id=' + encodeURIComponent(play.dataset.eventId) + (serverToken ? '&token=' + encodeURIComponent(serverToken) : '');
        await recordingPlayer.play();
      }
      return;
    }
    const mixerRow = event.target.closest('[data-mixer-id]');
    if (mixerRow && (event.target.closest('.mixer-mute') || event.target.closest('.mixer-solo'))) {
      const item = state.mixer.find(i=>i.id===mixerRow.dataset.mixerId); const isMute=!!event.target.closest('.mixer-mute');
      await api('/api/mixer',{method:'POST',body:JSON.stringify({id:item.id,[isMute?'muted':'solo']:!item[isMute?'muted':'solo']})}); return refreshAll();
    }
    if (event.target.closest('.decoder-mute-all')) {
      const talkgroups = state.mixer.filter(item=>item.talkgroupID), mute = talkgroups.some(item=>!item.muted);
      await Promise.all(talkgroups.map(item=>api('/api/mixer',{method:'POST',body:JSON.stringify({id:item.id,muted:mute})})));
      return refreshAll();
    }
  } catch (error) { toast(error.message,true); }
});

$('#active-profile').addEventListener('change', event => { state.selectedProfileID = event.target.value; renderProfiles(); });
$('#survey-toggle').addEventListener('click', async () => {
  try {
    if (state.status?.running) { await api('/api/control/stop',{method:'POST',body:'{}'}); stopLiveAudio(); }
    else if (state.selectedProfileID) { void startLiveAudio(); await api('/api/control/start',{method:'POST',body:JSON.stringify({profileID:state.selectedProfileID})}); }
    await refreshAll();
  } catch (error) { stopLiveAudio(); toast(error.message,true); }
});
function renderTunerDigits(value=Number($('#tuner-frequency').value||0)){
  const formatted=Math.max(.001,Number(value)||0).toFixed(6),decimal=formatted.indexOf('.');
  $('#tuner-readout').setAttribute('aria-label',`${formatted} megahertz`);
  $('#tuner-readout').innerHTML=[...formatted].map((character,index)=>{
    if(character==='.')return '<span class="tuner-digit-decimal">.</span>';
    const power=index<decimal?decimal-index-1:decimal-index;
    return `<span class="tuner-digit-control"><button type="button" data-tuner-digit="${power}" data-direction="1" title="Increase this digit" aria-label="Increase ${Math.pow(10,power)} megahertz">▲</button><b>${character}</b><button type="button" data-tuner-digit="${power}" data-direction="-1" title="Decrease this digit" aria-label="Decrease ${Math.pow(10,power)} megahertz">▼</button></span>`;
  }).join('');
}
function setTunerListenFrequency(frequencyHz,{apply=true,preserveCenter=false}={}){
  const mhz=Math.max(.001,Number(frequencyHz)/1e6);$('#tuner-frequency').value=mhz.toFixed(6);$('#tuner-frequency').dataset.pending='true';renderTunerDigits(mhz);
  if(preserveCenter&&state.spectrum?.centerFrequencyHz){$('#tuner-lock-center').checked=true;$('#tuner-hardware-center').value=(state.spectrum.centerFrequencyHz/1e6).toFixed(6);}
  drawSpectrum();if(apply&&state.status?.running&&state.status?.activeProfileID==='quick-tune')queueReceiverControls();
}
renderTunerDigits();
$('#tuner-frequency').addEventListener('input', event => renderTunerDigits(Number(event.target.value||0)));
$('#tuner-readout').addEventListener('click',event=>{const button=event.target.closest('[data-tuner-digit]');if(!button)return;const delta=Math.pow(10,Number(button.dataset.tunerDigit))*Number(button.dataset.direction)*1e6;setTunerListenFrequency(Number($('#tuner-frequency').value)*1e6+delta,{preserveCenter:true});});
$('#tuner-mode').addEventListener('change', event => {
	tunerModeAvailabilityNote='';
	const bandwidthByMode={wfm:'180',am:'10',acars:'25',pocsag:'25','ads-b':'2000','rtl-433':'250',ais:'25'};
	$('#tuner-bandwidth').value = bandwidthByMode[event.target.value]||'12.5';
	$('#live-mode').value=event.target.value;$('#live-bandwidth').value=$('#tuner-bandwidth').value;
	if(event.target.value==='wfm'){ $('#tuner-lna').value='32'; $('#tuner-vga').value='24'; $('#tuner-squelch').value='4'; $('#tuner-agc').checked=true; $('#tuner-monitor-open').checked=true; }
	queueReceiverControls();
});

async function applyReceiverControls() {
	if(receiverApplying) { clearTimeout(receiverApplyTimer); receiverApplyTimer=setTimeout(()=>{if(state.status?.running&&state.status.activeProfileID==='quick-tune')applyReceiverControls();},150); return; }
	receiverApplying=true; const panel=$('.receiver-controls-panel'), button=$('#live-apply-radio'); panel?.classList.add('applying'); panel?.classList.remove('applied'); button.disabled=true; button.textContent='Applying…'; $('#audio-state').textContent='Applying settings';
	try { await startLiveAudio(); await api('/api/tuner/start',{method:'POST',body:JSON.stringify(tunerRequest())}); delete $('#tuner-frequency').dataset.pending; button.textContent='Applied'; panel?.classList.add('applied'); $('#audio-state').textContent='Settings applied'; $('#tuner-status').textContent='Settings applied'; }
	catch(error) { delete $('#tuner-frequency').dataset.pending; button.textContent='Retry'; $('#audio-state').textContent='Apply failed'; $('#tuner-status').textContent='Apply failed'; toast(error.message,true); }
	finally { receiverApplying=false; button.disabled=false; panel?.classList.remove('applying'); }
}

function queueReceiverControls() { if(!state.status?.running || state.status?.activeProfileID!=='quick-tune') return; clearTimeout(receiverApplyTimer); $('#live-apply-radio').textContent='Pending…'; $('#audio-state').textContent='Settings pending'; $('#tuner-status').textContent='Applying settings…'; receiverApplyTimer=setTimeout(()=>{if(state.status?.running&&state.status.activeProfileID==='quick-tune')applyReceiverControls();},250); }

$$('#view-live .receiver-control-grid input, #view-live .receiver-control-grid select').forEach(control=>control.addEventListener(control.type==='number'?'input':'change',()=>{
	const map={'live-radio-device':'tuner-device','live-mode':'tuner-mode','live-bandwidth':'tuner-bandwidth','live-lna':'tuner-lna','live-vga':'tuner-vga','live-ppm':'tuner-ppm','live-iq-gain':'tuner-iq-gain','live-iq-phase':'tuner-iq-phase','live-squelch':'tuner-squelch','live-amp':'tuner-amp','live-bias':'tuner-bias','live-dc':'tuner-dc','live-iq-swap':'tuner-iq-swap','live-agc':'tuner-agc','live-monitor-open':'tuner-monitor-open','live-use-calibration':'tuner-use-calibration'};
	const target=$('#'+map[control.id]); if(target){if(control.type==='checkbox')target.checked=control.checked;else target.value=control.value;} queueReceiverControls();
}));
$$('#view-tuner .radio-controls input, #view-tuner .radio-controls select, #tuner-gain, #tuner-rate').forEach(control=>control.addEventListener(control.type==='number'?'input':'change',queueReceiverControls));
['#tuner-record-audio','#tuner-record-iq'].forEach(id=>$(id).addEventListener('change',queueReceiverControls));
$('#tuner-form').addEventListener('submit', async event => {
  event.preventDefault();
	if (tunerSubmitting) return;
	tunerSubmitting = true;
	renderTuner();
	const request = tunerRequest();
	try {
    const owner = state.devices.find(device => device.id === request.deviceID)?.owner;
    if (owner?.startsWith('Mapper ') && !request.lockCenter) {
      const jobs = await api('/api/mapper/jobs');
      const job = jobs.find(item => item.id === owner.slice('Mapper '.length));
      if (job?.config.ranges?.length) {
        const preview = await api('/api/tuner/mapper-takeover', {method:'POST', body:JSON.stringify(request)});
        const confirmed = await confirmAction({
          title: `Pause ${preview.jobName}?`,
          message: preview.impact,
          confirmLabel: 'Pause Mapper and tune',
        });
        if (!confirmed) return;
        request.mapperTakeoverRevision = preview.revision;
      }
    }
    void startLiveAudio();
    await api('/api/tuner/start',{method:'POST',body:JSON.stringify(request)});
    delete $('#tuner-frequency').dataset.pending;
    rememberTunerFrequency(request);
    toast(request.lockCenter&&state.status?.activeProfileID==='quick-tune'?'Software VFO moved':'Tuner started');
    await refreshAll();
  }
  catch(error) { stopLiveAudio(); toast(error.message,true); }
	finally { tunerSubmitting = false; renderTuner(); }
});
$('#open-desktop').addEventListener('click',async()=>{if(!await confirmAction({title:'Open the Linux desktop?',subtitle:'GP-SDR stays running in the background.',message:'Use the Return to GP-SDR icon on the desktop when you are finished.',confirmLabel:'Open desktop'}))return;try{await api('/api/system/display',{method:'POST',body:JSON.stringify({action:'desktop'})});toast('Opening desktop…');}catch(error){toast(error.message,true);}});
$('#system-restart').addEventListener('click',async()=>{if(!await confirmAction({title:'Restart the Pi?',subtitle:'GP-SDR and the touchscreen will be briefly unavailable.',message:'Active receivers and processing will stop, then the case will restart into the touchscreen kiosk.',confirmLabel:'Restart Pi'}))return;try{await api('/api/system/power',{method:'POST',body:JSON.stringify({action:'reboot'})});toast('Restarting the Pi…');}catch(error){toast(error.message,true);}});
$('#system-shutdown').addEventListener('click',async()=>{if(!await confirmAction({title:'Shut down the Pi?',subtitle:'Wait for the touchscreen to turn off before using the case battery switch.',message:'This stops GP-SDR cleanly and protects recordings and the data drive.',confirmLabel:'Shut down Pi'}))return;try{await api('/api/system/power',{method:'POST',body:JSON.stringify({action:'shutdown'})});toast('Shutting down safely…');}catch(error){toast(error.message,true);}});
$('#live-apply-radio').addEventListener('click', async () => {
	[['live-radio-device','tuner-device'],['live-mode','tuner-mode'],['live-bandwidth','tuner-bandwidth'],['live-lna','tuner-lna'],['live-vga','tuner-vga'],['live-ppm','tuner-ppm'],['live-iq-gain','tuner-iq-gain'],['live-iq-phase','tuner-iq-phase'],['live-squelch','tuner-squelch']].forEach(([from,to])=>$('#'+to).value=$('#'+from).value);
  [['live-amp','tuner-amp'],['live-bias','tuner-bias'],['live-dc','tuner-dc'],['live-iq-swap','tuner-iq-swap'],['live-agc','tuner-agc'],['live-monitor-open','tuner-monitor-open'],['live-use-calibration','tuner-use-calibration']].forEach(([from,to])=>$('#'+to).checked=$('#'+from).checked);
	try { await applyReceiverControls(); }
  catch(error) { stopLiveAudio(); toast(error.message,true); }
});
$('#audio-monitor').addEventListener('click', async () => {
  try { await startLiveAudio(); toast(liveAudio.context?.state === 'running' ? 'Audio monitor ready' : 'Audio output is blocked'); }
  catch(error) { toast(error.message,true); }
});
$('#tuner-stop').addEventListener('click', async () => {
  try { await api('/api/tuner/stop',{method:'POST',body:'{}'}); stopLiveAudio(); await refreshAll(); }
  catch(error) { toast(error.message,true); }
});
$('#signal-search').addEventListener('input', renderSignals);
$('#event-search').addEventListener('input', searchEvents);
$('#mixer-search').addEventListener('input', renderMixer);
$('#band-search').addEventListener('input', renderBandMonitor);
$('#band-profile').addEventListener('change',()=>{bandWindowCenterHz=0;renderBandMonitor();});
$('#band-start').addEventListener('click',async()=>{try{await startBandMonitor();}catch(error){toast(error.message,true);}});
$('#band-device').addEventListener('change',event=>{const device=state.devices.find(item=>item.id===event.target.value);$('#band-rate').value=device?.kind==='HackRF'?'20000000':'0';updateReceiverCapabilityControls();if(bandMonitorIsRunning()){clearTimeout(bandApplyTimer);bandApplyTimer=setTimeout(()=>{if(bandMonitorIsRunning())startBandMonitor().then(()=>toast('Band receiver changed')).catch(error=>toast(error.message,true));},250);}});
$$('.band-radio-controls input,.band-radio-controls select').forEach(control=>control.addEventListener(control.type==='number'?'input':'change',()=>{if(!bandMonitorIsRunning()||state.view!=='band')return;clearTimeout(bandApplyTimer);bandApplyTimer=setTimeout(()=>{if(bandMonitorIsRunning())startBandMonitor().then(()=>toast('Band receiver settings applied')).catch(error=>toast(error.message,true));},300);}));
$('#band-stop').addEventListener('click',async()=>{try{await api('/api/control/stop',{method:'POST',body:'{}'});stopLiveAudio();await refreshAll();}catch(error){toast(error.message,true);}});
$('#band-mute-all').addEventListener('click',async()=>{const mute=state.mixer.some(item=>!item.muted);try{await Promise.all(state.mixer.map(item=>api('/api/mixer',{method:'POST',body:JSON.stringify({id:item.id,muted:mute})})));await refreshAll();}catch(error){toast(error.message,true);}});
$('#mapper-full-auto').addEventListener('click',()=>{if(!state.devices.some(device=>device.connected&&device.available))return toast('Connect a receiver before starting Full auto',true);$('#mapper-job-name').value='Full auto mapping';$('#mapper-all-receivers').checked=true;const workflow=$('#mapper-workflow input[value="adaptive"]');workflow.checked=true;workflow.dispatchEvent(new Event('change',{bubbles:true}));$('#mapper-gain-mode').value='auto';$('#mapper-sensitivity').value='auto';$('#mapper-amp-mode').value='auto';$('#mapper-analysis-policy').value='after-job';$('#mapper-start-button').click();});
$('#mixer-sort').value = state.mixerOrder;
$('#mixer-sort').addEventListener('change', event => { state.mixerOrder = event.target.value; localStorage.setItem('gpsdr-mixer-order', state.mixerOrder); renderMixer(); });
$('#new-profile').addEventListener('click', () => openProfileEditor());
$('#reference-button').addEventListener('click', () => $('#reference-dialog').showModal());
$('#reference-range').addEventListener('change', event => $('#custom-range-wrap').classList.toggle('hidden', event.target.value !== 'custom'));
$('#reference-form').addEventListener('submit', async event => {
  if (event.submitter?.value === 'cancel') return;
  event.preventDefault();
  const zipCode = $('#reference-zip').value.trim(), radius = referenceRange();
  if (!/^[0-9]{5}$/.test(zipCode) || !Number.isFinite(radius) || radius < 1 || radius > 100) return toast('Enter a ZIP and a range from 1 to 100 miles', true);
  $('#reference-status').textContent = 'Searching…'; $('#reference-results').classList.add('hidden'); $('#reference-import').disabled = true;
  try {
    state.referenceResult = await api('/api/radioreference/nearby?zip=' + encodeURIComponent(zipCode) + '&radius=' + encodeURIComponent(radius));
    renderReferenceResults();
  } catch (error) { $('#reference-status').textContent = error.message; toast(error.message,true); }
});
$('#reference-import').addEventListener('click', importReferenceSelection);
$('#local-db-choose').addEventListener('click',()=>{const native=window.webkit?.messageHandlers?.gpsdrNative;if(native)native.postMessage({action:'chooseLocalDatabaseFolder'});else $('#local-db-upload').click();});
$('#local-db-form').addEventListener('submit',event=>{event.preventDefault();window.setLocalDatabaseFolder($('#local-db-folder').value.trim());});
$('#local-db-scan').addEventListener('click',async()=>{try{state.localDatabase=await api('/api/local-database/scan',{method:'POST',body:'{}'});renderLocalDatabase();toast('Local database scan started');setTimeout(refreshAll,800);}catch(error){toast(error.message,true);}});
$('#local-db-upload').addEventListener('change',async event=>{const files=[...event.target.files].filter(file=>/\.(csv|tsv|json)$/i.test(file.name));if(!files.length)return;let imported=0,banks=0;try{for(const file of files){const filename=file.webkitRelativePath||file.name;const isJSON=file.name.toLowerCase().endsWith('.json');const endpoint=isJSON?'/api/profiles/import':'/api/profiles/import-database?filename='+encodeURIComponent(filename);const result=await api(endpoint,{method:'POST',headers:{'Content-Type':isJSON?'application/json':'text/csv'},body:await file.text()});imported++;banks+=isJSON?1:(result.profileCount||0);if(result.profiles?.[0]?.importReport)showChannelImportReport(result.profiles[0].importReport);}toast(`${imported} files imported · ${banks} channel banks`);await refreshAll();}catch(error){if(error.importReport)showChannelImportReport(error.importReport);toast(`${imported?`${imported} imported · `:''}${error.message}`,true);}event.target.value='';});
$('#rr-credentials-form').addEventListener('submit',async event=>{
  event.preventDefault(); const username=$('#rr-username').value.trim(),password=$('#rr-password').value,appKey=$('#rr-app-key').value.trim();
  if(!username||!password||!appKey)return toast('Username, password, and approved app key are required',true);
  try{await api('/api/radioreference/credentials',{method:'PUT',body:JSON.stringify({username,password,appKey})});$('#rr-password').value='';$('#rr-app-key').value='';toast('RadioReference credentials saved to protected storage');await refreshAll();}catch(error){toast(error.message,true);}
});
$('#rr-clear').addEventListener('click',async()=>{try{await api('/api/radioreference/credentials',{method:'DELETE'});$('#rr-username').value='';$('#rr-password').value='';$('#rr-app-key').value='';toast('RadioReference credentials cleared');await refreshAll();}catch(error){toast(error.message,true);}});
$('#import-button').addEventListener('click', () => $('#import-profile').click());
function showChannelImportReport(report,title='Channel import'){
 let dialog=$('#channel-import-report');if(!dialog){dialog=document.createElement('dialog');dialog.id='channel-import-report';document.body.append(dialog);}
 dialog.replaceChildren();const heading=document.createElement('h2'),summary=document.createElement('p'),details=document.createElement('pre'),download=document.createElement('button'),close=document.createElement('button');
 heading.textContent=title;summary.textContent=`${report.acceptedRows||0} accepted · ${report.rejectedRows||0} rejected · ${report.disabledRows||0} disabled · receive only. Transmit offsets and power are ignored.`;
 details.textContent=(report.issues||[]).slice(0,30).map(issue=>`${issue.row?'Row '+issue.row+' · ':''}${issue.field}: ${issue.reason}`).join('\n')||'All supported rows accepted. Receive tone fields are metadata; monitoring uses carrier squelch.';
 details.style.whiteSpace='pre-wrap';details.style.maxHeight='45vh';details.style.overflow='auto';
 download.textContent='Save full row report';download.onclick=()=>{const url=URL.createObjectURL(new Blob([JSON.stringify(report,null,2)],{type:'application/json'})),a=document.createElement('a');a.href=url;a.download='GP-SDR-channel-report.json';a.click();setTimeout(()=>URL.revokeObjectURL(url),1000);};
 close.textContent='Close';close.onclick=()=>dialog.close();dialog.append(heading,summary,details,download,close);if(!dialog.open)dialog.showModal();
}
$('#import-profile').addEventListener('change', async event => {
  const files = [...event.target.files]; if (!files.length) return;
  let imported = 0;
  try {
    for (const file of files) {
      const isJSON = file.name.toLowerCase().endsWith('.json');
      const endpoint = isJSON ? '/api/profiles/import' : '/api/profiles/import-channels?filename=' + encodeURIComponent(file.name);
      const result=await api(endpoint,{method:'POST',headers:{'Content-Type':isJSON?'application/json':'text/csv'},body:await file.text()}); imported++;
      if(result.importReport)showChannelImportReport(result.importReport);
    }
    toast(imported === 1 ? (files[0].name.toLowerCase().endsWith('.json') ? 'Profile imported' : 'Channel list imported · recording and transcription enabled') : `${imported} channel banks imported`); await refreshAll();
  } catch(error){if(error.importReport)showChannelImportReport(error.importReport);toast(`${imported ? `${imported} imported · ` : ''}${error.message}`,true);} event.target.value='';
});
$('#refresh-hardware').addEventListener('click', async () => {
  try { await api('/api/devices/refresh',{method:'POST',body:'{}'}); toast('Hardware refreshed'); await refreshAll(); }
  catch(error){toast(error.message,true);}
});
$('#missing-components-ignore').addEventListener('click',()=>localStorage.setItem('gpsdr-ignored-components',$('#missing-components-dialog').dataset.signature||''));
$('#missing-components-dialog .dialog-close').addEventListener('click',()=>sessionStorage.setItem('gpsdr-dismissed-components',$('#missing-components-dialog').dataset.signature||''));
$('#missing-components-review').addEventListener('click',()=>{$('#missing-components-dialog').close();setView('hardware');});
$('#remote-form').addEventListener('submit',async event=>{event.preventDefault();try{await api('/api/remote-receivers',{method:'PUT',body:JSON.stringify({name:$('#remote-name').value.trim(),host:$('#remote-host').value.trim(),port:Number($('#remote-port').value),enabled:true})});toast('Remote receiver saved');$('#remote-host').value='';await refreshAll();}catch(error){toast(error.message,true);}});
$('#characterization-range-mode').addEventListener('change',updateCharacterizationRangeControls);
$('#characterization-use-calibration').addEventListener('change',updateCharacterizationGainControls);
$('#characterization-form').addEventListener('submit',async event=>{event.preventDefault();const deviceIDs=$$('#characterization-devices input:checked').map(input=>input.value),rangeMode=$('#characterization-range-mode').value,startMHz=rangeMode==='antenna'?Number($('#characterization-antenna-min').value):Number($('#characterization-start').value),endMHz=rangeMode==='antenna'?Number($('#characterization-antenna-max').value):Number($('#characterization-end').value);try{state.characterization=await api('/api/calibrations/characterization/start',{method:'POST',body:JSON.stringify({deviceIDs,name:`${$('#characterization-antenna').value.trim()||'Receiver'} comparison`,antennaLabel:$('#characterization-antenna').value.trim(),rangeMode,startHz:startMHz*1e6,endHz:endMHz*1e6,antennaMinimumHz:Number($('#characterization-antenna-min').value)*1e6,antennaMaximumHz:Number($('#characterization-antenna-max').value)*1e6,points:Number($('#characterization-points').value),dwellMilliseconds:Number($('#characterization-dwell').value),sampleRateHz:Number($('#characterization-rate').value)||0,useCalibration:$('#characterization-use-calibration').checked,gainDB:Number($('#characterization-gain').value),lnaGainDB:Number($('#characterization-lna').value),vgaGainDB:Number($('#characterization-vga').value),ampEnabled:$('#characterization-amp').checked})});toast('Receiver comparison started');renderCharacterization();}catch(error){toast(error.message,true);}});
$('#characterization-stop').addEventListener('click',async()=>{try{state.characterization=await api('/api/calibrations/characterization/stop',{method:'POST'});toast('Receiver comparison stopping');renderCharacterization();}catch(error){toast(error.message,true);}});
$('#characterization-export').addEventListener('click',()=>{window.location.href=`/api/calibrations/characterization/export${serverToken?`?token=${encodeURIComponent(serverToken)}`:''}`;});
$('#characterization-clear').addEventListener('click',async()=>{if(!await confirmAction({title:'Clear receiver comparison?',message:'Remove the saved receiver and antenna response measurements? Device calibration values are kept.',confirmLabel:'Clear results'}))return;try{state.characterization=await api('/api/calibrations/characterization',{method:'DELETE'});toast('Receiver comparison cleared');renderCharacterization();}catch(error){toast(error.message,true);}});
function updateMapperReceiverSelection(){
  const all=$('#mapper-all-receivers')?.checked||false,select=$('#mapper-device'),device=state.devices.find(d=>d.id===select?.value);
  if(select)select.disabled=all;
  const radios=all?state.devices.filter(d=>d.connected&&d.available):device?[device]:[];
  const rate=$('#mapper-rate'),limit=radios.length?Math.min(...radios.map(d=>d.sampleRateLimit||20e6)):20e6;
  for(const option of rate.options)option.disabled=Number(option.value)>limit||(Number(option.value)>0&&radios.some(d=>d.kind==='HackRF')&&Number(option.value)<8e6);
  if(rate.selectedOptions[0]?.disabled)rate.value='0';
  const note=$('#mapper-receiver-note');
  note.textContent=all?`${radios.length} receivers · each range is clamped to its hardware limits`:device?`${hardwareRangeText(device)}${device.healthWarning?' · Diagnostic warning; receive enabled':''}`:'No receiver selected. Refresh after connecting a radio.';
  note.classList.toggle('warning',!!device?.healthWarning&&!all);
  $('#mapper-refresh-receivers').disabled=!!state.status?.running||mapperActiveJobs().length>0;
	queueMapperAssignmentPreview();
}
function queueMapperAssignmentPreview(){
	const root=$('#mapper-assignment-preview'),all=$('#mapper-all-receivers')?.checked;
	if(!root)return;
	if(!all){root.replaceChildren();root.classList.add('hidden');return;}
	root.classList.remove('hidden');root.textContent='Calculating receiver assignments…';
	clearTimeout(mapperPreviewTimer);mapperPreviewTimer=setTimeout(()=>void refreshMapperAssignmentPreview(),180);
}
async function refreshMapperAssignmentPreview(){
	const root=$('#mapper-assignment-preview');if(!root||!$('#mapper-all-receivers')?.checked)return;
	const request=++mapperPreviewRequest,config={mode:mapperWorkflowValue(),startHz:Number($('#mapper-start').value)*1e6,endHz:Number($('#mapper-end').value)*1e6,stepHz:Number($('#mapper-step').value)*1000};
	if(!(config.stepHz>0&&config.endHz>=config.startHz)){root.textContent='Enter a valid range to preview assignments.';return;}
	try{const assignments=await api('/api/mapper/jobs/preview',{method:'POST',body:JSON.stringify({config})});if(request!==mapperPreviewRequest)return;root.innerHTML=assignments.length?`<strong>Receiver assignments</strong>${assignments.map(item=>`<span>${escapeHTML(item.deviceName||item.deviceID)} · ${formatFrequency(item.startHz)}–${formatFrequency(item.endHz)}${item.targets?` · ${item.targets.toLocaleString()} targets`:''}</span>`).join('')}`:'No connected receiver can cover this range.';}catch(error){if(request===mapperPreviewRequest)root.textContent=`Assignment preview unavailable: ${error.message}`;}
}
$('#mapper-device').addEventListener('change',updateMapperReceiverSelection);
$('#mapper-refresh-receivers').addEventListener('click',async()=>{const button=$('#mapper-refresh-receivers');button.disabled=true;try{state.devices=await api('/api/devices/refresh',{method:'POST'});await refreshAll();toast('Receivers refreshed');}catch(error){toast(error.message,true);}finally{updateMapperReceiverSelection();}});
$('#mapper-band-preset').addEventListener('change',event=>{
  const value=event.target.value;if(!value)return;
  const device=state.devices.find(d=>d.id===$('#mapper-device').value);
  const limits=value==='full'?[(device?.frequencyMinimumHz||10e6)/1e6,(device?.frequencyMaximumHz||6e9)/1e6]:value.split(',').map(Number);
  $('#mapper-start').value=limits[0];$('#mapper-end').value=limits[1];
  if(value==='88,108'){$('#mapper-step').value='100';$('#mapper-mode').value='wfm';}
  else{$('#mapper-mode').value='auto';$('#mapper-step').value='12.5';}
  toast('Range applied');
});
function collectMapperJob(){const workflow=mapperWorkflowValue(),start=Number($('#mapper-start').value)*1e6,end=Number($('#mapper-end').value)*1e6,allReceivers=$('#mapper-all-receivers')?.checked||false,deviceID=$('#mapper-device').value||state.devices.find(device=>device.connected&&device.available)?.id||'',step=Number($('#mapper-step').value)*1000,dwell=mapperDwellMilliseconds(),includeLocation=$('#mapper-location').checked;
  const latitude=$('#mapper-latitude').value===''?null:Number($('#mapper-latitude').value),longitude=$('#mapper-longitude').value===''?null:Number($('#mapper-longitude').value);
  const decipherListenSeconds=Math.round(Number($('#mapper-listen-value').value)*Number($('#mapper-listen-unit').value));
	const scheduleEnabled=$('#mapper-schedule-enabled').checked,discoveryDurationSeconds=Math.round(Number($('#mapper-schedule-discovery-value').value)*Number($('#mapper-schedule-discovery-unit').value)),identifyDurationSeconds=Math.round(Number($('#mapper-schedule-identify-value').value)*Number($('#mapper-schedule-identify-unit').value));
  if(workflow==='decipher'&&(decipherListenSeconds<5||decipherListenSeconds>7*86400))throw new Error('Choose 5 seconds to 7 days per channel');
	if(!deviceID)throw new Error('Select a receiver or connect one before starting'); if(workflow!=='decipher'&&(!Number.isFinite(start)||!Number.isFinite(end)||end<start||step<=0))throw new Error('Enter a valid mapping range');if(workflow!=='decipher'&&(dwell<100||dwell>7*86400000))throw new Error('Choose 0.1 seconds to 7 days per channel'); if(includeLocation&&(!Number.isFinite(latitude)||!Number.isFinite(longitude)))throw new Error('Add a valid location or turn location tagging off');
	return {id:$('#mapper-job-id').value,name:$('#mapper-job-name').value.trim(),config:{mode:workflow,preferredMode:$('#mapper-mode').value,preferredDecoder:$('#mapper-decoder').value,deviceID,useAllReceivers:allReceivers,startHz:start,endHz:end,stepHz:step,dwellMilliseconds:dwell,sampleRateHz:Number($('#mapper-rate').value)||0,concurrentChannels:Number($('#mapper-concurrent').value)||0,gainMode:$('#mapper-gain-mode').value,gainDB:Number($('#mapper-gain').value),lnaGainDB:Number($('#mapper-lna').value),vgaGainDB:Number($('#mapper-vga').value),ampMode:$('#mapper-amp-mode').value,sensitivity:$('#mapper-sensitivity').value,noiseMarginDB:Number($('#mapper-noise-margin').value),decipherListenSeconds,identifyMinimumHits:Number($('#mapper-identify-min-hits').value)||1,identifyHitSource:$('#mapper-identify-hit-source').value,identifyMinimumOccupancy:Number($('#mapper-identify-occupancy').value)||0,identifySeenWithinHours:Number($('#mapper-identify-age').value)||0,identifyMaximumChannels:Number($('#mapper-identify-limit').value)||0,identifyOrder:$('#mapper-identify-order').value,capturePolicy:$('#mapper-capture-policy').value,rejectedIQPolicy:$('#mapper-rejected-iq').value,transcribe:$('#mapper-transcribe').checked,analysisPolicy:$('#mapper-analysis-policy').value,scheduleEnabled,discoveryDurationSeconds,identifyDurationSeconds,scheduleRepeat:$('#mapper-schedule-repeat').checked,includeLocation,locationPrecision:$('#mapper-location-precision').value,locationLabel:$('#mapper-location-label').value.trim(),systemID:$('#mapper-system-id').value.trim(),siteID:$('#mapper-site-id').value.trim(),latitude,longitude}};
}
async function saveMapperJob(start=false){try{const draft=collectMapperJob();if(start&&draft.config.useAllReceivers){state.mapper=await api('/api/mapper/jobs/start-all',{method:'POST',body:JSON.stringify(draft)});toast(`${draft.name||'Mapper'} started on all connected receivers`);await refreshAll();return null;}const job=await api('/api/mapper/jobs',{method:'POST',body:JSON.stringify(draft)});$('#mapper-job-id').value=job.id;if(start){state.mapper=await api('/api/mapper/jobs/start',{method:'POST',body:JSON.stringify({id:job.id})});toast(`${job.name} started`);}else toast(`${job.name} saved`);await refreshAll();return job;}catch(error){toast(error.message,true);return null;}}
function loadMapperJob(job,duplicate=false){const config=job?.config||{},suffix=duplicate?' copy':'';$('#mapper-job-id').value=duplicate?'':job?.id||'';$('#mapper-job-name').value=(job?.name||'')+suffix;if(config.deviceID)$('#mapper-device').value=config.deviceID;$('#mapper-all-receivers').checked=!!config.useAllReceivers;updateMapperReceiverSelection();setMapperWorkflow(config.mode||'adaptive');$('#mapper-mode').value=config.preferredMode||'auto';$('#mapper-decoder').value=config.preferredDecoder||'auto';if(config.startHz)$('#mapper-start').value=config.startHz/1e6;if(config.endHz)$('#mapper-end').value=config.endHz/1e6;if(config.stepHz)$('#mapper-step').value=config.stepHz/1000;setMapperDwellInput(config.dwellMilliseconds||500);$('#mapper-rate').value=String(config.sampleRateHz||0);$('#mapper-concurrent').value=String(config.concurrentChannels||0);$('#mapper-gain-mode').value=config.gainMode||'auto';$('#mapper-gain').value=String(config.gainDB??20);$('#mapper-lna').value=String(config.lnaGainDB??16);$('#mapper-vga').value=String(config.vgaGainDB??16);$('#mapper-amp-mode').value=config.ampMode||'auto';$('#mapper-sensitivity').value=config.sensitivity||'auto';$('#mapper-noise-margin').value=String(config.noiseMarginDB||6);setMapperListenInput(config.decipherListenSeconds||60);$('#mapper-identify-min-hits').value=String(config.identifyMinimumHits||2);$('#mapper-identify-hit-source').value=config.identifyHitSource||'discovery';$('#mapper-identify-occupancy').value=String(config.identifyMinimumOccupancy??.1);$('#mapper-identify-age').value=String(config.identifySeenWithinHours??168);$('#mapper-identify-limit').value=String(config.identifyMaximumChannels??50);$('#mapper-identify-order').value=config.identifyOrder||'hits';$('#mapper-capture-policy').value=config.capturePolicy||'channel';$('#mapper-rejected-iq').value=config.rejectedIQPolicy||'delete';$('#mapper-transcribe').checked=!!config.transcribe;$('#mapper-analysis-policy').value=config.analysisPolicy||'live';$('#mapper-schedule-enabled').checked=!!config.scheduleEnabled;$('#mapper-schedule-discovery-value').value=Math.max(1,(config.discoveryDurationSeconds||1800)/60);$('#mapper-schedule-discovery-unit').value='60';$('#mapper-schedule-identify-value').value=Math.max(1,(config.identifyDurationSeconds||1800)/60);$('#mapper-schedule-identify-unit').value='60';$('#mapper-schedule-repeat').checked=!!config.scheduleRepeat;$('#mapper-location').checked=!!config.includeLocation;$('#mapper-location-precision').value=config.locationPrecision||'approximate';$('#mapper-location-label').value=config.locationLabel||'';$('#mapper-system-id').value=config.systemID||'';$('#mapper-site-id').value=config.siteID||'';$('#mapper-latitude').value=config.latitude??'';$('#mapper-longitude').value=config.longitude??'';updateMapperScheduleControls();updateMapperWorkflow();$('#mapper-job-name').focus();}
function resetMapperJob(){loadMapperJob({config:{mode:'adaptive',preferredDecoder:'auto',startHz:10e6,endHz:6e9,stepHz:12500,dwellMilliseconds:500,decipherListenSeconds:60,sampleRateHz:0,concurrentChannels:0,gainMode:'auto',lnaGainDB:16,vgaGainDB:16,ampMode:'auto',sensitivity:'auto',noiseMarginDB:6,identifyMinimumHits:2,identifyHitSource:'discovery',identifyMinimumOccupancy:.1,identifySeenWithinHours:168,identifyMaximumChannels:50,identifyOrder:'hits',transcribe:true}},false);$('#mapper-job-id').value='';$('#mapper-all-receivers').checked=false;updateMapperReceiverSelection();}
$('#mapper-form').addEventListener('submit',async event=>{event.preventDefault();await saveMapperJob(true);});
$('#analyzer-form').addEventListener('submit',async event=>{event.preventDefault();try{await startSpectrumAnalyzer();}catch(error){toast(error.message,true);}});
for(const id of ['analyzer-device','analyzer-all','analyzer-full-range'])$('#'+id).addEventListener('change',()=>{updateAnalyzerRange();renderSpectrumAnalyzer();});
$('#analyzer-stop').addEventListener('click',async()=>{try{analyzerStatus=await api('/api/spectrum-analyzer/stop',{method:'POST',body:'{}'});renderSpectrumAnalyzer();toast('Spectrum sweep stopped');}catch(error){toast(error.message,true);}});
$('#analyzer-save').addEventListener('click',saveAnalyzerCSV);
$('#analyzer-clear').addEventListener('click',async()=>{analyzerStatus=await api('/api/spectrum-analyzer/clear',{method:'POST',body:'{}'});renderSpectrumAnalyzer();toast('Spectrum cleared');});
$('#analyzer-reset-view').addEventListener('click',()=>{analyzerView={startHz:analyzerStatus.startHz,endHz:analyzerStatus.endHz};renderSpectrumAnalyzer();});
$('#analyzer-graphs').addEventListener('wheel',event=>{if(!analyzerStatus.binsDBFS?.length)return;event.preventDefault();const range=analyzerVisibleRange(),span=range.endHz-range.startHz,rect=event.currentTarget.getBoundingClientRect(),ratio=Math.max(0,Math.min(1,(event.clientX-rect.left)/rect.width)),anchor=range.startHz+span*ratio,newSpan=Math.max((analyzerStatus.endHz-analyzerStatus.startHz)/32768,Math.min(analyzerStatus.endHz-analyzerStatus.startHz,span*(event.deltaY>0?1.35:.72)));let start=anchor-newSpan*ratio;start=Math.max(analyzerStatus.startHz,Math.min(analyzerStatus.endHz-newSpan,start));analyzerView={startHz:start,endHz:start+newSpan};renderSpectrumAnalyzer();},{passive:false});
let analyzerDrag=null;$('#analyzer-graphs').addEventListener('pointerdown',event=>{const range=analyzerVisibleRange();analyzerDrag={x:event.clientX,startHz:range.startHz,endHz:range.endHz};event.currentTarget.setPointerCapture(event.pointerId);});$('#analyzer-graphs').addEventListener('pointermove',event=>{const range=analyzerVisibleRange(),rect=event.currentTarget.getBoundingClientRect(),ratio=Math.max(0,Math.min(1,(event.clientX-rect.left)/rect.width)),frequency=range.startHz+(range.endHz-range.startHz)*ratio,index=Math.round((frequency-analyzerStatus.startHz)/(analyzerStatus.endHz-analyzerStatus.startHz)*Math.max(0,(analyzerStatus.binsDBFS?.length||1)-1)),level=analyzerStatus.binsDBFS?.[index];$('#analyzer-hover').textContent=`${formatFrequency(frequency)}${Number.isFinite(level)?` · ${Number(level).toFixed(1)} dBFS`:''}`;if(analyzerDrag){const span=analyzerDrag.endHz-analyzerDrag.startHz,shift=-(event.clientX-analyzerDrag.x)/Math.max(1,rect.width)*span;let start=Math.max(analyzerStatus.startHz,Math.min(analyzerStatus.endHz-span,analyzerDrag.startHz+shift));analyzerView={startHz:start,endHz:start+span};renderSpectrumAnalyzer();}});for(const type of ['pointerup','pointercancel','pointerleave'])$('#analyzer-graphs').addEventListener(type,()=>{analyzerDrag=null;});
$('#mapper-all-receivers').addEventListener('change',updateMapperReceiverSelection);updateMapperReceiverSelection();
for(const id of ['mapper-start','mapper-end','mapper-step'])$('#'+id).addEventListener('input',queueMapperAssignmentPreview);
$('#mapper-schedule-enabled').addEventListener('change',updateMapperScheduleControls);updateMapperScheduleControls();
$('#mapper-analysis-run').addEventListener('click',async()=>{try{const concurrency=Number($('#analysis-concurrency')?.value||0);state.analysisStatus=await api('/api/analysis/start',{method:'POST',body:JSON.stringify({concurrency})});toast(state.analysisStatus.pending?`Deferred compute started · ${state.analysisStatus.concurrency||1} parallel`:'No captures are waiting');await refreshAll();}catch(error){toast(error.message,true);}});
$('#mapper-analysis-stop').addEventListener('click',async()=>{try{state.analysisStatus=await api('/api/analysis/stop',{method:'POST',body:'{}'});toast('Deferred compute stopping');await refreshAll();}catch(error){toast(error.message,true);}});
$('#analysis-retry-selected').addEventListener('click',()=>retryRecoverySelection('analysis'));
$('#transcription-retry-selected').addEventListener('click',()=>retryRecoverySelection('transcription'));
$('#analysis-run').addEventListener('click',()=>$('#mapper-analysis-run').click());
$('#analysis-stop').addEventListener('click',()=>$('#mapper-analysis-stop').click());
$('#analysis-clear-log').addEventListener('click',()=>{analysisLogFloor=(state.analysisStatus?.log||[]).length;renderDeferredAnalysis();toast('Analysis log view cleared');});
$('#analysis-concurrency').value=localStorage.getItem('gpsdr-analysis-concurrency')||'0';$('#analysis-concurrency').addEventListener('change',event=>localStorage.setItem('gpsdr-analysis-concurrency',event.target.value));
$('#mapper-mode').addEventListener('change',event=>{const decoder=decoderForSelectedMode(event.target.value);if(decoder)$('#mapper-decoder').value=decoder;});
$('#mapper-save-job').addEventListener('click',()=>saveMapperJob(false));
$('#mapper-new-job').addEventListener('click',resetMapperJob);
$('#mapper-import-jobs').addEventListener('click',()=>$('#mapper-job-files').click());
$('#mapper-job-files').addEventListener('change',async event=>{let imported=0;try{for(const file of event.target.files){const job=JSON.parse(await file.text());job.id='';job.state='idle';job.progress={};await api('/api/mapper/jobs',{method:'POST',body:JSON.stringify(job)});imported++;}toast(`${imported} Mapper ${imported===1?'job':'jobs'} imported`);await refreshAll();}catch(error){if(error.importReport)showChannelImportReport(error.importReport);toast(`${imported?`${imported} imported · `:''}${error.message}`,true);}event.target.value='';});
$('#mapper-stop-button').addEventListener('click',async()=>{try{state.mapper=await api('/api/mapper/jobs/stop-all',{method:'POST',body:'{}'});toast('All Mapper jobs stopping');await refreshAll();}catch(error){toast(error.message,true);}});
$('#mapper-job-grid').addEventListener('click',async event=>{const button=event.target.closest('[data-job-action]'),card=event.target.closest('[data-job-id]');if(!button||!card)return;const job=state.mapper?.jobs?.find(item=>item.id===card.dataset.jobId);if(!job)return;try{if(button.dataset.jobAction==='edit'){loadMapperJob(job);return;}if(button.dataset.jobAction==='duplicate'){loadMapperJob(job,true);return;}if(button.dataset.jobAction==='export'){window.location.href=`/api/mapper/jobs/export?id=${encodeURIComponent(job.id)}${serverToken?`&token=${encodeURIComponent(serverToken)}`:''}`;return;}if(button.dataset.jobAction==='delete'){if(!await confirmAction({title:'Delete Mapper job?',message:`Delete ${job.name}? Its saved settings will be removed; mapped results are kept.`,confirmLabel:'Delete job'}))return;state.mapper=await api(`/api/mapper/jobs?id=${encodeURIComponent(job.id)}`,{method:'DELETE'});toast('Mapper job deleted');}if(button.dataset.jobAction==='start'){state.mapper=await api('/api/mapper/jobs/start',{method:'POST',body:JSON.stringify({id:job.id})});toast(`${job.name} started`);}if(button.dataset.jobAction==='stop'){state.mapper=await api('/api/mapper/jobs/stop',{method:'POST',body:JSON.stringify({id:job.id})});toast(`${job.name} stopping`);}await refreshAll();}catch(error){toast(error.message,true);}});
for(const id of ['mapper-filter-job','mapper-filter-device','mapper-filter-type','mapper-filter-state','mapper-sort','mapper-filter-search','mapper-filter-repeated'])$('#'+id).addEventListener(id==='mapper-filter-search'?'input':'change',refreshMapperFilters);
$('#mapper-filter-reset').addEventListener('click',()=>{for(const id of ['mapper-filter-job','mapper-filter-device','mapper-filter-type','mapper-filter-state'])$('#'+id).value='';$('#mapper-sort').value='recent';$('#mapper-filter-search').value='';$('#mapper-filter-repeated').checked=false;void refreshMapperRecords(true);toast('Mapper filters reset');});
$('#mapper-results-toggle').addEventListener('click',()=>setMapperResultsCollapsed(!mapperResultsCollapsed));
$('#mapper-clear').addEventListener('click',async()=>{if(!await confirmAction({title:'Clear Mapper results?',message:'Remove every recorded Mapper frequency and its activity history? Saved jobs and settings are kept.',confirmLabel:'Clear results'}))return;try{state.mapper=await api('/api/mapper/clear',{method:'POST',body:'{}'});renderMapper();toast('Mapper results cleared');}catch(error){toast(error.message,true);}});
$('#mapper-save').addEventListener('click',async()=>{try{const result=await api('/api/mapper/save',{method:'POST',body:'{}'});toast(`${result.rows} rows saved · ${result.path}`);}catch(error){toast(error.message,true);}});
$('#mapper-download').addEventListener('click',()=>{window.location.href=`/api/mapper/export.csv${serverToken?`?token=${encodeURIComponent(serverToken)}`:''}`;});
const mapperChirpButton=document.createElement('button');mapperChirpButton.id='mapper-download-chirp';mapperChirpButton.type='button';mapperChirpButton.title='Export only verified Mapper identities as receive-only CHIRP memories';mapperChirpButton.textContent='CHIRP list';$('#mapper-download').after(mapperChirpButton);
$('#mapper-download-chirp').addEventListener('click',async()=>{try{
 const preview=await api('/api/mapper/chirp-preview');
 const details=preview.excluded.map(item=>`${formatFrequency(item.frequencyHz)}: ${item.reason}`).join('\n');
 showChannelImportReport({totalRows:preview.verified,acceptedRows:preview.exportable,rejectedRows:preview.excluded.length,receiveOnly:true,issues:preview.excluded.map(item=>({field:formatFrequency(item.frequencyHz),reason:item.reason}))},'CHIRP export');
 if(preview.exportable)window.location.href=`/api/mapper/export-chirp.csv${serverToken?`?token=${encodeURIComponent(serverToken)}`:''}`;
 }catch(error){toast(error.message,true);}});
$('#mapper-sheet-form').addEventListener('submit',async event=>{event.preventDefault();try{state.mapper=await api('/api/mapper',{method:'PUT',body:JSON.stringify({...(state.mapper?.config||{}),sheetURL:$('#mapper-sheet-url').value.trim(),webhookURL:$('#mapper-webhook').value.trim(),contributor:$('#mapper-contributor').value.trim()||'GP-SDR',secret:$('#mapper-secret').value,autoUpload:$('#mapper-auto-upload').checked,uploadVerifiedOnly:$('#mapper-upload-verified').checked})});renderMapper();toast('Additions Queue settings saved');}catch(error){toast(error.message,true);}});
$('#mapper-body').addEventListener('click',async event=>{const confirm=event.target.closest('.mapper-confirm-sample');if(confirm){const record=(state.mapper?.records||[]).find(item=>item.id===confirm.dataset.recordId);if(record)confirmMapperSample(record);return;}const button=event.target.closest('.mapper-send-one');if(button){button.disabled=true;try{state.mapper=await api('/api/mapper/upload-one',{method:'POST',body:JSON.stringify({frequencyHz:Number(button.dataset.frequencyHz),recordID:button.dataset.recordId||''})});renderMapper();if(state.mapper.lastError)toast(state.mapper.lastError,true);else toast('Observation added to Additions Queue');}catch(error){toast(error.message,true);button.disabled=false;}return;}const row=event.target.closest('.mapper-result-row');if(!row)return;const key=row.dataset.mapperFrequency;if(expandedMapperFrequencies.has(key))expandedMapperFrequencies.delete(key);else expandedMapperFrequencies.add(key);row.classList.toggle('expanded');row.querySelector('.mapper-frequency-button')?.setAttribute('aria-expanded',String(expandedMapperFrequencies.has(key)));$('#mapper-body').querySelector(`[data-mapper-detail="${CSS.escape(key)}"]`)?.classList.toggle('hidden',!expandedMapperFrequencies.has(key));});
$('#mapper-script-download').addEventListener('click',()=>{window.location.href=`/api/mapper/apps-script.gs${serverToken?`?token=${encodeURIComponent(serverToken)}`:''}`;});
$('#mapper-upload-now').addEventListener('click',async()=>{try{state.mapper=await api('/api/mapper/upload',{method:'POST',body:'{}'});renderMapper();if(state.mapper.lastError)toast(state.mapper.lastError,true);else toast('New Mapper activity uploaded');}catch(error){toast(error.message,true);}});
$('#mapper-workflow').addEventListener('change',()=>{applyMapperWorkflowDefaults();updateMapperWorkflow();});
$('#mapper-gain-mode').addEventListener('change',updateMapperGainControls);
$('#mapper-sensitivity').addEventListener('change',updateMapperGainControls);
$('#mapper-current-location').addEventListener('click',()=>{const button=$('#mapper-current-location'),native=window.webkit?.messageHandlers?.gpsdrNative,nativeLocation=window.gpsdrNativeCapabilities?.includes('location');if(button.dataset.locationSettings==='true'&&nativeLocation){native.postMessage({action:'openLocationSettings'});return;}button.textContent='Locating…';button.dataset.locationSettings='';if(nativeLocation){native.postMessage({action:'requestLocation'});return;}if(!navigator.geolocation)return mapperLocationError('Location is unavailable on this device');navigator.geolocation.getCurrentPosition(position=>setMapperLocation(position.coords.latitude,position.coords.longitude),error=>mapperLocationError(error.message||'Could not read location'),{enableHighAccuracy:false,timeout:10000,maximumAge:300000});});
$('#range-sync-form').addEventListener('submit', async event => {
  event.preventDefault();
  const config = {sheetURL:$('#range-sync-url').value.trim(),intervalMinutes:Number($('#range-sync-interval').value),enabled:$('#range-sync-enabled').checked};
  try { state.rangeSync = await api('/api/range-sync',{method:'PUT',body:JSON.stringify(config)}); renderRangeSync(); toast('Range sync saved'); setTimeout(refreshAll,800); }
  catch(error){toast(error.message,true);}
});
$('#range-sync-now').addEventListener('click', async () => {
  try { state.rangeSync = await api('/api/range-sync/now',{method:'POST',body:'{}'}); renderRangeSync(); if(state.rangeSync.lastError) toast(state.rangeSync.lastError,true); else { toast('Ranges updated'); await refreshAll(); } }
  catch(error){toast(error.message,true);}
});
$('#mute-all').addEventListener('click', async () => {
  const mute = state.mixer.some(item=>!item.muted); await Promise.all(state.mixer.map(item=>api('/api/mixer',{method:'POST',body:JSON.stringify({id:item.id,muted:mute})}))); refreshAll();
});
$('#master-mute').addEventListener('click',()=>{masterAudio.muted=!masterAudio.muted;applyMasterAudio();toast(masterAudio.muted?'GP-SDR audio muted':'GP-SDR audio unmuted');});
$('#master-volume').addEventListener('input',event=>{masterAudio.volume=Number(event.currentTarget.value);masterAudio.muted=false;applyMasterAudio();});
document.addEventListener('change', async event => {
	if(['live-radio-device','tuner-device','band-device','mapper-device'].includes(event.target.id))updateReceiverCapabilityControls();
	const order=event.target.closest('#p25-order');if(order){state.p25Order=order.value;localStorage.setItem('gpsdr-p25-order',order.value);renderDecoders();return;}

	const volume=event.target.closest('.mixer-volume'),pan=event.target.closest('.mixer-pan');if(!volume&&!pan)return;const slider=volume||pan,row=slider.closest('[data-mixer-id]');
	try{await api('/api/mixer',{method:'POST',body:JSON.stringify({id:row.dataset.mixerId,...(volume?{volume:Number(slider.value)}:{pan:Number(slider.value)})})});await refreshAll();}catch(error){toast(error.message,true);}
});

$('#add-range').addEventListener('click',()=>{state.editingProfile.ranges.push({id:crypto.randomUUID(),name:'New range',startHz:144e6,endHz:148e6,stepHz:12500,dwellMilliseconds:180,preferredMode:'auto',decoder:null,enabled:true});renderEditorRows();});
$('#add-channel').addEventListener('click',()=>{$('#editor-channel-search').value='';editorChannelOffset=Math.floor(state.editingProfile.channels.length/50)*50;state.editingProfile.channels.push({id:crypto.randomUUID(),name:'New channel',frequencyHz:462.55e6,bandwidthHz:12500,mode:'nfm',decoder:null,enabled:true,priority:5});renderEditorRows();});
$('#profile-dialog').addEventListener('change',event=>{if(!event.target.matches('[data-key="mode"],[data-key="preferredMode"]'))return;const row=event.target.closest('.editor-row'),decoder=row?.querySelector('[data-key="decoder"]'),suggested=decoderForSelectedMode(event.target.value);if(decoder&&suggested)decoder.value=suggested;});
$('#add-assignment').addEventListener('click',()=>{state.editingProfile.deviceAssignments.push({id:crypto.randomUUID(),deviceID:null,role:'automatic',target:null});renderEditorRows();});
$('#add-p25').addEventListener('click',()=>{state.editingProfile.p25Systems.push({id:crypto.randomUUID(),name:'P25 system',controlChannelsHz:[],nac:'',wacn:'',systemID:'',tdmaControl:false,talkgroups:[],enabled:true});renderEditorRows();});
$('#profile-dialog').addEventListener('click',event=>{
  const remove=event.target.closest('.remove-row');if(!remove)return;const row=remove.closest('.editor-row');
  for(const key of ['ranges','channels','deviceAssignments','p25Systems']){const index=state.editingProfile[key].findIndex(item=>item.id===row.dataset.id);if(index>=0){state.editingProfile[key].splice(index,1);break;}}renderEditorRows();
});
$('#profile-form').addEventListener('submit',async event=>{
  if(event.submitter?.value==='cancel')return;event.preventDefault();
  try{const profile=collectEditor();await api('/api/profiles',{method:'POST',body:JSON.stringify(profile)});$('#profile-dialog').close();toast('Profile saved');await refreshAll();}
  catch(error){toast(error.message,true);}
});

window.addEventListener('resize',()=>{drawSpectrum();drawWaterfall();});
let fpvStatus=null,fpvFrameTimer=null;
function renderFPV(){
	const compatible=state.devices.filter(device=>device.connected&&device.available&&device.kind!=='RTL-TCP'&&device.driver!=='Android USB'),$device=$('#fpv-device'),selected=$device.value;
	$device.innerHTML=compatible.map(device=>`<option value="${escapeHTML(device.id)}">${escapeHTML(receiverLabel(device))}</option>`).join('')||'<option value="">No compatible receiver</option>';
	if(compatible.some(device=>device.id===selected))$device.value=selected;
	updateFPVControls();
	const running=!!fpvStatus?.running,hasFrame=!!fpvStatus?.frameUpdated;
	$('#fpv-state').textContent=running?'Receiving':fpvStatus?.lastError?'Stopped':'Idle';$('#fpv-state').className=`chip ${running?'ready':''}`;
	$('#fpv-detail').textContent=fpvStatus?.lastError||(!fpvStatus?.backendReady?(fpvStatus?.note||'FPV backend unavailable'):hasFrame?`Frame updated ${new Date(fpvStatus.frameUpdated).toLocaleTimeString()} · ${formatBytes(fpvStatus.frameBytes)}`:running?'Waiting for video synchronization':'Waiting for decoded frames');
	$('#fpv-form button[type="submit"]').disabled=running||!compatible.length||!fpvStatus?.backendReady;$('#fpv-stop').disabled=!running;
	if(hasFrame){const suffix=serverToken?`&token=${encodeURIComponent(serverToken)}`:'';$('#fpv-frame').src=`/api/fpv/frame?t=${Date.now()}${suffix}`;$('#fpv-screen').classList.add('live');}
}
function updateFPVControls(){const device=state.devices.find(item=>item.id===$('#fpv-device')?.value),hackrf=device?.kind==='HackRF';$$('.fpv-hackrf-only').forEach(item=>item.classList.toggle('capability-hidden',!hackrf));for(const id of ['fpv-lna','fpv-vga','fpv-amp'])if($('#'+id))$('#'+id).disabled=!hackrf;const frequency=Number($('#fpv-frequency')?.value)*1e6,inside=!device||(!device.frequencyMinimumHz||frequency>=device.frequencyMinimumHz)&&(!device.frequencyMaximumHz||frequency<=device.frequencyMaximumHz);$('#fpv-frequency')?.classList.toggle('invalid',!inside);}
$('#fpv-device').addEventListener('change',updateFPVControls);$('#fpv-frequency').addEventListener('input',updateFPVControls);
async function refreshFPV(){try{fpvStatus=await api('/api/fpv');renderFPV();}catch(error){$('#fpv-detail').textContent=error.message;}}
$('#fpv-channel').addEventListener('change',event=>{if(event.target.value)$('#fpv-frequency').value=event.target.value;});
$('#fpv-form').addEventListener('submit',async event=>{event.preventDefault();try{fpvStatus=await api('/api/fpv/start',{method:'POST',body:JSON.stringify({deviceID:$('#fpv-device').value,frequencyHz:Number($('#fpv-frequency').value)*1e6,sampleRateHz:Number($('#fpv-rate').value),standard:$('#fpv-standard').value,gainDB:Number($('#fpv-gain').value),lnaGainDB:Number($('#fpv-lna').value),vgaGainDB:Number($('#fpv-vga').value),ampEnabled:$('#fpv-amp').checked,dcRemoval:$('#fpv-dc').checked})});renderFPV();toast('FPV receiver started');}catch(error){toast(error.message,true);await refreshFPV();}});
$('#fpv-stop').addEventListener('click',async()=>{try{fpvStatus=await api('/api/fpv/stop',{method:'POST',body:'{}'});renderFPV();toast('FPV receiver stopped');}catch(error){toast(error.message,true);}});
$('#fpv-fullscreen').addEventListener('click',()=>$('#fpv-screen').requestFullscreen?.());
fpvFrameTimer=setInterval(()=>{if(!document.hidden&&state.view==='fpv')refreshFPV();},250);
const decoderHash = location.hash.match(/^#decoder\/(.+)$/);
const savedView = localStorage.getItem('gpsdr-last-view');
if (location.hash==='#field-collection') {state.mapperPage='overview';setView('mapper');}
else if (decoderHash) { state.selectedDecoderID = decodeURIComponent(decoderHash[1]); setView('decoders'); }
else setView(savedView || 'live');
$('#storage-policy-form').addEventListener('submit',async event=>{event.preventDefault();const gb=1024**3,mb=1024**2;try{const storage=await api('/api/storage/policy',{method:'PUT',body:JSON.stringify({autoCleanup:$('#storage-auto-cleanup').checked,autoRemoveQuarantine:$('#storage-auto-remove-rejected').checked,quarantineRetentionHours:Number($('#storage-rejected-hours').value),maxCaptureDays:Number($('#storage-max-days').value),recordingCapBytes:Math.round(Number($('#storage-recording-cap').value)*gb),iqCapBytes:Math.round(Number($('#storage-iq-cap').value)*gb),captureJournalCapBytes:Math.round(Number($('#storage-capture-journal-cap').value)*mb)})});state.status.storage=storage;renderStatus();toast('Storage limits saved');}catch(error){toast(error.message,true);}});
$('#storage-clean-now').addEventListener('click',async()=>{if(!await confirmAction({title:'Clean eligible stored data?',message:'Apply the saved limits to recordings, IQ evidence, and the raw capture diagnostic journal. Mapper results, event history, transcripts, profiles, calibration, and channel data will be kept.',confirmLabel:'Clean eligible data'}))return;try{$('#storage-clean-now').disabled=true;const storage=await api('/api/storage/cleanup',{method:'POST'});state.status.storage=storage;renderStatus();const cleanup=storage.lastCleanup||{},journal=Number(cleanup.captureIntervalsRemoved||0);toast(`Cleanup complete · ${formatBytes(cleanup.bytesFreed||0)} freed${journal?` · ${journal.toLocaleString()} journal records trimmed`:''}`);}catch(error){toast(error.message,true);$('#storage-clean-now').disabled=false;}});
$('#app-update-button').addEventListener('click',async()=>{const native=window.webkit?.messageHandlers?.gpsdrNative,nativeUpdater=window.gpsdrNativeCapabilities?.includes('appUpdater');if(!native||!nativeUpdater){window.open('https://github.com/DragonKeeperAlex/GP-SDR/releases/latest','_blank','noopener');return;}if(state.appUpdate?.state==='available'){if(!await confirmAction({title:`Install GP-SDR ${state.appUpdate.version}?`,message:'Active receiver, Mapper, and analysis jobs will stop. The verified app will replace this copy and restart; all GP-SDR data remains in place.',confirmLabel:'Install and restart'}))return;await Promise.allSettled([api('/api/control/stop',{method:'POST',body:'{}'}),api('/api/mapper/jobs/stop-all',{method:'POST',body:'{}'}),api('/api/analysis/stop',{method:'POST',body:'{}'})]);native.postMessage({action:'installUpdate'});return;}native.postMessage({action:'checkForUpdates',currentVersion:state.status?.version||''});});
$('#app-update-auto').checked=localStorage.getItem('gpsdr-update-auto')!=='false';$('#app-update-auto').addEventListener('change',event=>localStorage.setItem('gpsdr-update-auto',String(event.target.checked)));
$('#compute-mode').addEventListener('change',async event=>{const control=event.target;control.disabled=true;try{state.localAI=await api('/api/local-ai/compute',{method:'PUT',body:JSON.stringify({mode:control.value})});renderLocalAI();toast('Compute mode saved');}catch(error){control.value=state.localAI?.config?.computeMode||'local';renderLocalAI();toast(error.message,true);}finally{control.disabled=false;}});
$('#local-ai-form').addEventListener('submit',async event=>{event.preventDefault();try{state.localAI=await api('/api/local-ai',{method:'PUT',body:JSON.stringify({...state.localAI?.config,profile:$('#local-ai-profile').value,model:$('#local-ai-model').value.trim(),contextLength:Number($('#local-ai-context').value),endpoint:$('#local-ai-endpoint').value.trim(),minimumConfidence:Number($('#local-ai-confidence').value)})});renderLocalAI();toast(state.localAI.state==='ready'?'Local model analysis ready':'Local model settings saved');}catch(error){toast(error.message,true);}});
$('#local-ai-benchmark').addEventListener('click',async()=>{try{const models=[...$('#local-ai-benchmark-models').selectedOptions].map(option=>option.value);state.localAIBenchmark=await api('/api/local-ai/benchmark',{method:'POST',body:JSON.stringify({models})});renderLocalAI();toast('Model benchmark started');}catch(error){toast(error.message,true);}});
$('#learning-form').addEventListener('submit',async event=>{if(event.submitter?.value!=='confirm')return;event.preventDefault();try{const frequencyHz=Number($('#learning-frequency').value),body={modulation:$('#learning-modulation').value.trim(),protocol:$('#learning-protocol').value.trim(),notes:$('#learning-notes').value.trim()};if(frequencyHz>0)await api('/api/mapper/confirm',{method:'POST',body:JSON.stringify({...body,frequencyHz,recordID:$('#learning-dialog').dataset.mapperRecordId||''})});else await api('/api/local-ai/learning',{method:'POST',body:JSON.stringify({...body,eventID:$('#learning-event-id').value,retainCaptures:$('#learning-retain').checked})});$('#learning-dialog').close();$('#learning-frequency').value='';toast('Confirmed sample added to local learning');await refreshAll();}catch(error){toast(error.message,true);}});
$('#login-form').addEventListener('submit', async event => {
  event.preventDefault();
  const password = $('#login-password').value;
  const submit = $('#login-submit');
  submit.disabled = true;
  $('#login-error').textContent = '';
  try {
    await api('/api/auth/login', {method:'POST', body:JSON.stringify({password})});
    $('#login-password').value = '';
    serverToken = '';
    $('#login-dialog').close();
    toast('Signed in');
    await refreshAll();
  } catch (error) {
    $('#login-error').textContent = error.message;
  } finally { submit.disabled = false; }
});
resetMapperJob();
refreshAll().then(()=>{if($('#app-update-auto').checked&&window.gpsdrNativeCapabilities?.includes('appUpdater'))window.webkit?.messageHandlers?.gpsdrNative?.postMessage({action:'checkForUpdates',currentVersion:state.status?.version||''});});
setInterval(async()=>{
  if(document.hidden||fastPollBusy)return;fastPollBusy=true;
	try{const mapperView=state.view==='mapper'||state.view==='analyzer'||state.view==='live',requests=[api('/api/status'),api('/api/mixer'),api('/api/p25/status')],mapperIndex=mapperView?requests.push(api('/api/mapper/jobs'))-1:-1,analysisIndex=state.view==='live'?requests.push(api('/api/analysis'))-1:-1,characterizationIndex=state.view==='hardware'&&state.characterization?.running?requests.push(api('/api/calibrations/characterization'))-1:-1,responses=await Promise.all(requests),[status,mixer,p25Status]=responses,mapperJobs=mapperIndex>=0?responses[mapperIndex]:null,analysisStatus=analysisIndex>=0?responses[analysisIndex]:null,characterization=characterizationIndex>=0?responses[characterizationIndex]:null;Object.assign(state,{status,mixer,p25Status});document.body.classList.remove('server-offline');if(analysisStatus)state.analysisStatus=analysisStatus;if(characterization){state.characterization=characterization;renderCharacterization();}if(mapperJobs&&state.mapper){state.mapper.jobs=mapperJobs;const active=mapperJobs.filter(job=>job.state==='running'||job.state==='stopping');if(state.view==='mapper'&&!$('#mapper-job-grid').contains(document.activeElement))$('#mapper-job-grid').innerHTML=mapperJobs.map(mapperJobHTML).join('')||'<div class="empty-state compact">Create one job per SDR. Each receiver can run its own range and workflow.</div>';if(state.view==='mapper'){$('#mapper-state').textContent=active.length?`${active.length} active`:'Idle';$('#mapper-state').className=`chip ${active.length?'ready':''}`;$('#mapper-stop-button').disabled=!active.length;}else if(state.view==='analyzer')renderSpectrumAnalyzer();}renderStatus();if(state.view==='live'){renderLiveOverview();renderMixer();}if(state.view==='band')renderBandMonitor();if(state.view==='tuner')renderTuner();if(state.view==='decoders')renderDecoders(true);if(state.view==='mapper')renderMapperProgress();}catch(_){if(navigator.onLine!==false){document.body.classList.add('server-offline');$('#side-status').textContent='Reconnecting';}}finally{fastPollBusy=false;}
},750);
setInterval(async()=>{
	if(document.hidden||reviewPollBusy)return;reviewPollBusy=true;
  if(state.view==='decoders'&&state.selectedDecoderID==='p25'&&state.p25WorkspaceTab==='recordings'&&!state.p25RecordingsExpanded&&!state.p25RecordingsBusy)void refreshP25Recordings();
	try{const eventQuery=$('#event-search')?.value.trim()||'';const reviewHistory=['activity','live','band','decoders'].includes(state.view),requests=[reviewHistory?api(`/api/events?limit=150${eventQuery?`&q=${encodeURIComponent(eventQuery)}`:''}`):Promise.resolve(state.events),state.view==='activity'?api('/api/signals?limit=400'):Promise.resolve(state.signals)],mapperIndex=(state.view==='mapper'||state.view==='analyzer'||state.view==='live')?requests.push(api('/api/mapper?summary=1'))-1:-1,analysisIndex=(state.view==='mapper'&&state.mapperPage==='analysis')||state.view==='live'?requests.push(api('/api/analysis'))-1:-1,benchmarkIndex=state.view==='settings'&&state.localAIBenchmark?.running?requests.push(api('/api/local-ai/benchmark'))-1:-1,homeIndex=state.view==='settings'?requests.push(api('/api/local-ai'))-1:-1,responses=await Promise.all(requests),events=responses[0],signals=responses[1],mapper=mapperIndex>=0?responses[mapperIndex]:null,analysisStatus=analysisIndex>=0?responses[analysisIndex]:null,benchmark=benchmarkIndex>=0?responses[benchmarkIndex]:null,home=homeIndex>=0?responses[homeIndex]:null;if(home)state.localAI=home;Object.assign(state,{events,signals});if(mapper)state.mapper={...mapper,records:state.mapper?.records||[]};if(analysisStatus)state.analysisStatus=analysisStatus;if(benchmark)state.localAIBenchmark=benchmark;renderLatest();if(state.view==='live')renderLiveOverview();if(state.view==='activity'){renderSignals();renderEvents();}if(state.view==='band')renderBandMonitor();if(mapper)void refreshMapperRecords(false);if(state.view==='mapper'&&mapper)renderMapper();if(state.view==='analyzer'&&mapper)renderSpectrumAnalyzer();if(benchmark||home)renderLocalAI();}catch(_){ }finally{reviewPollBusy=false;}
},5000);
async function pollSpectrum() {
	const mapperRunning=state.view==='mapper'&&mapperActiveJobs().length>0;
	if(!document.hidden&&state.view==='analyzer'){try{analyzerStatus=await api('/api/spectrum-analyzer');renderSpectrumAnalyzer();}catch(_){}}
	else if(!document.hidden && ((state.status?.running&&(state.view==='live'||state.view==='tuner'||state.view==='band'))||mapperRunning||state.view==='rfmonitor')){try{if(state.view==='rfmonitor'||state.view==='mapper'){state.spectra=await api('/api/spectra?bins='+displayPrefs.detail);if(state.view==='rfmonitor')renderRFMonitor();else renderMapperRF();}else{state.spectrum=await api('/api/spectrum?bins='+displayPrefs.detail);if(state.view==='tuner')renderTuner();if(state.view==='band')renderBandMonitor();drawSpectrum();drawWaterfall();}}catch(_){ }}
	// On the Pi, browser canvas work must yield to live PCM playback. Keep the
	// user's display preference when audio is idle, but cap visual polling while
	// the audio graph is active so graph smoothness cannot crowd out playback.
	const audioActive=liveAudio.context?.state==='running'&&liveAudio.controller;
	const visualFPS=audioActive&&displayPrefs.audioPriority?Math.min(displayPrefs.fps,displayPrefs.audioFPS):displayPrefs.fps;
	const spectrumDelay=audioActive&&displayPrefs.audioPriority?Math.max(16,1000/visualFPS):Math.max(16,1000/displayPrefs.fps);
	// Preserve the 60 Hz-capable idle path: Math.max(16,1000/displayPrefs.fps)
	setTimeout(pollSpectrum,spectrumDelay);
}
pollSpectrum();

function saveDisplayPrefs(){localStorage.setItem('gpsdr-display-v2',JSON.stringify(displayPrefs));$('#display-smoothing-value').textContent=displayPrefs.smoothing+'%';$$('#live-waterfall,#waterfall,#mapper-waterfall,#band-waterfall').forEach(canvas=>{canvas.dataset.lastFrame='';canvas.width=0;});if(!displayPrefs.peakHold)[$('#spectrum'),$('#tuner-spectrum'),$('#mapper-spectrum'),$('#band-spectrum')].forEach(canvas=>spectrumPeaks.delete(canvas));drawSpectrum();drawWaterfall();}
const layoutControl=$('#display-layout');
layoutControl.value=document.documentElement.dataset.uiLayout;
layoutControl.addEventListener('change',()=>{
  const layout=layoutControl.value==='touch'?'touch':'browser';
  document.documentElement.dataset.uiLayout=layout;
  try{localStorage.setItem('gpsdr-ui-layout',layout);}catch(_){}
  const url=new URL(location.href);url.searchParams.set('display',layout);
  history.replaceState({},'',`${url.pathname}${url.search}${url.hash}`);
  requestAnimationFrame(()=>{drawSpectrum();drawWaterfall();});
});
for(const [id,key,number] of [['display-fps','fps',true],['display-quality','quality',true],['display-detail','detail',true],['display-smoothing','smoothing',true]]){const control=$('#'+id);control.value=displayPrefs[key];control.addEventListener('input',()=>{displayPrefs[key]=number?Number(control.value):control.value;saveDisplayPrefs();});}
$('#display-audio-priority').checked=displayPrefs.audioPriority!==false;$('#display-audio-priority').addEventListener('change',event=>{displayPrefs.audioPriority=event.target.checked;saveDisplayPrefs();});
$('#display-audio-fps').value=String(displayPrefs.audioFPS);$('#display-audio-fps').addEventListener('change',event=>{displayPrefs.audioFPS=Math.max(1,Math.min(12,Number(event.target.value)||4));saveDisplayPrefs();});
$('#display-peak-hold').checked=!!displayPrefs.peakHold;$('#display-peak-hold').addEventListener('change',event=>{displayPrefs.peakHold=event.target.checked;saveDisplayPrefs();});
$('#display-markers').checked=displayPrefs.markers!==false;$('#display-markers').addEventListener('change',event=>{displayPrefs.markers=event.target.checked;saveDisplayPrefs();});
function frequencyAtPointer(event){const snapshot=state.spectrum;if(!snapshot?.binsDBFS?.length)return null;const rect=event.currentTarget.getBoundingClientRect(),fraction=Math.max(0,Math.min(1,(event.clientX-rect.left)/rect.width));return {fraction,frequencyHz:snapshot.startFrequencyHz+fraction*(snapshot.endFrequencyHz-snapshot.startFrequencyHz)};}
function setVFOFromPointer(event){const point=frequencyAtPointer(event);if(!point)return;const active=state.status?.running&&state.status?.activeProfileID==='quick-tune';if(event.metaKey||event.ctrlKey){addTunerVFO(point.frequencyHz);return;}setTunerListenFrequency(point.frequencyHz,{apply:active,preserveCenter:active});toast(`${active?'Software VFO':'Tuner set to'} ${(point.frequencyHz/1e6).toFixed(6)} MHz${active?' · hardware center held':''}`);}
$('#tuner-spectrum').addEventListener('click',setVFOFromPointer);$('#waterfall').addEventListener('click',setVFOFromPointer);
$('#tuner-add-vfo').addEventListener('click',()=>addTunerVFO(Number($('#tuner-frequency').value)*1e6));
$('#tuner-vfo-list').addEventListener('click',event=>{const select=event.target.closest('[data-vfo-select]'),remove=event.target.closest('[data-vfo-delete]');if(select){selectTunerVFO(select.dataset.vfoSelect);return;}if(remove){tunerVFOs=tunerVFOs.filter(item=>item.id!==remove.dataset.vfoDelete);renderTuner();toast('Virtual tuner removed');}});
$('#tuner-spectrum').addEventListener('mousemove',event=>{const point=frequencyAtPointer(event);if(!point)return;spectrumCursors.set(event.currentTarget,point);const index=Math.min(state.spectrum.binsDBFS.length-1,Math.max(0,Math.round(point.fraction*(state.spectrum.binsDBFS.length-1)))),db=state.spectrum.binsDBFS[index];$('#tuner-cursor').textContent=`${(point.frequencyHz/1e6).toFixed(6)} MHz · ${db.toFixed(1)} dBFS`;drawSpectrumCanvas(event.currentTarget);});
$('#tuner-spectrum').addEventListener('mouseleave',event=>{spectrumCursors.delete(event.currentTarget);$('#tuner-cursor').textContent='Hover for frequency';drawSpectrumCanvas(event.currentTarget);});
$('#band-spectrum').addEventListener('mousemove',event=>{const point=frequencyAtPointer(event);if(!point)return;spectrumCursors.set(event.currentTarget,point);const index=Math.min(state.spectrum.binsDBFS.length-1,Math.max(0,Math.round(point.fraction*(state.spectrum.binsDBFS.length-1)))),db=state.spectrum.binsDBFS[index];$('#band-spectrum-cursor').textContent=`${(point.frequencyHz/1e6).toFixed(6)} MHz · ${db.toFixed(1)} dBFS`;drawSpectrumCanvas(event.currentTarget);});
$('#band-spectrum').addEventListener('mouseleave',event=>{spectrumCursors.delete(event.currentTarget);$('#band-spectrum-cursor').textContent='Hover for frequency';drawSpectrumCanvas(event.currentTarget);});
$('#band-spectrum').addEventListener('click',event=>{const point=frequencyAtPointer(event);if(!point||!bandMonitorIsRunning())return;bandWindowCenterHz=point.frequencyHz;startBandMonitor().then(()=>toast('Band window moved')).catch(error=>toast(error.message,true));});
$('#band-spectrum').addEventListener('wheel',event=>{if(!bandMonitorIsRunning())return;event.preventDefault();const span=Number(state.spectrum?.endFrequencyHz||0)-Number(state.spectrum?.startFrequencyHz||0);if(!(span>0))return;bandWindowCenterHz=Number(state.spectrum.centerFrequencyHz)+(event.deltaY>0?span*.65:-span*.65);clearTimeout(bandApplyTimer);bandApplyTimer=setTimeout(()=>startBandMonitor().then(()=>toast('Band window moved')).catch(error=>toast(error.message,true)),180);},{passive:false});
$('#tuner-frequency').addEventListener('keydown',event=>{if(event.key!=='ArrowUp'&&event.key!=='ArrowDown')return;event.preventDefault();const direction=event.key==='ArrowUp'?1:-1,next=Math.max(.001,Number(event.currentTarget.value)+direction*Number($('#tuner-step').value));setTunerListenFrequency(next*1e6,{preserveCenter:true});});
$('#tuner-bookmark').addEventListener('click',async()=>{const frequencyHz=Number($('#tuner-frequency').value)*1e6,mode=$('#tuner-mode').value;if(!Number.isFinite(frequencyHz)||frequencyHz<=0)return toast('Enter a valid tuner frequency',true);const label=`${(frequencyHz/1e6).toFixed(6)} MHz ${mode.toUpperCase()}`,profile={schemaVersion:1,id:crypto.randomUUID(),name:`Saved · ${label}`,summary:'Saved from the GP-SDR tuner',ranges:[],channels:[{id:crypto.randomUUID(),name:label,frequencyHz,bandwidthHz:Number($('#tuner-bandwidth').value)*1000,mode,decoder:null,enabled:true,priority:5}],deviceAssignments:[{id:crypto.randomUUID(),deviceID:null,role:'channelBank',target:'Saved channel'}],p25Systems:[],settings:{noiseMarginDB:8,revisitSeconds:20,recordAudio:true,recordIQForUnknown:true,transcribeVoice:false,maxRecordingDays:30},builtIn:false};try{await api('/api/profiles',{method:'POST',body:JSON.stringify(profile)});toast('Channel saved to Profiles');await refreshAll();}catch(error){toast(error.message,true);}});
$('#tuner-history').addEventListener('change',event=>{const item=tunerHistory.find(entry=>String(entry.frequencyHz)===event.target.value);if(!item)return;setTunerListenFrequency(item.frequencyHz,{apply:false});$('#tuner-mode').value=item.mode;$('#tuner-bandwidth').value=item.bandwidthHz/1e3;});
for(const [id,key] of [['display-floor','floor'],['display-ceiling','ceiling']]){const control=$('#'+id);control.value=displayPrefs[key];control.addEventListener('change',()=>{displayPrefs[key]=Number(control.value);saveDisplayPrefs();});}
$('#display-peak-reset').addEventListener('click',()=>{[$('#spectrum'),$('#tuner-spectrum'),$('#mapper-spectrum')].forEach(canvas=>spectrumPeaks.delete(canvas));drawSpectrum();toast('Peak hold reset');});
renderTunerHistory();
applyMasterAudio(false);
saveDisplayPrefs();


$('#mapper-results-previous').addEventListener('click',()=>{mapperReview.offset=Math.max(0,mapperReview.offset-mapperReview.limit);void refreshMapperRecords(false)});
$('#mapper-results-next').addEventListener('click',()=>{if(mapperReview.page?.nextOffset!==undefined){mapperReview.offset=mapperReview.page.nextOffset;void refreshMapperRecords(false)}});

const draftRoutes=new Map([['/api/range-sync','range-sync-form'],['/api/local-ai','local-ai-form'],['/api/mapper','mapper-sheet-form'],['/api/storage/policy','storage-policy-form'],['/api/local-database','local-db-form']]);
function clearSavedDraft(path){const formId=draftRoutes.get(path.split('?')[0]);if(formId){const form=$('#'+formId);if(form){delete form.dataset.dirty;form.querySelector('.draft-state')?.remove();}}}
document.addEventListener('input',event=>{const form=event.target.closest('form');if(!form||![...draftRoutes.values()].includes(form.id))return;form.dataset.dirty='true';let note=form.querySelector('.draft-state');if(!note){note=document.createElement('p');note.className='draft-state';note.setAttribute('role','status');form.append(note)}note.textContent='Unsaved changes · retained while you navigate or reconnect';});

$('#editor-channel-search').addEventListener('input',()=>{editorChannelOffset=0;renderEditorRows()});
$('#editor-channel-previous').addEventListener('click',()=>{editorChannelOffset=Math.max(0,editorChannelOffset-50);renderEditorRows()});
$('#editor-channel-next').addEventListener('click',()=>{editorChannelOffset+=50;renderEditorRows()});
