const {test}=require('node:test');
const assert=require('node:assert/strict');
const {readFileSync}=require('node:fs');
const path=require('node:path');
const vm=require('node:vm');
const source=readFileSync(path.join(__dirname,'../apps/email-drafts.js'),'utf8');

const deferred=()=>{let resolve,reject;const promise=new Promise((yes,no)=>{resolve=yes;reject=no;});return {promise,resolve,reject};};
const draft=(id,revision=3,extra={})=>({id,revision,status:'draft',subject:'Draft '+id,to:'reader@example.test',updatedAt:'2026-11-29T12:00:00Z',...extra});

function fixture({drafts=[draft(12),draft(34)],confirm=async()=>true,request}={}) {
 let activeElement=null,composeCloses=0,composeOpens=0;
 class Element {
  constructor(tag){this.tagName=tag.toUpperCase();this.children=[];this.parentNode=null;this.className='';this.textContent='';this.attributes={};this.handlers={};this.disabled=false;this.hidden=false;this.open=false;}
  append(...nodes){for(const node of nodes){this.children.push(node);node.parentNode=this;}}
  remove(){if(this.parentNode){this.parentNode.children=this.parentNode.children.filter(child=>child!==this);this.parentNode=null;}}
  setAttribute(name,value){this.attributes[name]=value;}
  addEventListener(name,handler){this.handlers[name]=handler;}
  querySelectorAll(selector){const match=node=>selector.startsWith('.')?node.className.split(' ').includes(selector.slice(1)):node.tagName.toLowerCase()===selector;return this.children.flatMap(child=>[...(match(child)?[child]:[]),...child.querySelectorAll(selector)]);}
  querySelector(selector){return this.querySelectorAll(selector)[0]||null;}
  showModal(){this.open=true;}
  close(){this.open=false;this.handlers.close?.();}
  focus(){activeElement=this;}
 }
 const body=new Element('body'),classes=new Set(),fields={'draft-count':new Element('span')};
 fields.overlay={classList:{contains:name=>classes.has(name)}};
 const calls=[],confirmations=[],toasts=[];
 const ctx=vm.createContext({
  document:{body,createElement:tag=>new Element(tag),getElementById:id=>fields[id],addEventListener(){}},
  crypto:{randomUUID:()=> 'fixture-client'},setTimeout:()=>1,clearTimeout(){},addEventListener(){},
  toggleFolders(){},publishMailContext(){},renderComposeAtts(){},
  closeCompose:async()=>{composeCloses++;classes.delete('open');return true;},
  openCompose:()=>{composeOpens++;},
  PrismModal:{confirm:async(text,options)=>{confirmations.push({text,options});return confirm(text,options);}},
  PrismAPI:{toast:message=>toasts.push(message),api:async(url,options)=>{
   calls.push({url,options});
   if(request){const result=request(url,options,calls.length);if(result!==undefined)return result;}
   if(url==='/api/email/drafts'&&!options)return {drafts:structuredClone(drafts)};
   if(options?.method==='DELETE')return {deleted:true};
   throw Error('Unexpected mocked request: '+url);
  }}
 });
 vm.runInContext("let composeGeneration=1,composeAtts=[],replyUid=0,replyFolder='INBOX',sendingMail=false,cfg={},mailAccount='fixture-mailbox';",ctx);
 vm.runInContext(source,ctx);
 const run=script=>vm.runInContext(script,ctx);
 return {run,body,classes,fields,calls,confirmations,toasts,
  get dialog(){return body.querySelector('dialog');},get activeElement(){return activeElement;},
  get composeCloses(){return composeCloses;},get composeOpens(){return composeOpens;},
  openComposer(state){classes.add('open');run('draftState='+state);}
 };
}
const rows=f=>f.dialog.querySelectorAll('.saved-draft-row');
const deletes=f=>f.dialog.querySelectorAll('.saved-draft-delete');
const mutations=f=>f.calls.filter(call=>call.options);

