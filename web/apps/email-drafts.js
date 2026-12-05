// Persistent, account-scoped drafts. Saves are serialized; a stale response may
// acknowledge its own snapshot, but never replace newer text in the composer.
let draftState = null, draftSaveTimer = null, savedDrafts = [], draftListGeneration = 0;
const draftListDeletions = new Set(), draftDeleteGenerations = new Map();
const draftFields = ['to', 'cc', 'bcc', 'subject', 'body'];
const draftAttachmentLimit = 20 * 1024 * 1024;
let forwardState = null;
let composeQuoteText = '', composeQuoteHTML = '';

function forwardAttachmentsBlocked() {
  return !!(forwardState && forwardState.generation===composeGeneration && !forwardState.complete);
}
function resetForwardAttachments() {
  forwardState?.controller?.abort();
  forwardState=null;
  const retry=document.getElementById('forward-retry');if(retry)retry.hidden=true;
  const skip=document.getElementById('forward-skip');if(skip)skip.hidden=true;
}
async function ensureForwardAttachments() {
  const state=forwardState;
  if(!state||state.generation!==composeGeneration)return;
  if(state.pending)await state.pending;
  if(forwardState!==state||state.generation!==composeGeneration)throw Error('The composer changed while attachments were loading.');
  if(!state.complete)throw Error(state.error||'The original attachments are still loading.');
}
function startForwardAttachments(message, sourceFolder, sourceAccount='') {
  if(!message.attachments?.length)return Promise.resolve(true);
  forwardState={generation:composeGeneration,uid:message.uid,folder:sourceFolder,account:sourceAccount,
    attachments:message.attachments.slice(),controller:null,pending:null,complete:false,error:''};
  return retryForwardAttachments();
}
async function retryForwardAttachments() {
  const state=forwardState;
  if(!state||state.generation!==composeGeneration||state.complete)return false;
  if(state.pending)return state.pending;
  const active=()=>forwardState===state&&composeGeneration===state.generation&&draftIsOpen();
  state.controller=new AbortController();state.error='';
  clearTimeout(draftSaveTimer);
  const retry=document.getElementById('forward-retry');if(retry)retry.hidden=true;
  const skip=document.getElementById('forward-skip');if(skip)skip.hidden=true;
  document.getElementById('c-err').textContent='';
  document.getElementById('send-mail').disabled=true;
  setDraftStatus('Loading original attachments…');publishMailContext();
  state.pending=(async()=>{
    const files=[];
    let size=composeAtts.reduce((total,file)=>total+file.size,0);
    if(size+state.attachments.reduce((total,file)=>total+Math.max(0,Number(file.size)||0),0)>draftAttachmentLimit)throw Error('Attachments exceed the 20 MB draft limit.');
    for(let index=0;index<state.attachments.length;index++){
      const attachment=state.attachments[index];
      const query=new URLSearchParams({folder:state.folder,uid:String(state.uid),i:String(index)});
      if(state.account)query.set('account',state.account);
      const response=await fetch('/api/email/attachment?'+query,{credentials:'same-origin',signal:state.controller.signal});
      if(!response.ok){const error=Error('Could not load '+attachment.filename+': '+await PrismAPI.failure(response));error.status=response.status;throw error;}
      const blob=await response.blob();
      if(!active())return false;
      size+=blob.size;
      if(size>draftAttachmentLimit)throw Error('Attachments exceed the 20 MB draft limit.');
      files.push(new File([blob],attachment.filename,{type:attachment.contentType||blob.type||'application/octet-stream'}));
      setDraftStatus('Loading original attachments ('+(index+1)+'/'+state.attachments.length+')…');
    }
    if(!active())return false;
    // Publish the originals together only after every attachment has arrived.
    // A retry cannot duplicate a partial download or send an incomplete forward.
    if(composeAtts.reduce((total,file)=>total+file.size,0)+files.reduce((total,file)=>total+file.size,0)>draftAttachmentLimit)throw Error('Attachments exceed the 20 MB draft limit.');
    composeAtts.push(...files);state.complete=true;
    if(state.mailboxChanged&&draftState){draftState.blocked=false;draftState.mailboxChanged=false;document.getElementById('draft-save-copy').hidden=true;}
    renderComposeAtts();scheduleDraftSave(true);publishMailContext();
    return true;
  })().catch(error=>{
    if(active()){
      state.error=error.message+' Your message is kept here. Retry loading the originals before sending.';
      if(error.status===409&&draftState){state.mailboxChanged=true;draftState.mailboxChanged=true;document.getElementById('draft-save-copy').hidden=false;}
      document.getElementById('c-err').textContent=state.error;
      setDraftStatus('Original attachments not loaded',true);
      if(retry)retry.hidden=false;
      if(skip)skip.hidden=error.status===409;
    }
    return false;
  }).finally(()=>{
    state.pending=null;
    if(active())setComposerDisabled(sendingMail||!!draftState?.blocked);
  });
  return state.pending;
}
async function continueWithoutForwardAttachments() {
  const state=forwardState;
  if(!state||state.pending||state.complete||state.generation!==composeGeneration)return;
  if(!await PrismModal.confirm('Continue without the original attachments? Only this message text and files you attached yourself will be included.',{okLabel:'Continue without originals'}))return;
  if(forwardState!==state||state.generation!==composeGeneration)return;
  resetForwardAttachments();
  document.getElementById('c-err').textContent='';
  setComposerDisabled(sendingMail||!!draftState?.blocked);
  scheduleDraftSave();publishMailContext();
}

