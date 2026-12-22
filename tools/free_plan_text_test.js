// 403 card texts: Pubvera is free, so no refusal may mention an upgrade, a
// plan, a trial or a paid tier.
//
// Run: node tools/free_plan_text_test.js
//
// Runs the real apiErrorCard, resetsAtText and esc from index.html inside a
// node:vm context (no DOM). A function that cannot be found is a FAIL.
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const html = fs.readFileSync(path.join(__dirname, "..", "index.html"), "utf8").replace(/\r\n/g, "\n");

let ran = 0, failed = 0;
function check(label, ok, extra) { ran++; if (!ok) failed++; console.log((ok ? "PASS" : "FAIL") + "  " + label + (ok || extra === undefined ? "" : "  " + JSON.stringify(extra))); }

function extractFunction(name) {
  const start = html.indexOf("function " + name + "(");
  if (start < 0) return null;
  const open = html.indexOf("{", start);
  let depth = 0;
  for (let i = open; i < html.length; i++) {
    if (html[i] === "{") depth++;
    else if (html[i] === "}") { depth--; if (depth === 0) return html.slice(start, i + 1); }
  }
  return null;
}

const names = ["esc", "resetsAtText", "apiErrorCard"];
const srcs = names.map(extractFunction);
names.forEach((n, i) => check("0 " + n + " defined in index.html", !!srcs[i]));
if (srcs.some(s => !s)) { console.log("\n" + (ran - failed) + "/" + ran + " passed"); process.exit(1); }

const ctx = { window: {} };
vm.createContext(ctx);
vm.runInContext(srcs.join("\n") + "\n" + names.map(n => "this." + n + " = " + n + ";").join("\n"), ctx);
const card = data => ctx.apiErrorCard(403, data);

const RESET = "2026-12-23T00:00:00Z";
const FALLBACK = "This request is not allowed for your account.";
const BANNED = /upgrad|\bplans?\b|trial|paid/i;

const cases = {
  "daily_limit": { reason: "daily_limit", resets_at: RESET, message: "10 of 10 used" },
  "daily_limit, no reset time": { reason: "daily_limit" },
  "app_locked": { reason: "app_locked" },
  "app_locked with message": { reason: "app_locked", message: "Corpova is not enabled." },
  "lifetime_exhausted": { reason: "lifetime_exhausted" },
  "budget_exhausted": { reason: "budget_exhausted", resets_at: RESET },
  "model_locked": { error: "model_locked" },
  "empty object": {},
  "body not JSON": null,
};
for (const [name, data] of Object.entries(cases)) {
  const out = card(data);
  check("a  " + name + ": no upgrade/plan/trial/paid", !BANNED.test(out), out);
  check("a  " + name + ": no claim about personal keys", !/own (api )?key/i.test(out), out);
}

const daily = card(cases["daily_limit"]);
check("b  daily_limit heading", daily.includes("<h3>Daily limit reached</h3>"), daily);
check("b  daily_limit body", daily.includes("You have used today's free analyses.") || daily.includes("You have used today&#39;s free analyses."), daily);
check("b  daily_limit names the reset time", daily.includes("Your quota resets on " + ctx.esc(ctx.resetsAtText(RESET)) + "."), daily);
check("b  no reset sentence without resets_at", !card(cases["daily_limit, no reset time"]).includes("resets on"));

for (const n of ["app_locked", "lifetime_exhausted", "model_locked", "empty object", "body not JSON"]) {
  const out = card(cases[n]);
  check("c  " + n + ": Not available + fallback text", out.includes("<h3>Not available</h3>") && out.includes(FALLBACK), out);
}
const withMsg = card(cases["app_locked with message"]);
check("c  server message is shown", withMsg.includes("<h3>Not available</h3>") && withMsg.includes("Corpova is not enabled.") && !withMsg.includes(FALLBACK), withMsg);

const EVIL = '<img src=x onerror="alert(1)">';
const evilMsg = card({ reason: "app_locked", message: EVIL });
check("d  HTML in message is escaped", !evilMsg.includes("<img") && evilMsg.includes("&lt;img"), evilMsg);
const evilReset = card({ reason: "daily_limit", resets_at: EVIL });
check("d  HTML in resets_at is escaped", !evilReset.includes("<img") && evilReset.includes("&lt;img"), evilReset);

check("e  serverKeyNote and server_key are gone", !/serverKeyNote|server_key/.test(html));
check("e  model_locked branch is gone", !html.includes("model_locked"));

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
