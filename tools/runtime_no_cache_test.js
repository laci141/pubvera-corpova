// The runtime stage is rebuilt on every CI run, so apk upgrade installs the
// current package versions instead of the ones frozen in the build cache.
//
// Run: node tools/runtime_no_cache_test.js
"use strict";
const fs = require("fs");
const path = require("path");
const read = (...p) => fs.readFileSync(path.join(__dirname, "..", ...p), "utf8").replace(/\r\n/g, "\n");

let failed = 0;
function check(label, ok) {
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label);
}

const froms = read("Dockerfile").split("\n").filter(l => l.startsWith("FROM "));
check("the last stage is named runtime", froms.length > 0 && / AS runtime$/.test(froms[froms.length - 1]));

// One chunk per workflow step; comment lines are dropped, so a commented-out
// setting does not count.
const steps = read(".github", "workflows", "deploy.yml").split(/^ +- (?=name:|uses:)/m)
  .map(s => s.split("\n").filter(l => !l.trim().startsWith("#")).join("\n"));
const builds = steps.filter(s => s.includes("uses: docker/build-push-action@"));
check("image build steps found (" + builds.length + ")", builds.length > 0);
builds.forEach((s, i) => check("build " + (i + 1) + " does not cache the runtime stage", /^ +no-cache-filters: runtime$/m.test(s)));

if (failed) console.log(failed + " check(s) failed");
process.exit(failed ? 1 : 0);
