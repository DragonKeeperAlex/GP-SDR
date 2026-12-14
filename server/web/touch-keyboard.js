(() => {
  'use strict';
  const toggle=document.getElementById('touch-keyboard-toggle');
  const panel=document.createElement('section');
  panel.id='touch-keyboard'; panel.hidden=true; panel.setAttribute('aria-label','On-screen keyboard');
  let target=null,buffer='',numeric=false,shift=false,symbols=false,writing=false;
  const editable=e=>e instanceof HTMLTextAreaElement||(e instanceof HTMLInputElement&&!['checkbox','radio','range','button','submit','file','color','hidden','date','time','datetime-local'].includes(e.type));
  const usable=e=>editable(e)&&!e.disabled&&!e.readOnly&&e.getClientRects().length>0;
  function key(label,value=label,wide=false){const b=document.createElement('button');b.type='button';b.textContent=label;b.dataset.key=value;b.setAttribute('aria-label',label.length===1?'Key '+label:label);if(wide)b.className='keyboard-wide';return b;}
  function render(){
    panel.replaceChildren();
    const head=document.createElement('div');head.className='keyboard-heading';
    const name=document.createElement('strong');name.textContent=target?.labels?.[0]?.textContent?.trim()||target?.getAttribute('aria-label')||target?.placeholder||'Text entry';
    const preview=document.createElement('output');preview.textContent=target?.type==='password'?'•'.repeat(buffer.length):buffer;preview.id='keyboard-preview';
    head.append(name,preview,key('Hide keyboard','hide'));panel.append(head);
    const rows=numeric?['1234567890','.-']:symbols?['1234567890','!@#$%&*()','_+=/:;?','.,-[]']:['1234567890','qwertyuiop','asdfghjkl','zxcvbnm'];
    for(const chars of rows){const row=document.createElement('div');row.className='keyboard-row';for(let char of chars)row.append(key(shift?char.toUpperCase():char));panel.append(row);}
    const actions=document.createElement('div');actions.className='keyboard-row';
    if(!numeric)actions.append(key('Shift','shift'),key(symbols?'ABC':'Symbols','symbols'),key('Space','space',true));
    actions.append(key('Clear','clear'),key('Backspace','backspace',true),key('Done','done',true));panel.append(actions);
  }
  function close(commit=true){
    if(commit&&usable(target)){target.dispatchEvent(new Event('change',{bubbles:true}));target.blur();}
    panel.hidden=true;document.body.classList.remove('keyboard-open');toggle.setAttribute('aria-expanded','false');
  }
  function open(e){
    if(!usable(e))return;
    target=e;buffer=e.value;numeric=e.type==='number'||e.inputMode==='decimal'||e.inputMode==='numeric';shift=false;symbols=false;
    const host=e.closest('dialog[open]')||document.body;if(panel.parentElement!==host)host.append(panel);
    panel.hidden=false;document.body.classList.add('keyboard-open');toggle.setAttribute('aria-expanded','true');render();
    requestAnimationFrame(()=>e.scrollIntoView({block:'center',behavior:'instant'}));
  }
  panel.addEventListener('pointerdown',e=>e.preventDefault());
  panel.addEventListener('click',e=>{
    const b=e.target.closest('[data-key]');if(!b||!usable(target))return;
    const k=b.dataset.key;
    if(k==='hide'||k==='done'){close();return;}
    if(k==='shift'){shift=!shift;render();return;}
    if(k==='symbols'){symbols=!symbols;render();return;}
    const start=numeric?buffer.length:(target.selectionStart??buffer.length),end=numeric?buffer.length:(target.selectionEnd??start);
    let position=start;
    if(k==='clear'){buffer='';position=0;}
    else if(k==='backspace'){const from=start===end?Math.max(0,start-1):start;buffer=buffer.slice(0,from)+buffer.slice(end);position=from;}
    else {const text=k==='space'?' ':k;buffer=buffer.slice(0,start)+text+buffer.slice(end);position=start+text.length;}
    if(!numeric&&target.maxLength>=0&&buffer.length>target.maxLength)buffer=buffer.slice(0,target.maxLength);
    writing=true;
    target.value=numeric&&/[.\-]$/.test(buffer)?buffer.replace(/\.$/,''):buffer;
    if(!numeric){target.setSelectionRange(position,position);}
    target.dispatchEvent(new Event('input',{bubbles:true}));writing=false;render();
  });
  document.addEventListener('focusin',e=>{if(usable(e.target)){target=e.target;if(document.documentElement.dataset.uiLayout==='touch'||!panel.hidden)open(target);}});
  document.addEventListener('input',e=>{if(e.target===target&&!writing){buffer=target.value;if(!panel.hidden)render();}});
  document.addEventListener('focusout',()=>requestAnimationFrame(()=>{if(!panel.hidden&&document.activeElement!==target&&!panel.contains(document.activeElement))close(false);}));
  document.addEventListener('keydown',e=>{if(e.key==='Escape'&&!panel.hidden)close();});
  toggle.addEventListener('pointerdown',e=>e.preventDefault());
  toggle.addEventListener('click',()=>{if(!panel.hidden)close();else if(usable(target)){target.focus();open(target);}else {toggle.title='Tap a text or number field to open the keyboard';}});
  document.body.append(panel);
})();