test('each saved draft has distinct sibling Open and Delete buttons',async()=>{
 const f=fixture();await f.run('showSavedDrafts()');
 assert.equal(rows(f).length,2);
 for(const row of rows(f)){
  const open=row.querySelector('.saved-draft'),remove=row.querySelector('.saved-draft-delete');
  assert.equal(open.parentNode,row);assert.equal(remove.parentNode,row);
  assert.equal(open.tagName,'BUTTON');assert.equal(remove.tagName,'BUTTON');
  assert.equal(remove.textContent,'Delete draft');assert.equal(remove.type,'button');
  assert.equal(open.querySelector('button'),null);
 }
 assert.equal(f.dialog.querySelector('.saved-drafts-status').attributes.role,'alert');
});

test('cancelling deletion changes no draft or composer and returns keyboard focus',async()=>{
 const f=fixture({confirm:async()=>false});f.openComposer('{id:99,clientID:"other",pending:Promise.resolve()}');
 await f.run('showSavedDrafts()');const remove=deletes(f)[0];await remove.onclick();
 assert.equal(mutations(f).length,0);assert.equal(rows(f).length,2);assert.equal(f.fields['draft-count'].textContent,2);
 assert.equal(f.composeCloses,0);assert.equal(f.composeOpens,0);assert.equal(f.classes.has('open'),true);
 assert.equal(f.run('draftState.id'),99);assert.equal(f.activeElement,remove);assert.equal(remove.disabled,false);
 assert.equal(f.confirmations.length,1);assert.equal(f.confirmations[0].options.danger,true);
 assert.equal(f.confirmations[0].options.okLabel,'Delete draft');
});

test('confirmed deletion uses the listed revision, removes only its row and leaves the dialog and another composer open',async()=>{
 const f=fixture({drafts:[draft(12,7),draft(34,8)]});f.openComposer('{id:99,clientID:"other",pending:Promise.resolve()}');
 await f.run('showSavedDrafts()');const second=rows(f)[1],nextOpen=second.querySelector('.saved-draft');
 await deletes(f)[0].onclick();
 assert.equal(mutations(f).length,1);assert.equal(mutations(f)[0].url,'/api/email/drafts?id=12&revision=7');
 assert.equal(mutations(f)[0].options.method,'DELETE');
 assert.equal(rows(f).length,1);assert.equal(rows(f)[0],second);assert.equal(f.fields['draft-count'].textContent,1);
 assert.equal(f.run('savedDrafts[0].id'),34);assert.equal(f.dialog.open,true);assert.equal(f.activeElement,nextOpen);
 assert.equal(f.composeCloses,0);assert.equal(f.composeOpens,0);assert.equal(f.run('draftState.id'),99);
 assert.equal(f.calls.length,2);
});

test('deleting the last draft shows the empty state and focuses Close',async()=>{
 const f=fixture({drafts:[draft(12)]});await f.run('showSavedDrafts()');await deletes(f)[0].onclick();
 assert.equal(rows(f).length,0);assert.equal(f.fields['draft-count'].textContent,'');
 assert.equal(f.dialog.querySelector('.saved-draft-list').children[0].textContent,'No saved drafts.');
 assert.equal(f.activeElement.textContent,'Close');assert.equal(f.dialog.open,true);
});

for(const status of [409,503])test(`${status} keeps the row and original revision with an inline error and no automatic retry`,async()=>{
 const f=fixture({request:(url,options)=>{if(options?.method==='DELETE'){const error=Error('Storage unavailable');error.status=status;throw error;}}});
 await f.run('showSavedDrafts()');const row=rows(f)[0],remove=deletes(f)[0];await remove.onclick();
 assert.equal(rows(f)[0],row);assert.equal(f.fields['draft-count'].textContent,2);assert.equal(f.run('savedDrafts[0].revision'),3);
 const error=f.dialog.querySelector('.saved-drafts-status');assert.equal(error.hidden,false);assert.match(error.textContent,/Draft not deleted/);
 assert.match(error.textContent,status===409?/Reopen Prism drafts/:/Storage unavailable/);
 assert.equal(f.calls.length,2);assert.equal(mutations(f).length,1);assert.equal(remove.disabled,false);assert.equal(f.activeElement,remove);
});

