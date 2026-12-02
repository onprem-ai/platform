// Passes the Actions cache service's address and the job's runtime token to the
// later steps of this job (action.yml says why). The token is masked first, so no
// later step's log can show it. A missing variable fails the step with its name:
// a build that silently runs without its cache would be the 18-minute build again
// with no word about the cause.
const fs = require("fs");

const required = ["ACTIONS_RUNTIME_TOKEN", "ACTIONS_RESULTS_URL"];
const optional = ["ACTIONS_CACHE_URL", "ACTIONS_CACHE_SERVICE_V2"];

const missing = required.filter((name) => !process.env[name]);
if (missing.length > 0) {
  console.log(`::error::the runner gave this action no ${missing.join(", ")}; the layer cache cannot be reached.`);
  process.exit(1);
}
console.log(`::add-mask::${process.env.ACTIONS_RUNTIME_TOKEN}`);
const lines = [...required, ...optional]
  .filter((name) => process.env[name])
  .map((name) => `${name}=${process.env[name]}\n`);
fs.appendFileSync(process.env.GITHUB_ENV, lines.join(""));
console.log(`Exposed ${lines.length} Actions runtime variable(s) to the later steps.`);
