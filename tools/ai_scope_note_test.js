// The note under a verdict must describe the subset the AI really got:
// pickStudiesForLLM in providers.go sends studies with a readable abstract
// first, so "the top-ranked subset" would be untrue.
const fs = require('fs');
const path = require('path');
const vm = require('vm');
const assert = require('assert');

const html = fs.readFileSync(path.join(__dirname, '..', 'index.html'), 'utf8').replace(/\r\n/g, '\n');
const grab = (from, to) => {
  const a = html.indexOf(from);
  const b = html.indexOf(to, a);
  assert(a > 0 && b > a, 'not found in index.html: ' + from);
  return html.slice(a, b);
};
const src = grab('    const AI_REVIEW_CAP = 25;', '    // `labels`, when given');
const zone = grab('    const SMALL_SET_WARN', '    // Pixel position of a slider value');
const ctx = { num: String, esc: String, filterRan: () => true };
vm.createContext(ctx);
vm.runInContext(src + zone + '\nthis.f = { aiScopeNote, aiScopeCompareNote, limitZoneText };', ctx);
const { aiScopeNote, aiScopeCompareNote, limitZoneText } = ctx.f;

const single = aiScopeNote({}, 'llm', { mode: 'single', reviewed: 25, available: 60 });
const compare = aiScopeCompareNote('Claim A', { reviewed: 12, available: 60 });
assert(/assessed 25 of 60 scored studies/.test(single) && /The other 35 were neither/.test(single), single);
assert(/assessed 12 of 60 scored studies/.test(compare) && /The other 48 were never reviewed/.test(compare), compare);
for (const t of [single, compare, limitZoneText(40).body]) assert(/readable abstract first, repeated titles last/.test(t), t);
for (const t of [single, compare, limitZoneText(40).body, limitZoneText(80).body]) {
  assert(!/top-ranked|ranked below|strongest slice|only the top/i.test(t), t);
}
assert.strictEqual(aiScopeNote({}, 'llm', { mode: 'single', reviewed: 20, available: 20 }), '');
console.log('PASS ai_scope_note');
