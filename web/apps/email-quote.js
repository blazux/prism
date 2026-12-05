// Mail keeps the editable answer separate from the original message.
globalThis.PrismEmailQuote = (() => {
  const escape = value => String(value ?? '').replace(/[&<>"']/g, char => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[char]));
  function html(message) {
    if (typeof message.htmlBody === 'string' && message.htmlBody) return message.htmlBody;
    return message.bodyIsHTML === true ? (message.body || '') : '';
  }
  function text(message) {
    if (message.bodyIsHTML !== true && typeof message.body === 'string' && message.body) return message.body;
    const original = html(message);
    if (!original) return message.body || '';
    const doc = new DOMParser().parseFromString(original, 'text/html');
    doc.querySelectorAll('head,style,script,noscript,template').forEach(node => node.remove());
    doc.querySelectorAll('br').forEach(node => node.replaceWith('\n'));
    doc.querySelectorAll('a[href]').forEach(node => { const href=node.getAttribute('href');if(/^(https?:|mailto:)/i.test(href)&&href!==node.textContent)node.append(' ('+href+')'); });
    doc.querySelectorAll('td,th').forEach(node => node.append(' '));
    doc.querySelectorAll('p,div,li,tr,blockquote,h1,h2,h3,h4').forEach(node => node.append('\n'));
    return (doc.body.textContent || '').replace(/\n{3,}/g,'\n\n').trim();
  }
  function safeCSS(value) {
    const css = String(value).replace(/\/\*[\s\S]*?\*\//g,'');
    const outgoing = text => /@import|(?:url|image-set|expression)\s*\(|(?:behavior|-moz-binding)\s*:/i.test(text);
    if(/\\/.test(css))return '';
    if(!outgoing(css))return css;
    const style=document.createElement('span').style;style.cssText=css;
    for(const property of Array.from(style))if(outgoing(property+':'+style.getPropertyValue(property)))style.removeProperty(property);
    return style.cssText;
  }
  function clean(original) {
    if (!globalThis.DOMPurify) return '<pre style="white-space:pre-wrap">' + escape(original) + '</pre>';
    const safe = DOMPurify.sanitize(original, {WHOLE_DOCUMENT:true, FORBID_TAGS:['script','style','iframe','object','embed','form','input','button','textarea','select','option','base','meta','link','svg','math','audio','video','source','track'], FORBID_ATTR:['srcset','ping','autofocus','formaction']});
    const doc = new DOMParser().parseFromString(safe, 'text/html');
    doc.querySelectorAll('[style]').forEach(node => { const css=safeCSS(node.getAttribute('style'));css?node.setAttribute('style',css):node.removeAttribute('style'); });
    doc.querySelectorAll('img[src]').forEach(node => {
      const source=node.getAttribute('src').trim();
      if (!/^https?:\/\//i.test(source) && !/^data:image\/(?:png|jpeg|gif|webp|avif|bmp);/i.test(source)) node.removeAttribute('src');
    });
    doc.querySelectorAll('a[href],area[href]').forEach(node => { node.setAttribute('target','_blank');node.setAttribute('rel','noopener noreferrer'); });
    return doc.body.innerHTML;
  }
  function fromMessage(message) {
    const date = new Date(message.date), when = Number.isFinite(+date) ? date.toLocaleString() : 'Unknown date';
    const headers = [['From',message.from||''],['Date',when],['To',message.to||'']];
    if(message.cc)headers.push(['Cc',message.cc]);
    headers.push(['Subject',message.subject||'']);
    const plain = text(message), original = html(message);
    return {text:headers.map(([label,value])=>label+': '+value).join('\n')+'\n\n'+plain,
      html:'<div style="font-family:sans-serif;font-size:13px;line-height:1.5;margin:0 0 14px">'+headers.map(([label,value])=>'<div><b>'+label+':</b> '+escape(value)+'</div>').join('')+'</div>'+
        (original ? clean(original) : '<div style="white-space:pre-wrap">'+escape(plain)+'</div>')};
  }
  function preview(quoteHTML, quoteText) {
    const body = quoteHTML ? clean(quoteHTML) : '<div style="white-space:pre-wrap">'+escape(quoteText)+'</div>';
    return '<!doctype html><html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="default-src &#39;none&#39;; img-src http: https: data:; style-src &#39;unsafe-inline&#39;; base-uri &#39;none&#39;; form-action &#39;none&#39;"><style>body{margin:12px;font:14px/1.5 sans-serif;color:#202020;background:#fff;overflow-wrap:anywhere}img{max-width:100%;height:auto}table{max-width:100%}</style></head><body>'+body+'</body></html>';
  }
  return {html,text,fromMessage,preview};
})();
