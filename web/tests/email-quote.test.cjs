const test=require('node:test'),assert=require('node:assert/strict'),vm=require('node:vm'),fs=require('node:fs'),path=require('node:path');
const source=fs.readFileSync(path.join(__dirname,'../apps/email-quote.js'),'utf8');
function fixture(){const ctx=vm.createContext({Date});vm.runInContext(source,ctx);return ctx.PrismEmailQuote;}
test('plain mail containing HTML-looking source remains literal text',()=>{
 const quote=fixture(),message={body:'Use <table> in your source, not <script>code</script>.',from:'sender@example.test',subject:'Code',date:'2026-11-26T12:00:00Z'};
 assert.equal(quote.html(message),'');assert.equal(quote.text(message),message.body);
 const original=quote.fromMessage(message);assert.match(original.html,/&lt;table&gt;/);assert.doesNotMatch(original.html,/<script>/);assert.ok(original.text.endsWith(message.body));
});
test('explicit HTML alternative preserves the plain body for agent-readable text',()=>{
 const quote=fixture(),message={body:'Résumé in plain text',htmlBody:'<table><tr><td>Résumé</td></tr></table>'};
 assert.equal(quote.html(message),message.htmlBody);assert.equal(quote.text(message),message.body);
 assert.equal(quote.html({body:'<p>HTML-only</p>',bodyIsHTML:true}),'<p>HTML-only</p>');
});
test('quote headers are escaped and original plain text has no injected quote prefixes',()=>{
 const original=fixture().fromMessage({body:'Première ligne\nDeuxième ligne',from:'<img onerror=bad()>',to:'recipient@example.test',cc:'Élodie <elodie@example.test>',bcc:'hidden@example.test',subject:'Résumé <script>bad()</script>',date:'2026-11-26T12:00:00Z'});
 assert.ok(original.text.endsWith('Première ligne\nDeuxième ligne'));assert.doesNotMatch(original.html,/<script>|<img onerror/);assert.match(original.html,/Résumé &lt;script&gt;/);
 assert.match(original.text,/Cc: Élodie <elodie@example.test>/);assert.match(original.html,/<b>Cc:<\/b> Élodie &lt;elodie@example.test&gt;/);assert.doesNotMatch(original.text,/Bcc:|hidden@example/);assert.doesNotMatch(original.html,/Bcc:|hidden@example/);
});
