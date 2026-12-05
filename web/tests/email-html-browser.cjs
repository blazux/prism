// Real Mail composer/editor with synthetic MIME representations and persistence.
// Every HTTP request is intercepted; no mailbox, model or real SMTP is used.
const {chromium}=require('playwright');
const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path');
const {createPreferencesBackend}=require('./preferences-fixture.cjs');
const root=path.resolve(__dirname,'..'),origin='http://127.0.0.1:4894',account='html-fixture-mailbox';
const photoBytes=Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGNwmnjlPwAFZwKncNJcPAAAAABJRU5ErkJggg==','base64');
const photo='data:image/png;base64,'+photoBytes.toString('base64');
const remotePhoto='https://passive-image.example.test/photo.png';
const attachment=Buffer.from('Pièce jointe vérifiée — été à Noël.\n');
const originalHTML=`<!doctype html><html><head><style>@import url('https://active.example.test/import.css');body{background-image:url('https://active.example.test/background')}</style></head><body>
  <p>Bonjour <strong>Élodie</strong>, voici le <em>résumé</em> du chantier 🙂.</p>
  <table style="border-collapse:collapse"><tr><th>Prestation</th><th>État</th></tr><tr><td>Électricité</td><td>Déjà vérifié</td></tr></table>
  <ul><li>Réunion à Noël</li><li>Coût : 42 €</li></ul>
  <p><a href="https://details.example.test/chantier" target="_top" rel="opener">Détails du dossier</a></p>
  <img src="${photo}" alt="Photo du chantier" onerror="parent.__quoteUnsafe=true">
  <script>window.__quoteUnsafe=true;parent.__quoteUnsafe=true;fetch('https://active.example.test/script')<\/script>
  <iframe src="https://active.example.test/frame"></iframe><object data="https://active.example.test/object"></object>
  <form action="https://active.example.test/form"><input autofocus onfocus="parent.__quoteUnsafe=true"></form>
  <a href="javascript:parent.__quoteUnsafe=true">Unsafe link</a>
</body></html>`;
const rich={uid:17,from:'Élodie <elodie@example.test>',replyTo:'support@example.test',to:'owner@example.test, colleague@example.test',cc:'team@example.test',
  subject:'Résumé <b>du chantier</b>',date:'2026-11-26T10:00:00Z',seen:true,bodyIsHTML:false,
  body:'Bonjour Élodie, voici le résumé du chantier 🙂.\nÉlectricité : Déjà vérifié\nRéunion à Noël\nCoût : 42 €',htmlBody:originalHTML,
  attachments:[{filename:'résumé.txt',contentType:'text/plain',size:attachment.length}]};
const plain={uid:19,from:'plain@example.test',to:'owner@example.test',subject:'Literal code',date:rich.date,seen:true,bodyIsHTML:false,
  body:'Texte brut : <table><tr><td>ceci est du code</td></tr></table> &lt;reste littéral&gt;\nDeuxième ligne.'};