function draftValues() {
  return Object.fromEntries(draftFields.map(key => [key, document.getElementById('c-' + key).value]));
}
function draftSnapshot() {
  return JSON.stringify({...draftValues(), quote_text:composeQuoteText, quote_html:composeQuoteHTML, uid:replyUid, folder:replyFolder,
    attachments:composeAtts.map(f => [f.name,f.size,f.lastModified])});
}
function draftIsOpen() { return document.getElementById('overlay').classList.contains('open'); }
function setDraftStatus(text, bad=false) {
  const el=document.getElementById('c-status');
  if(el){el.textContent=text;el.classList.toggle('save-error',bad);}
}
function resetDraftState(saved) {
  clearTimeout(draftSaveTimer);
  draftState={id:saved?.id || 0,revision:saved?.revision || 0,
    clientID:saved?.client_id || crypto.randomUUID(),generation:composeGeneration,
    account:typeof mailAccount==='string'?mailAccount:'',
    saved:saved?draftSnapshot():'',attachmentsVersion:0,savedAttachmentsVersion:saved?0:-1,
    pending:null,conflict:false,blocked:saved?.status==='sending',mailboxChanged:false};
  setDraftStatus(saved?.status==='sending'?'Send not confirmed. Check Sent before sending a copy.':saved?'Saved in Prism':'Draft not saved yet',draftState.blocked);
  document.getElementById('draft-save-copy').hidden=!draftState.blocked;
  setComposerDisabled(draftState.blocked);
}
function draftHasContent() {
  const v=draftValues(),sig=cfg?.signature?.trim();
  return !!(v.to.trim()||v.cc.trim()||v.bcc.trim()||v.subject.trim()||composeAtts.length||composeQuoteText||composeQuoteHTML||
    (v.body.trim() && v.body.trim()!==('-- \n'+(sig||'')).trim()));
}
function scheduleDraftSave(attachmentsChanged=false) {
  if(!draftState||!draftIsOpen()||sendingMail)return;
  if(attachmentsChanged)draftState.attachmentsVersion++;
  publishMailContext();
  clearTimeout(draftSaveTimer);
  if(forwardAttachmentsBlocked())return;
  if(draftState.conflict||draftState.blocked)return;
  if(draftSnapshot()===draftState.saved){setDraftStatus('Saved in Prism');return;}
  if(!draftState.id&&!draftHasContent())return;
  setDraftStatus('Unsaved changes');
  draftSaveTimer=setTimeout(()=>flushDraft().catch(()=>{}),500);
}
async function attachmentJSON(file) {
  const data=await new Promise((resolve,reject)=>{
    const reader=new FileReader();reader.onerror=()=>reject(Error('Could not read attachment '+file.name));
    reader.onload=()=>resolve(String(reader.result).split(',')[1]||'');reader.readAsDataURL(file);
  });
  return {filename:file.name,content_type:file.type||'application/octet-stream',data};
}
async function flushDraft(options={}) {
  clearTimeout(draftSaveTimer);
  const state=draftState;
  if(!state||!draftIsOpen())return null;
  await ensureForwardAttachments();
  if(draftState!==state||!draftIsOpen())return null;
  if(state.pending){await state.pending;if(draftState!==state)return null;return flushDraft(options);}
  if(state.conflict)throw Error('This draft changed elsewhere. Save your edits as a new draft or reopen the saved version.');
  if(state.blocked)throw Error('This draft is read-only. Check its mailbox and send status before saving a copy.');
  if(!state.id&&!draftHasContent())return null;
  const snapshot=draftSnapshot();
  if(snapshot===state.saved)return state;
  const values=draftValues(),attachmentVersion=state.attachmentsVersion;
  const payload={...values,quote_text:composeQuoteText,quote_html:composeQuoteHTML,id:state.id,revision:state.revision,client_id:state.clientID,uid:replyUid,folder:replyFolder};
  if(state.account)payload.account=state.account;
  const files=composeAtts.slice();
  state.pending=(async()=>{
    setDraftStatus('Saving…');
    if(attachmentVersion!==state.savedAttachmentsVersion){
      if(files.reduce((n,f)=>n+f.size,0)>draftAttachmentLimit)throw Error('Attachments exceed the 20 MB draft limit. Remove a file to save.');
      payload.attachments=await Promise.all(files.map(attachmentJSON));
    }
    const response=await PrismAPI.api('/api/email/drafts',PrismAPI.body('POST',payload));
    const saved=response.draft;
    if(!saved?.id||!Number.isInteger(saved.revision))throw Error('The server did not confirm the saved draft.');
    if(draftState!==state)return;
    if(response.replayed){
      state.id=saved.id;state.revision=saved.revision;
      const error=Error('An earlier save was received. Reopen its saved version, or keep these edits as a new draft.');error.status=409;throw error;
    }
    if(draftFields.some(key=>(saved[key]||'')!==payload[key])){
      const error=Error('The saved draft has newer edits. Your local text is still here.');error.status=409;throw error;
    }
    const canonicalText=saved.quote_text||'',canonicalHTML=saved.quote_html||'';
    const canonicalSnapshot=JSON.stringify({...JSON.parse(snapshot),quote_text:canonicalText,quote_html:canonicalHTML});
    if(composeQuoteText===payload.quote_text&&composeQuoteHTML===payload.quote_html){
      const changed=composeQuoteText!==canonicalText||composeQuoteHTML!==canonicalHTML;
      composeQuoteText=canonicalText;composeQuoteHTML=canonicalHTML;
      if(changed&&typeof renderComposeQuote==='function')renderComposeQuote();
    }
    state.id=saved.id;state.revision=saved.revision;state.saved=canonicalSnapshot;state.savedAttachmentsVersion=attachmentVersion;
    setDraftStatus(draftSnapshot()===canonicalSnapshot?'Saved in Prism':'Unsaved changes');
    loadSavedDrafts().catch(()=>{});
  })().catch(error=>{
    if(draftState===state){
      if(error.status===409||error.status===404){state.conflict=true;document.getElementById('draft-save-copy').hidden=false;}
      setDraftStatus('Not saved — '+error.message,true);
    }
    throw error;
  }).finally(()=>{state.pending=null;});
  await state.pending;
  if(draftState===state&&draftSnapshot()!==state.saved)return flushDraft(options);
  return state;
}
function setComposerDisabled(disabled) {
  for(const key of draftFields)document.getElementById('c-'+key).disabled=disabled;
  document.getElementById('c-file').disabled=disabled;
  document.getElementById('send-mail').disabled=disabled||forwardAttachmentsBlocked();
  document.getElementById('discard-draft').disabled=disabled;
  const remove=document.getElementById('remove-quote');if(remove)remove.disabled=disabled;
  document.querySelectorAll('#c-atts .att-x').forEach(b=>b.disabled=disabled);
}
async function loadSavedDrafts() {
  const generation=++draftListGeneration;
  try{
    const result=await PrismAPI.api('/api/email/drafts');
    if(generation!==draftListGeneration)return;
    savedDrafts=result.drafts||[];
    const count=document.getElementById('draft-count');if(count)count.textContent=savedDrafts.length||'';
  }catch(error){
    const count=document.getElementById('draft-count');if(count)count.textContent='!';
    throw error;
  }
}
function draftListDeleteReason(draft) {
  if(draft.status==='sending')return 'Send not confirmed. Check Sent before deleting this draft.';
  if(draftIsOpen()&&draftState&&(
    draftState.id&&String(draftState.id)===String(draft.id)||
    draft.client_id&&draftState.clientID===draft.client_id
  ))return 'Close this draft before deleting it from this list.';
  return '';
}
async function deleteSavedDraftFromList(draft, view) {
  const {row,list,status,button,dialog,close}=view,id=String(draft.id);
  let focusTarget=button;
  const showError=message=>{status.textContent=message;status.hidden=false;};
  const reason=draftListDeleteReason(draft);
  if(reason){showError(reason);return;}
  if(draftListDeletions.has(id))return;
  draftListDeletions.add(id);button.disabled=true;
  try{
    if(!await PrismModal.confirm('Delete this draft and its attachments from Prism?',{danger:true,okLabel:'Delete draft'}))return;
    // The composer may have changed while the confirmation was open. Its own
    // discard action coordinates with autosave; the list never closes it.
    const changedReason=draftListDeleteReason(draft);
    if(changedReason){showError(changedReason);return;}
    draftDeleteGenerations.set(id,(draftDeleteGenerations.get(id)||0)+1);
    status.textContent='';status.hidden=true;button.textContent='Deleting…';
    await PrismAPI.api('/api/email/drafts?id='+encodeURIComponent(id)+'&revision='+encodeURIComponent(draft.revision),{method:'DELETE'});
    // Invalidate any summaries fetched before the deletion completed.
    draftListGeneration++;
    savedDrafts=savedDrafts.filter(saved=>String(saved.id)!==id);
    const count=document.getElementById('draft-count');if(count)count.textContent=savedDrafts.length||'';
    const rows=[...list.querySelectorAll('.saved-draft-row')],index=rows.indexOf(row);
    focusTarget=rows[index+1]?.querySelector('.saved-draft')||rows[index-1]?.querySelector('.saved-draft')||close;
    row.remove();
    if(!list.children.length){const empty=document.createElement('p');empty.textContent='No saved drafts.';list.append(empty);}
  }catch(error){
    const message=error.status===409?'Draft not deleted — this draft changed or is being sent. Reopen Prism drafts to load its latest version.':'Draft not deleted — '+error.message;
    showError(message);
    if(!dialog.open)PrismAPI.toast(message);
  }finally{
    draftListDeletions.delete(id);button.textContent='Delete draft';
    button.disabled=!!draftListDeleteReason(draft);
    if(dialog.open)(focusTarget.disabled?row.querySelector('.saved-draft'):focusTarget)?.focus();
  }
}
async function showSavedDrafts() {
  try{await loadSavedDrafts();}catch(error){PrismAPI.toast('Could not load drafts: '+error.message);return;}
  toggleFolders(false);
  const dialog=document.createElement('dialog');dialog.className='mail-dialog saved-drafts';
  const heading=document.createElement('h3');heading.textContent='Prism drafts';
  const description=document.createElement('p');description.textContent='Saved on this Prism server, separately from your mailbox’s Drafts folder.';
  const status=document.createElement('p');status.className='saved-drafts-status';status.setAttribute('role','alert');status.hidden=true;
  const list=document.createElement('div');list.className='saved-draft-list';
  const footer=document.createElement('div');footer.className='dialog-footer';
  const close=document.createElement('button');close.type='button';close.className='btn';close.textContent='Close';close.autofocus=true;close.onclick=()=>dialog.close();footer.append(close);
  dialog.append(heading,description,status,list,footer);
  if(!savedDrafts.length){const empty=document.createElement('p');empty.textContent='No saved drafts.';list.append(empty);}
  for(const draft of savedDrafts){
    const row=document.createElement('div');row.className='saved-draft-row';
    const button=document.createElement('button');button.type='button';button.className='saved-draft';
    const title=document.createElement('strong');title.textContent=draft.subject||'(no subject)';
    const recipients=document.createElement('span');recipients.textContent=draft.to||draft.cc||draft.bcc||'No recipient yet';
    const meta=document.createElement('small');meta.textContent=new Date(draft.updatedAt).toLocaleString()+
      (draft.attachmentCount?' · '+draft.attachmentCount+' attachment(s)':'')+(draft.status==='sending'?' · send not confirmed':'');
    button.append(title,recipients,meta);button.onclick=async()=>{
      if(draftIsOpen()&&!await closeCompose())return;
      try{await openSavedDraft(draft.id);dialog.close();}catch(error){PrismAPI.toast('Could not open draft: '+error.message);}
    };
    const remove=document.createElement('button');remove.type='button';remove.className='btn saved-draft-delete';remove.textContent='Delete draft';
    const reason=draftListDeleteReason(draft);
    if(reason){
      remove.disabled=true;remove.title=reason;
      const explanation=document.createElement('small');explanation.className='saved-draft-reason';explanation.id='draft-delete-reason-'+draft.id;explanation.textContent=reason;
      remove.setAttribute('aria-describedby',explanation.id);row.append(button,remove,explanation);
    }else row.append(button,remove);
    remove.onclick=()=>deleteSavedDraftFromList(draft,{row,list,status,button:remove,dialog,close});
    list.append(row);
  }
  dialog.addEventListener('close',()=>dialog.remove());document.body.append(dialog);dialog.showModal();
}
async function openSavedDraft(id) {
  const key=String(id),deletionGeneration=draftDeleteGenerations.get(key)||0;
  if(draftListDeletions.has(key))throw Error('This draft is being deleted.');
  if(draftIsOpen())throw Error('Close the current draft first.');
  const generation=composeGeneration;
  const {draft,mailboxChanged}=await PrismAPI.api('/api/email/drafts?id='+encodeURIComponent(id));
  if(draftListDeletions.has(key)||(draftDeleteGenerations.get(key)||0)!==deletionGeneration)throw Error('This draft changed while it was loading. Reopen the saved draft list.');
  if(generation!==composeGeneration||draftIsOpen())throw Error('Another draft was opened while this one loaded.');
  const files=(draft.attachments||[]).map(a=>{
    const bytes=Uint8Array.from(atob(a.data||''),c=>c.charCodeAt(0));
    return new File([bytes],a.filename,{type:a.content_type||'application/octet-stream'});
  });
  replyUid=draft.uid||0;
  openCompose('Saved draft',draft.to,draft.subject,draft.body,draft.folder||'INBOX',draft.cc,draft.bcc,true,{text:draft.quote_text||'',html:draft.quote_html||''});
  composeAtts=files;renderComposeAtts();resetDraftState(draft);
  if(mailboxChanged){
    draftState.blocked=true;draftState.mailboxChanged=true;
    setDraftStatus('This draft belongs to a different mailbox. Save a copy to use the current account.',true);
    document.getElementById('draft-save-copy').hidden=false;setComposerDisabled(true);
  }
  publishMailContext();
}
async function saveDraftCopy() {
  if(!draftState||sendingMail)return;
  const prior=draftState,generation=composeGeneration;
  let copyAccount;
  try{
    const connection=await PrismAPI.api('/api/email/config');
    if(typeof connection.account!=='string'||!connection.account)throw Error('The current mailbox is unavailable. Reconnect it before saving a copy.');
    copyAccount=connection.account;
  }catch(error){if(draftState===prior&&composeGeneration===generation)document.getElementById('c-err').textContent=error.message;return;}
  if(draftState!==prior||composeGeneration!==generation)return;
  const mailboxChanged=prior.mailboxChanged||prior.account!==copyAccount;
  const missingOriginals=!!forwardState?.mailboxChanged;
  const warning=missingOriginals?'Save a copy for the currently connected mailbox? The original attachments could not be loaded and will not be included. Your text and files you attached yourself will be kept.':
    draftState.blocked||mailboxChanged?'Save a copy for the currently connected mailbox? If an earlier send was interrupted, check Sent first to avoid sending the message twice.':
    'Keep these edits as a new draft? The existing saved version will remain unchanged.';
  if(!await PrismModal.confirm(warning,{okLabel:'Save as new draft'}))return;
  if(draftState!==prior||composeGeneration!==generation)return;
  if(prior.pending)await prior.pending.catch(()=>{});
  if(draftState!==prior||composeGeneration!==generation)return;
  // IMAP UIDs belong to one mailbox. A copy under a new account is a new
  // message, not a reply to whichever message happens to have the old UID.
  if(mailboxChanged){replyUid=0;replyFolder='INBOX';}
  if(missingOriginals)resetForwardAttachments();
  resetDraftState();
  draftState.account=copyAccount;
  try{await flushDraft();PrismAPI.toast('Saved as a new draft.','ok');}catch(error){document.getElementById('c-err').textContent=error.message;}
}
async function discardCompose() {
  if(sendingMail||!draftState||draftState.blocked)return;
  const state=draftState,generation=composeGeneration;
  if(!await PrismModal.confirm('Delete this draft and its attachments from Prism?',{danger:true,okLabel:'Delete draft'}))return;
  if(generation!==composeGeneration)return;
  clearTimeout(draftSaveTimer);
  resetForwardAttachments();
  try{
    if(state.pending)await state.pending;
    if(state.id)await PrismAPI.api('/api/email/drafts?id='+state.id+'&revision='+state.revision,{method:'DELETE'});
    await closeCompose(true);loadSavedDrafts().catch(()=>{});
  }catch(error){setDraftStatus('Draft not deleted — '+error.message,true);}
}
document.addEventListener('input',e=>{if(draftFields.some(k=>e.target.id==='c-'+k))scheduleDraftSave();});
addEventListener('beforeunload',e=>{
  if(sendingMail||(draftIsOpen()&&draftState&&(draftState.pending||draftHasContent()&&draftSnapshot()!==draftState.saved))){e.preventDefault();e.returnValue='';}
});
document.addEventListener('visibilitychange',()=>{if(document.hidden&&draftIsOpen())flushDraft().catch(()=>{});});
