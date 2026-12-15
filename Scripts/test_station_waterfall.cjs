// Browser smoke test using generated receiver data only.
const {chromium}=require('playwright');
const assert=require('node:assert/strict');
const path=require('node:path');
(async()=>{
 const browser=await chromium.launch({channel:'chrome',headless:true,args:['--mute-audio']});
 try{
 const page=await browser.newPage({viewport:{width:1280,height:900}});
 page.setDefaultTimeout(4000);
 const errors=[]; page.on('pageerror',e=>errors.push(e.message));
 let saved;
 const bins=Array(4096).fill(-94); bins[1024]=-20;bins[3072]=-35;
 await page.route('**/*',async route=>{
  const request=route.request(), url=new URL(request.url());
  if(!url.pathname.startsWith('/api/')){
   const file=path.basename(url.pathname)||'index.html';
   return route.fulfill({path:path.join(__dirname,'../server/web/station',file)});
  }
  const endpoints={
   'auth/status':{authenticated:true},devices:[{id:'p',name:'Pluto',connected:true,available:true}],
   'mapper/jobs':saved?[saved]:[], 'mapper/records':{records:[],matched:0},
   'mapper/plans/preview':{nativeSchedulerEnabled:true,captureWindows:1,totalTargets:2,sampleRateHz:8000000},
   'local-ai':{home:{},liveAnalysis:{}},analysis:{pending:0},storage:{totalBytes:0},
   spectra:[{deviceID:'p',startFrequencyHz:144000000,endFrequencyHz:148000000,binsDBFS:bins,capturedAt:new Date().toISOString()}]
  };
  const key=url.pathname.slice(5);
  if(key==='mapper/jobs' && request.method()==='POST'){
   saved={...request.postDataJSON(),id:'test',state:'running',progress:{passesCompleted:1,checksCompleted:2}};
   return route.fulfill({json:saved});
  }
  return route.fulfill({json:endpoints[key]||{}});
 });
 await page.goto('http://localhost/');
 await page.locator('#strategy').selectOption('radio');
 await page.click('#twoMetres');
 assert.equal(await page.inputValue('#bands'),'144–148');
 await page.fill('#bands','');
 await page.click('#pickPeaks');
 await page.waitForFunction(()=>!document.querySelector('#freeze').disabled);
 await page.click('#freeze');
 const canvas=page.locator('#waterfall'),box=await canvas.boundingBox();
 for(const x of [.25,.75])await canvas.click({position:{x:box.width*x,y:1}});
 assert.equal(await page.locator('#picked button').count(),2);
 await page.click('#monitorPicks');
 assert.equal(await page.inputValue('#bands'),'145\n147');
 await page.fill('#name','Two peaks');
 await page.click('#start');
 await page.waitForSelector('.station-listening');
 assert.equal(saved.config.scanStrategy,'monitor');
 assert.equal(await page.locator('.station-listening-mixer input').count(),2);
 await page.locator('.station-listening-mixer button').first().click();
 assert.equal(await page.locator('.station-listening-mixer button').first().innerText(),'Unmute');
 await page.setViewportSize({width:390,height:844});
 assert(await page.evaluate(()=>document.documentElement.scrollWidth<=innerWidth));
 assert.deepEqual(errors,[]);
 console.log('Waterfall selection, monitor creation, mixer and narrow layout passed');
 }finally{await browser.close()}
})().catch(e=>{console.error(e);process.exitCode=1});