test('unconfirmed sends are visibly protected even if the delete handler is invoked directly',async()=>{
 const f=fixture({drafts:[draft(12,3,{status:'sending'})]});await f.run('showSavedDrafts()');const remove=deletes(f)[0];
 assert.equal(remove.disabled,true);assert.match(rows(f)[0].querySelector('.saved-draft-reason').textContent,/Check Sent/);
 assert.equal(remove.attributes['aria-describedby'],rows(f)[0].querySelector('.saved-draft-reason').id);
 await remove.onclick();assert.equal(f.confirmations.length,0);assert.equal(mutations(f).length,0);assert.equal(rows(f).length,1);
});

for(const state of ['{id:12,clientID:"open",pending:Promise.resolve()}','{id:0,clientID:"same-client",pending:Promise.resolve()}'])
 test('an open or still-saving matching composer cannot be deleted from its list',async()=>{
  const f=fixture({drafts:[draft(12,3,{client_id:'same-client'})]});f.openComposer(state);await f.run('showSavedDrafts()');
  const remove=deletes(f)[0];assert.equal(remove.disabled,true);assert.match(rows(f)[0].querySelector('.saved-draft-reason').textContent,/Close this draft/);
  await remove.onclick();assert.equal(f.confirmations.length,0);assert.equal(mutations(f).length,0);assert.equal(f.composeCloses,0);assert.equal(f.classes.has('open'),true);
 });

test('a matching composer opened during confirmation prevents deletion after confirmation',async()=>{
 const confirmation=deferred(),f=fixture({confirm:()=>confirmation.promise});await f.run('showSavedDrafts()');
 const remove=deletes(f)[0],deleting=remove.onclick();f.openComposer('{id:12,clientID:"open",pending:Promise.resolve()}');
 confirmation.resolve(true);await deleting;
 assert.equal(mutations(f).length,0);assert.equal(rows(f).length,2);assert.equal(f.composeCloses,0);assert.equal(f.classes.has('open'),true);
 assert.equal(remove.disabled,true);assert.match(f.dialog.querySelector('.saved-drafts-status').textContent,/Close this draft/);
 assert.equal(f.activeElement,rows(f)[0].querySelector('.saved-draft'));
});

test('duplicate delete events share one confirmation and one DELETE',async()=>{
 const confirmation=deferred(),f=fixture({confirm:()=>confirmation.promise});await f.run('showSavedDrafts()');
 const remove=deletes(f)[0],first=remove.onclick();await remove.onclick();assert.equal(f.confirmations.length,1);
 confirmation.resolve(true);await first;assert.equal(mutations(f).length,1);assert.equal(rows(f).length,1);
});

test('an older list revision is sent unchanged even if a newer summary arrived',async()=>{
 const f=fixture();await f.run('showSavedDrafts()');f.run('savedDrafts=[{id:12,revision:99},{id:34,revision:8}]');
 await deletes(f)[0].onclick();assert.equal(mutations(f)[0].url,'/api/email/drafts?id=12&revision=3');
});

test('an in-flight draft load cannot reopen the draft after it was deleted',async()=>{
 const reading=deferred(),f=fixture({request:url=>url==='/api/email/drafts?id=12'?reading.promise:undefined});
 await f.run('showSavedDrafts()');const opening=f.run('openSavedDraft(12)');await deletes(f)[0].onclick();
 reading.resolve({draft:draft(12),mailboxChanged:false});await assert.rejects(opening,/changed while it was loading/);
 assert.equal(f.composeOpens,0);assert.equal(f.composeCloses,0);assert.equal(rows(f).length,1);
});

test('an older summary response cannot restore a successfully deleted draft or badge',async()=>{
 const reading=deferred();let summaries=0;
 const f=fixture({request:(url,options)=>{if(url==='/api/email/drafts'&&!options&&++summaries===2)return reading.promise;}});
 await f.run('showSavedDrafts()');const loading=f.run('loadSavedDrafts()');await deletes(f)[0].onclick();
 reading.resolve({drafts:[draft(12),draft(34)]});await loading;
 assert.equal(f.run('savedDrafts.length'),1);assert.equal(f.run('savedDrafts[0].id'),34);assert.equal(f.fields['draft-count'].textContent,1);
});
