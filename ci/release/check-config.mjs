import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";

const config = JSON.parse(await readFile(new URL("../../.releaserc.json", import.meta.url), "utf8"));

assert.deepEqual(Object.keys(config).sort(), ["branches", "plugins", "tagFormat"], "top-level keys");

assert.deepEqual(config.branches, ["main"], "branches");
assert.equal(config.tagFormat, "v${version}", "tagFormat");

const plugins = new Map(config.plugins.map((plugin) => (Array.isArray(plugin) ? plugin : [plugin, {}])));
assert.deepEqual(
  [...plugins.keys()],
  ["@semantic-release/commit-analyzer", "@semantic-release/release-notes-generator", "@semantic-release/gitlab"],
  "plugins",
);
assert.deepEqual(
  plugins.get("@semantic-release/gitlab"),
  { successCommentCondition: false, failCommentCondition: false },
  "@semantic-release/gitlab options",
);
for (const name of plugins.keys()) {
  await import(name);
}

const logger = { log() {}, warn: console.warn, error: console.error, success() {} };
const cwd = process.cwd();
let sequence = 0;
const commit = (message) => {
  sequence += 1;
  return { hash: sequence.toString(16).padStart(40, "0"), message, committerDate: "2026-01-01T00:00:00Z" };
};

const { analyzeCommits } = await import("@semantic-release/commit-analyzer");
const bumps = [
  ["feat(provider): add a feature", "minor"],
  ["fix(lifecycle): fix a bug", "patch"],
  ["perf: make it faster", "patch"],
  ["feat(config)!: remove an option", "major"],
  ["fix: change a default\n\nBREAKING CHANGE: the default changed", "major"],
  ["docs: explain", null],
  ["ci: tune the pipeline", null],
  ["test: cover a case", null],
  ["chore: tidy up", null],
  ["refactor: move code", null],
];
for (const [message, expected] of bumps) {
  const actual = await analyzeCommits(plugins.get("@semantic-release/commit-analyzer"), {
    cwd,
    logger,
    commits: [commit(message)],
  });
  assert.equal(actual, expected, `release type for "${message.split("\n")[0]}"`);
}

const { generateNotes } = await import("@semantic-release/release-notes-generator");
const notes = await generateNotes(plugins.get("@semantic-release/release-notes-generator"), {
  cwd,
  logger,
  options: { repositoryUrl: "https://gitlab-ci-token:not-a-token@gitlab.com/codeinloop/fleeting-plugin-magalucloud.git" },
  lastRelease: { gitTag: "v0.1.0", version: "0.1.0" },
  nextRelease: { gitTag: "v0.2.0", version: "0.2.0" },
  commits: [commit("feat(provider): add a feature"), commit("fix(lifecycle): fix a bug"), commit("docs: explain")],
});
assert.match(notes, /### Features/, "notes have a Features section");
assert.match(notes, /### Bug Fixes/, "notes have a Bug Fixes section");
assert.doesNotMatch(notes, /explain/, "docs commits stay out of the notes");
assert.match(notes, /https:\/\/gitlab\.com\/codeinloop\/fleeting-plugin-magalucloud\/-\/commit\//, "commit links");
assert.match(notes, /\/-\/compare\/v0\.1\.0\.\.\.v0\.2\.0/, "compare link");
assert.doesNotMatch(notes, /not-a-token|gitlab-ci-token/, "no credentials in the notes");

console.log("semantic-release configuration OK. Sample notes:\n");
console.log(notes);
