// Works the engine kept out of the score: notices, replies, retracted copies.
//
// Run: node tools/notice_display_test.js
//
// The CLI lists such works in all_studies with a reason and without a stance.
// Without this change their cards had no reason and said "confidence 0.00", and
// the exports wrote 0 for a value nobody measured. Runs the real functions of
// index.html in a node:vm context (no DOM):
//   a  card: one chip and one sentence for each reason, no confidence chip;
//   b  card: an ordinary study is unchanged, and unknown values add nothing;
//   c  export row: the notice column, an empty confidence, same columns always;
//   d  BibTeX: the note says why the work was left out, one balanced field;
//   e  study-count line: both counts, each only when it is above zero;
//   f  list header: how many works the score uses.
// A piece that cannot be found is a FAIL, never a silent pass.
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const file = process.argv[2] || path.join(__dirname, "..", "index.html");
const html = fs.readFileSync(file, "utf8").replace(/\r\n/g, "\n");

let ran = 0, failed = 0;
function check(label, ok, got) { ran++; if (!ok) failed++; console.log((ok ? "PASS" : "FAIL") + "  " + label + (ok || got === undefined ? "" : "  got " + JSON.stringify(got))); }
function die(msg) { console.error("FAIL: " + msg + " - refusing to pass silently"); process.exit(1); }

function extractFunction(name) {
  const start = html.indexOf("function " + name + "(");
  if (start < 0) die(name + " not found in index.html");
  let depth = 0;
  for (let i = html.indexOf("{", start); i < html.length; i++) {
    if (html[i] === "{") depth++;
    else if (html[i] === "}") { depth--; if (depth === 0) return html.slice(start, i + 1); }
  }
  return die(name + " is not closed");
}
const names = ["cleanTitle", "splitClaimLabel", "isUnscored", "studyRow", "renderStudyCard", "excludedCounts",
  "renderAllStudiesSection", "plural", "bibEsc", "normDoi", "bibKey", "asciiSlug", "hash3", "uniqueKey", "keyWords"];
const srcs = names.map(extractFunction);
// toBibTeX has "@article{" in string literals, so it is cut at its closing return.
const start = html.indexOf("function toBibTeX(");
const ret = start < 0 ? -1 : html.indexOf("return out.join('\\n\\n') + '\\n';", start);
if (ret < 0) die("toBibTeX not found");
srcs.push(html.slice(start, html.indexOf("}", ret) + 1));
const ctx = vm.createContext({ KEY_STOPWORDS: new Set(), lastData: {}, window: { location: { origin: "http://localhost" } } });
vm.runInContext(
  "const esc = s => String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/\"/g,'&quot;');" +
  "const num = n => String(n || 0); const fx = n => Number(n).toFixed(2);" +
  "const findAIStance = () => null; const metaRow = t => '<meta>' + t + '</meta>';" + srcs.join("\n"), ctx);
const call = (fn, ...args) => { ctx.args = args; return vm.runInContext(fn + "(...args)", ctx); };

const study = { title: "A study", authors: ["Ann Lee"], journal: "J", year: 2020, cited_by_count: 3, design: "cohort", stance: "supporting", stance_confidence: 0.9, doi: "10.1/x" };
const left = extra => Object.assign({}, study, { title: "Left out", design: "", stance: "", stance_confidence: 0 }, extra);
const cases = [
  ["editorial-notice", left({ notice: "editorial-notice" }), "📄 Notice, not a study", "This is a notice about another paper", "Notice about another paper"],
  ["reader-reply", left({ notice: "reader-reply" }), "💬 Reply, not a study", "This is a letter or reply about another paper", "Letter or reply about another paper"],
  ["retracted-twin", left({ retraction: "retracted-twin" }), "⚠️ Copy of a retracted paper", "Same title and year as a work marked retracted", "Same title and year as a work marked retracted"]
];
const count = (s, x) => s.split(x).length - 1;

for (const [name, w, chip, sentence, note] of cases) {
  const card = call("renderStudyCard", w, null);
  check("a  " + name + ": one chip, one sentence", count(card, chip) === 1 && count(card, sentence) === 1, card);
  check("a  " + name + ": says it is excluded from the score", /excluded from the score/.test(card));
  check("a  " + name + ": no confidence chip", !/confidence/.test(card), card);
  const row = call("studyRow", w, "analyzed");
  check("c  " + name + ": confidence is empty, not 0", row.stance_confidence === "", row.stance_confidence);
  check("c  " + name + ": reason column filled", row.notice === (w.notice || "") && row.retraction === (w.retraction || ""), row);
  const bib = call("toBibTeX", [Object.assign({}, row, { exclusion_reason: "off-topic" })], new Set());
  const line = (bib.match(/  note    = \{([^\n]*)\}\n/) || [])[1] || "";
  check("d  " + name + ": note names the reason, stays one field, exclusion reason follows",
    line.includes(note) && line.includes("excluded from the Corpova score") && !/[{}]/.test(line) && /Exclusion reason: off-topic$/.test(line), line);
}

const plain = call("renderStudyCard", study, null);
check("b  ordinary study: confidence shown, no reason", /confidence 0\.90/.test(plain) && !/not a study|excluded from the score|notice-note/.test(plain), plain);
check("b  zero confidence of a scored study is still shown", /confidence 0\.00/.test(call("renderStudyCard", Object.assign({}, study, { stance_confidence: 0 }), null)));
const odd = call("renderStudyCard", left({ notice: '<img src=x onerror="a">' }), null);
check("b  unknown notice value: no chip, no markup", !/<img|not a study/.test(odd), odd);
const plainRow = call("studyRow", study, "analyzed");
check("c  ordinary study: confidence kept, notice empty", plainRow.stance_confidence === 0.9 && plainRow.notice === "");
check("c  same columns with and without a notice", Object.keys(plainRow).join() === Object.keys(call("studyRow", cases[0][1], "analyzed")).join());

check("e  both counts", /Retracted \(excluded\):<\/strong> 2/.test(call("excludedCounts", { retracted_excluded: 2, notices_excluded: 3 })) &&
  /Notices and replies \(excluded\):<\/strong> 3/.test(call("excludedCounts", { retracted_excluded: 2, notices_excluded: 3 })));
check("e  nothing excluded: no text", call("excludedCounts", {}) === "" && call("excludedCounts", { notices_excluded: 0 }) === "");
check("e  used by the consensus and the compare card", count(html, "${excludedCounts(result)}") === 1 && count(html, "${excludedCounts(x)}") === 1);

const mixed = call("renderAllStudiesSection", [study, cases[0][1], cases[2][1]], "k", "f.json");
check("f  header: 3 works, the score uses 1, 2 left out", mixed.includes("3 works found · the score uses 1, 2 left out with the reason on the card"), mixed.slice(0, 400));
const clean = call("renderAllStudiesSection", [study], "k", "f.json");
check("f  header unchanged when nothing was left out", clean.includes("1 analyzed study · the full list the score was computed from"), clean.slice(0, 400));

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
