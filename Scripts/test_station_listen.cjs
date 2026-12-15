const fs = require('fs'), vm = require('vm'), assert = require('assert');
class Element {
 constructor(tag) { this.tag=tag; this.children=[]; this.listeners={}; this.value=''; }
 append(...items) { this.children.push(...items); }
 setAttribute(k,v) { this[k]=v; }
 addEventListener(k,f) { this.listeners[k]=f; }
 remove() { this.removed=true; }
}
const context = {document:{createElement:t=>new Element(t)}, window:{}, token:'secret', AbortController, TextDecoder, Uint8Array, DataView, Set, Map, Number, console};
vm.createContext(context); vm.runInContext(fs.readFileSync('server/web/station/listen.js','utf8'),context);
const job = {id:'abc',state:'running',config:{ranges:[{startHz:144000000,endHz:144000000}]}};
context.job=job;
vm.runInContext(`const first = stationListeningControls(job); if (first !== stationListeningControls(job)) throw Error('controls were replaced'); if (first.children.length !== 2) throw Error('mixer missing'); stationListeningSync([]); if (!first.removed) throw Error('cleanup failed'); if (stationListeningControls(job) === first) throw Error('stale controls');`,context);
assert.ok(true); console.log('station listening controls passed');

// Feed one unrelated frame followed by a fragmented frame from the selected
// job. No system sound device is opened.
(async()=>{
 const played=[];
 class Audio {
   constructor(){this.currentTime=1;}
   createGain(){return {gain:{value:1},connect(){}};}
   async resume(){}
   async close(){}
   createBuffer(_,count,rate){const samples=new Float32Array(count);return {duration:count/rate,getChannelData:()=>samples};}
   createBufferSource(){return {connect(){},stop(){},disconnect(){},start(){played.push(this.buffer.getChannelData(0)[0]);}};}
 }
 function packet(id,sample) {
   const b=Buffer.alloc(12+id.length);
   b.writeUInt16LE(id.length);b.writeUInt32LE(16000,2);b.writeUInt32LE(1,6);b.write(id,10);b.writeInt16LE(sample,10+id.length);
   return b;
 }
 const frame=Buffer.concat([packet('station:another:144000000',-32768),packet('station:abc:144000000',16384)]);
 const chunks=[frame.subarray(0,7),frame.subarray(7,32),frame.subarray(32)];
 context.mhz=hz=>String(hz/1e6); context.window.AudioContext=Audio;
 context.fetch=async (_,options)=>{
   assert.equal(options.headers['X-GP-SDR-Token'],'secret');
   return {ok:true,body:{getReader:()=>({read:async()=>chunks.length?{value:chunks.shift(),done:false}:{done:true}})}};
 };
 await vm.runInContext("stationListeningStart(stationListeners.get('abc'))",context);
 assert.deepEqual(played,[.5]);
 console.log('Audio framing and job isolation passed');
})().catch(error=>{console.error(error);process.exitCode=1});
