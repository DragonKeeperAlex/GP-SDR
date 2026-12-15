'use strict';

// Each displayed row retains its own FFT bins so an older burst can be
// selected after it has ended. Never combine different tuning windows.
function stationPeak(row, fraction, step) {
  const bins = row.binsDBFS, span = row.endFrequencyHz - row.startFrequencyHz;
  const bin = Math.min(bins.length-1,Math.max(0,Math.floor(fraction*bins.length)));
  const radius = Math.max(1, Math.min(8, Math.floor(bins.length * (step || 10000) / (2*span))));
  let best = bin;
  for (let i=Math.max(0,bin-radius); i<=Math.min(bin+radius,bins.length-1); i++) {
    if (bins[i]>bins[best]) best=i;
  }
  const frequency = row.startFrequencyHz + (best+.5)*span/bins.length;
  return Math.round(frequency/(step || 1))*(step || 1);
}

function stationWaterfall() {
  const panel=byId('waterfallPanel'), canvas=byId('waterfall'), ctx=canvas.getContext('2d');
  const rows=[], picks=new Set(), height=5;
  let busy=false, frozen=false, device='', windowKey='';
  const help = text => { byId('pickHelp').textContent=text; };
  function render() {
    const markers=[], labels=[], row=rows[0];
    let index=0;
    for (const hz of picks) {
      index++;
      const remove=button(mhz(hz)+' MHz ×',()=>{picks.delete(hz); render();});
      remove.setAttribute('aria-label','Remove '+mhz(hz)+' MHz');
      labels.push(remove);
      if (!row || hz<row.startFrequencyHz || hz>=row.endFrequencyHz) continue;
      const line=element('span','');
      line.style.left=(100*(hz-row.startFrequencyHz)/(row.endFrequencyHz-row.startFrequencyHz))+'%';
      line.append(element('b',String(index)));
      markers.push(line);
    }
    byId('pins').replaceChildren(...markers);
    byId('picked').replaceChildren(...labels);
    byId('monitorPicks').disabled=!picks.size || picks.size>4;
    byId('scanPicks').disabled=byId('clearPins').disabled=!picks.size;
    byId('freeze').disabled=!row;
    byId('freeze').textContent=frozen?'Resume waterfall':'Freeze';
    byId('low').textContent=row?mhz(row.startFrequencyHz)+' MHz':'';
    byId('high').textContent=row?mhz(row.endFrequencyHz)+' MHz':'';
    help(picks.size>4?'Use Radio Scan for more than four picks.':'Select peaks or remove them with ×. Creating a list fills the editor for review.');
  }
  function clear() {
    rows.length=0;windowKey='';ctx.clearRect(0,0,canvas.width,canvas.height);
    byId('cursor').textContent='Click a peak to select it';
  }
  function deviceChanged() {
    if(device===byId('device').value) return;
    device=byId('device').value; frozen=false; picks.clear(); clear();render();
    byId('waterfallSource').textContent='Waiting for a fresh capture';
  }
  async function poll() {
    deviceChanged();
    if (!panel.open || busy || frozen || !device || document.hidden || byId('station').hidden) return;
    busy=true;
    try {
      const source=device;
      const spectra=await api('spectra?bins=4096');
      if(frozen || source!==byId('device').value) return;
      const row=spectra?.find(s=>s.deviceID===source);
      if (!row?.binsDBFS?.length || !(Math.abs(Date.now()-Date.parse(row.capturedAt))<10000)) {
        byId('waterfallSource').textContent='No recent capture · start a scan on this receiver';
        clear();render();return;
      }
      const key=[source,row.startFrequencyHz,row.endFrequencyHz].join('/');
      if(windowKey!==key) {clear();windowKey=key;}
      if(row.capturedAt===rows[0]?.capturedAt) return;
      rows.unshift(row);rows.length=Math.min(rows.length,canvas.height/height);
      byId('waterfallSource').textContent=(devices.find(d=>d.id===source)?.name||source)+' · '+timestamp(row.capturedAt);
      ctx.drawImage(canvas,0,height);
      const bins=row.binsDBFS, sorted=[...bins].sort((a,b)=>a-b);
      const floor=sorted[Math.floor(sorted.length/2)]-4;
      const pixels=ctx.createImageData(canvas.width,1);
      for(let i=0;i<canvas.width;i++){
        let peak=-150;
        for(let b=Math.floor(i*bins.length/canvas.width);b<(i+1)*bins.length/canvas.width;b++) peak=Math.max(peak,bins[b]);
        const v=Math.min(1,Math.max(0,(peak-floor)/36));
        pixels.data.set([8+247*Math.max(0,2*v-1),19+219*v,36+158*Math.sin(v*Math.PI*.92),255],i*4);
      }
      for(let y=0;y<height;y++)ctx.putImageData(pixels,0,y);
      render();
    } catch(error) {byId('waterfallSource').textContent=error.message;clear();render();}
    finally {busy=false;}
  }
  function point(event) {
    const box=canvas.getBoundingClientRect();
    const row=rows[Math.floor((event.clientY-box.top)/box.height*canvas.height/height)];
    if(!row)return;
    return stationPeak(row,(event.clientX-box.left)/box.width,byId('snap').checked?Number(byId('step').value)*1000:0);
  }
  canvas.onpointermove=e=>{const hz=point(e);byId('cursor').textContent=hz?mhz(hz)+' MHz':'Waiting for samples';};
  canvas.onclick=e=>{
    const hz=point(e);
    if(!hz)return;
    if(picks.has(hz)) picks.delete(hz);
    else if(picks.size<256)picks.add(hz);
    else return help('A scan list holds up to 256 frequencies.');
    render();
  };
  document.addEventListener('station-pick', event=>{
    deviceChanged();
    const hz=Math.round(event.detail);
    if (!Number.isSafeInteger(hz) || hz<=0) return;
    panel.open=true;
    if (picks.size<256) picks.add(hz);
    render();
    panel.scrollIntoView({block:'start'});
  });
  byId('freeze').onclick=()=>{frozen=!frozen;render();void poll();};
  byId('clearPins').onclick=()=>{picks.clear();render();};
  function draft(mode,lines) {
    if(editing || byId('bands').value.trim()) {
      if(!confirm('Replace the frequencies in this draft? Saved lists will stay unchanged.'))return;
    }
    if(editing){
      const receiver=byId('device').value;
      const step=byId('step').value;
      byId('editor').reset();
      byId('device').value=receiver;
      byId('step').value=step;
    }
    byId('bands').value=lines;
    byId('strategy').value=mode;
    byId('strategy').dispatchEvent(new Event('input',{bubbles:true}));
    byId('name').focus();
  }
  byId('monitorPicks').onclick=()=>draft('monitor',[...picks].map(mhz).join('\n'));
  byId('scanPicks').onclick=()=>draft('radio',[...picks].map(mhz).join('\n'));
  byId('twoMetres').onclick=()=>draft('radio','144–148');
  byId('seventyCm').onclick=()=>draft('radio','420–450');
  byId('pickPeaks').onclick=()=>{panel.open=true;panel.scrollIntoView({block:'start'});};
  byId('device').addEventListener('change',deviceChanged);
  panel.ontoggle=()=>void poll();
  render();setInterval(poll,500);
}
stationWaterfall();