;(async()=>{
 const browser=await chromium.launch({headless:true,...(process.env.CHROMIUM_EXECUTABLE_PATH?{executablePath:process.env.CHROMIUM_EXECUTABLE_PATH}:{})});
 try{
  for(const width of [1280,390]){
   const context=await browser.newContext({viewport:{width,height:900},timezoneId:'America/Martinique'}),page=await context.newPage();
   const errors=[],unexpected=[],drafts=new Map(),state={nextID:100,conflict:false,sends:[],photos:0,saves:0,canonicalize:false,holdNextSave:false,heldSave:null};
   const legacy={id:41,revision:1,client_id:'legacy-fixture-token-1',to:'legacy@example.test',cc:'',bcc:'',subject:'Ancien brouillon',
    body:'Ancien texte : <table>reste littéral</table> &lt;balise&gt;\n> Citation historique intacte.',uid:0,folder:'INBOX',attachments:[],status:'draft',updatedAt:rich.date};
   drafts.set(legacy.id,legacy);
   const prefs=createPreferencesBackend({origin});
   page.on('pageerror',error=>errors.push(error.message));
   await context.route('**/*',async route=>{
    const request=route.request(),url=new URL(request.url());
    if(url.href===remotePhoto)return route.abort();
    if(url.origin!==origin){unexpected.push(url.href);return route.abort();}
    const pref=prefs.handle(route);if(pref)return pref;
    const reply=(value,status=200)=>route.fulfill({status,contentType:'application/json',body:JSON.stringify(value)});
    if(url.pathname==='/fixture-parent')return route.fulfill({contentType:'text/html',body:`<!doctype html><style>body{margin:0}iframe{display:block;width:100vw;height:100vh;border:0}</style><iframe id="mail" src="/apps/email.html"></iframe><script>
     window.ready=false;let sequence=0;const waiting=new Map();
     addEventListener('message',e=>{if(e.source!==mail.contentWindow||e.origin!==location.origin)return;if(e.data.type==='editor-ready')ready=true;if(e.data.type==='editor-response'){const done=waiting.get(e.data.id);if(done){waiting.delete(e.data.id);done(e.data.result);}}});
     window.rpc=args=>new Promise((resolve,reject)=>{const id='html-'+(++sequence),timer=setTimeout(()=>{waiting.delete(id);reject(Error('Editor timeout'));},10000);waiting.set(id,result=>{clearTimeout(timer);resolve(result);});mail.contentWindow.postMessage({type:'editor-request',id,args,expires_at:Date.now()+30000},location.origin);});
    <\/script>`});
    if(url.pathname==='/api/email/config')return reply({configured:true,has_password:true,user:'owner@example.test',from:'owner@example.test',account,list_limit:60,signature:'Vincent\nDéjà là'});
    if(url.pathname==='/api/email/list')return reply({account,messages:[rich,plain],total:2,folder_total:2,unread_count:0,limit:60,offset:0,next_offset:null});
    if(url.pathname==='/api/email/status')return reply({account,folder:'INBOX',messages:2,unread:0,uid_next:20,uid_validity:123});
    if(url.pathname==='/api/email/tags')return reply({});
    if(url.pathname==='/api/builtin/email')return reply({result:[{name:'INBOX',role:'inbox',selectable:true,total:2,unread:0}]});
    if(url.pathname==='/api/email/read')return reply({account,message:Number(url.searchParams.get('uid'))===17?rich:plain});
    if(url.pathname==='/api/email/attachment'){
     assert.equal(url.searchParams.get('uid'),'17');assert.equal(url.searchParams.get('account'),account);
     return route.fulfill({contentType:'text/plain',body:attachment});
    }
    if(url.pathname==='/api/email/drafts'){
     const metadata=draft=>{const {attachments,...rest}=draft;return {...rest,attachmentCount:attachments?.length||0};};
     if(request.method()==='GET')return url.searchParams.has('id')?reply({draft:drafts.get(Number(url.searchParams.get('id'))),mailboxChanged:false}):reply({drafts:[...drafts.values()].map(metadata)});
     if(request.method()==='DELETE'){drafts.delete(Number(url.searchParams.get('id')));return reply({ok:true});}
     assert.equal(request.method(),'POST');
     if(state.conflict){state.conflict=false;return reply({error:'Draft changed in another window'},409);}
     const input=request.postDataJSON(),prior=input.id?drafts.get(input.id):null;
     assert.equal(input.account,account);
     if(prior&&prior.revision!==input.revision)return reply({error:'Stale draft revision'},409);
     const id=input.id||state.nextID++,draft={...prior,...input,id,revision:(prior?.revision||0)+1,status:'draft',updatedAt:rich.date};
     state.saves++;
     if(state.canonicalize||state.holdNextSave){
      state.canonicalize=false;draft.quote_html=input.quote_html.replace(/\sstyle="[^"]*"/gi,'');
      assert.notEqual(draft.quote_html,input.quote_html,'The fixture must return a genuinely different canonical quote');
     }
     drafts.set(id,draft);
     if(state.holdNextSave){state.holdNextSave=false;await new Promise(resolve=>{state.heldSave={release:resolve};});}
     return reply({draft:metadata(draft)});
    }
    if(url.pathname==='/api/email/send'){
     const input=request.postDataJSON(),saved=drafts.get(input.draft_id);assert.equal(saved?.revision,input.draft_revision);
     state.sends.push(structuredClone(saved));drafts.delete(saved.id);return reply({ok:true});
    }
    if(url.pathname.startsWith('/api/'))return reply({});
    const file=path.resolve(root,'.'+url.pathname);
    return file.startsWith(root+path.sep)&&fs.existsSync(file)&&fs.statSync(file).isFile()?route.fulfill({path:file}):route.fulfill({status:404,body:'Not found'});
   });
   try{
    await page.goto(origin+'/fixture-parent');await page.waitForFunction(()=>ready);
    const app=page.frameLocator('#mail');await app.locator('.mrow').first().waitFor();
    let frame=await (await page.locator('#mail').elementHandle()).contentFrame();
    // HTTPS source preservation is checked separately from embedded-image
    // rendering below; this fixture does not test remote image delivery.
    const remoteQuote=await frame.evaluate(source=>PrismEmailQuote.fromMessage({htmlBody:'<img src="'+source+'" alt="Remote photo">'}).html,remotePhoto);
    assert(remoteQuote.includes('src="'+remotePhoto+'"'),'Sanitizing a quote removed its passive HTTPS image source');
    const rpc=args=>page.evaluate(args=>rpc(args),args);
    const quote=()=>app.frameLocator('#c-quote-frame');
    async function checkRichQuote(){
     await app.locator('#c-quote').waitFor();await quote().getByRole('cell',{name:'Déjà vérifié',exact:true}).waitFor();
     assert.equal(await app.locator('#c-quote-separator').evaluate(el=>el.tagName),'HR');
     const sandbox=(await app.locator('#c-quote-frame').getAttribute('sandbox')||'').split(/\s+/);
     assert(!sandbox.includes('allow-scripts'));assert(!sandbox.includes('allow-same-origin'));
     assert.equal(await quote().locator('table').filter({hasText:'Électricité'}).count(),1);assert.equal(await quote().locator('li').count(),2);
     assert.equal(await quote().locator('strong').filter({hasText:'Élodie'}).count(),1);
     const quotedPhoto=quote().getByAltText('Photo du chantier');
     assert.equal(await quotedPhoto.getAttribute('src'),photo);
     await quotedPhoto.scrollIntoViewIfNeeded();
     await quotedPhoto.evaluate(image=>image.decode());
     assert(await quotedPhoto.evaluate(image=>image.complete&&image.naturalWidth>0),'The passive quoted image did not load');
     state.photos++;
     const link=quote().getByRole('link',{name:'Détails du dossier'});
     assert.equal(await link.getAttribute('href'),'https://details.example.test/chantier');assert.equal(await link.getAttribute('target'),'_blank');
     assert.match(await link.getAttribute('rel'),/noopener/);
     assert.match(await quote().locator('body').textContent(),/Résumé <b>du chantier<\/b>/,'Original headers must be escaped as text');
     assert.equal(await frame.evaluate(()=>typeof window.__quoteUnsafe),'undefined');assert.equal(await page.evaluate(()=>typeof window.__quoteUnsafe),'undefined');
     const isolated=await (await app.locator('#c-quote-frame').elementHandle()).contentFrame();
     assert.equal(await isolated.evaluate(()=>typeof window.__quoteUnsafe),'undefined');
    }
    const opened=await rpc({action:'open',app:'email',folder:'INBOX',uid:17});assert.equal(opened.status,'opened',JSON.stringify(opened));
    assert.equal(await app.locator('#c-to').inputValue(),'support@example.test');
    assert(!opened.body.includes('Électricité'));assert(!opened.body.includes('> '));await checkRichQuote();
    const initialQuote=await frame.evaluate(()=>({text:composeQuoteText,html:composeQuoteHTML}));
    assert.match(initialQuote.text,/Électricité/);assert.match(initialQuote.html,/<table\b/i);
    assert(!/^> /m.test(initialQuote.text),'Original lines should not acquire text quoting prefixes');
    const answer='Bonjour Élodie,\n\nLe dépannage est terminé — déjà vérifié 🙂.\nÀ bientôt !';
    const updated=await rpc({action:'update',revision:opened.revision,body:answer});assert.equal(updated.status,'updated');
    assert.equal(await app.locator('#c-body').inputValue(),answer);await checkRichQuote();
    assert.deepEqual(await frame.evaluate(()=>({text:composeQuoteText,html:composeQuoteHTML})),initialQuote,'An agent body rewrite lost the original rich message');
    await app.locator('#c-body').fill(answer+'\nUne précision manuelle.');
    const stale=await rpc({action:'update',revision:updated.revision,body:'Stale overwrite'});assert.match(stale.error,/changed/);
    const read=await rpc({action:'read'});assert(!read.body.includes('Électricité'));assert(read.body.includes('précision manuelle'));
    await app.locator('#c-file').setInputFiles({name:'réponse.txt',mimeType:'text/plain',buffer:attachment});
    state.canonicalize=true;
    await frame.evaluate(()=>flushDraft());
    const savedID=await frame.evaluate(()=>draftState.id),saved=drafts.get(savedID);
    const canonicalQuote={text:saved.quote_text,html:saved.quote_html};
    assert.equal(saved.body,await app.locator('#c-body').inputValue());assert.equal(canonicalQuote.text,initialQuote.text);assert.notEqual(canonicalQuote.html,initialQuote.html);
    assert.deepEqual(await frame.evaluate(()=>({text:composeQuoteText,html:composeQuoteHTML})),canonicalQuote);
    assert.equal(await frame.evaluate(()=>draftState.conflict),false);
    const confirmedSaves=state.saves;await frame.evaluate(()=>flushDraft());assert.equal(state.saves,confirmedSaves,'Canonical quote triggered another autosave');
    assert.deepEqual(Buffer.from(saved.attachments[0].data,'base64'),attachment);
    await app.getByRole('button',{name:'Save and close draft',exact:true}).click();
    await page.reload();await page.waitForFunction(()=>ready);await app.locator('.mrow').first().waitFor();
    frame=await (await page.locator('#mail').elementHandle()).contentFrame();
    if(width<960)await app.getByRole('button',{name:'Show folders',exact:true}).click();
    await app.locator('.nav-item').filter({hasText:'Prism drafts'}).click();
    await app.locator('.saved-draft').filter({hasText:rich.subject}).click();
    await app.locator('#overlay.open').waitFor();await checkRichQuote();
    assert.equal(await app.locator('#c-body').inputValue(),saved.body);assert.match(await app.locator('#c-atts').textContent(),/réponse.txt/);
    const reopened=await (await page.locator('#mail').elementHandle()).contentFrame();
    assert.equal(await reopened.evaluate(()=>composeAtts[0].text()),attachment.toString());
    assert.equal(await reopened.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true,'The rich quote overflows Mail on mobile');
    if(process.env.PRISM_MAIL_HTML_ARTIFACTS){fs.mkdirSync(process.env.PRISM_MAIL_HTML_ARTIFACTS,{recursive:true});await page.screenshot({path:path.join(process.env.PRISM_MAIL_HTML_ARTIFACTS,'mail-html-'+width+'.png')});}
    // A conflicting edit copied explicitly must retain both quoted representations.
    state.conflict=true;await app.locator('#c-body').fill('Copie locale — texte conservé.');
    await reopened.evaluate(()=>flushDraft().catch(()=>{}));await app.locator('#draft-save-copy').waitFor();
    if(process.env.PRISM_MAIL_HTML_ARTIFACTS){
     await app.locator('#draft-save-copy').scrollIntoViewIfNeeded();
     await page.screenshot({path:path.join(process.env.PRISM_MAIL_HTML_ARTIFACTS,'mail-html-conflict-'+width+'.png')});
    }
    await app.locator('#draft-save-copy').click();await app.locator('.pm-primary').filter({hasText:'Save as new draft'}).click();
    await reopened.waitForFunction(old=>draftState.id!==old&&draftState.saved===draftSnapshot(),savedID);
    const copyID=await reopened.evaluate(()=>draftState.id),copy=drafts.get(copyID);
    assert.equal(copy.quote_text,canonicalQuote.text);assert.equal(copy.quote_html,canonicalQuote.html);assert.equal(copy.attachments.length,1);assert.notEqual(copyID,savedID);
    await app.locator('#send-mail').click();await app.locator('#overlay.open').waitFor({state:'hidden'});
    assert.equal(state.sends.length,1);assert.equal(state.sends[0].body,'Copie locale — texte conservé.');
    assert.equal(state.sends[0].quote_html,canonicalQuote.html);assert.deepEqual(Buffer.from(state.sends[0].attachments[0].data,'base64'),attachment);
    // A late canonical response cannot restore a removed quote or older answer.
    for(const remove of [false,true]){
     await rpc({action:'open',app:'email',folder:'INBOX',uid:17});
     state.holdNextSave=true;state.heldSave=null;
     await app.locator('#c-body').fill('Réponse avant sauvegarde.');
     await reopened.evaluate(()=>{window.pendingQuoteSave=flushDraft();});
     const deadline=Date.now()+5000;while(!state.heldSave&&Date.now()<deadline)await new Promise(resolve=>setTimeout(resolve,10));
     assert(state.heldSave,'The draft response was not held');
     if(remove)await app.locator('#remove-quote').click();
     const latest='Nouvelle réponse pendant sauvegarde — '+(remove?'citation retirée.':'citation conservée.');
     await app.locator('#c-body').fill(latest);state.heldSave.release();
     await reopened.evaluate(()=>pendingQuoteSave);
     assert.equal(await app.locator('#c-body').inputValue(),latest);
     const latestDraft=drafts.get(await reopened.evaluate(()=>draftState.id));assert.equal(latestDraft.body,latest);
     if(remove){assert.equal(latestDraft.quote_html,'');assert.equal(latestDraft.quote_text,'');assert.equal(await app.locator('#c-quote').isVisible(),false);}
     else{assert(latestDraft.quote_html);assert.equal(await reopened.evaluate(()=>composeQuoteHTML),latestDraft.quote_html);await checkRichQuote();}
     assert.equal(await reopened.evaluate(()=>draftState.conflict),false);
     const afterRace=state.saves;await reopened.evaluate(()=>flushDraft());assert.equal(state.saves,afterRace,'An acknowledged canonical snapshot kept resaving');
     await reopened.evaluate(()=>closeCompose(true));
    }
    // Old drafts remain literal text; no automatic HTML interpretation or migration.
    await reopened.evaluate(id=>openSavedDraft(id),legacy.id);
    assert.equal(await app.locator('#c-body').inputValue(),legacy.body);assert.equal(await app.locator('#c-quote').isVisible(),false);
    await reopened.evaluate(()=>closeCompose(true));
    await rpc({action:'open',app:'email',folder:'INBOX',uid:19});await app.locator('#c-quote').waitFor();
    assert.equal(await quote().locator('table').filter({hasText:'ceci est du code'}).count(),0);assert.match(await quote().locator('body').textContent(),/<table><tr><td>ceci est du code/);
    assert.match(await quote().locator('body').textContent(),/&lt;reste littéral&gt;/);
    await app.locator('#remove-quote').click();await reopened.evaluate(()=>flushDraft());
    const removed=drafts.get(await reopened.evaluate(()=>draftState.id));assert.equal(removed.quote_text,'');assert.equal(removed.quote_html,'');
    assert.equal(await app.locator('#c-quote').isVisible(),false);
    assert.equal(await reopened.evaluate(()=>document.documentElement.scrollWidth<=innerWidth),true,'Mail overflows on mobile');
    assert.equal(await app.locator('.compose-foot').evaluate(el=>el.scrollWidth<=el.clientWidth),true,'Composer actions overflow');
    assert.deepEqual(errors,[]);assert.deepEqual(unexpected,[]);assert(state.photos>0,'Passive quoted images should remain available');
    console.log('Mail HTML '+width+': rich isolated quote, escaped headers, passive images, plain agent edits, stale revision, draft reload/copy, server canonicalization, typing/removal races, UTF-8 attachments and saved simulated send passed.');
   }finally{state.heldSave?.release();await context.close();}
  }
 }finally{await browser.close();}
})().catch(error=>{console.error(error);process.exitCode=1;});
