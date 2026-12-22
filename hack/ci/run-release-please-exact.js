#!/usr/bin/env node
'use strict';

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const {execFileSync} = require('node:child_process');
const {inspect, submit, manifest, chart, changelog, files} = require('./release-please/proposal.cjs');
const PINNED_RELEASE_PLEASE_VERSION = '17.12.1';
const root = './release-please/node_modules/release-please';
if (require(root + '/package.json').version !== PINNED_RELEASE_PLEASE_VERSION) {
  throw Error('Unexpected release-please version');
}
const {GitHub, Manifest} = require(root);
const {Version} = require(root + '/build/src/version');

const {refresh} = require('./release-please/refresh.cjs');

function transport(github, token) {
  const {owner, repo} = github.repository;
  async function request(method, endpoint, data) {
    const response = await github.octokit.request(method + ' /repos/{owner}/{repo}/' + endpoint,
      {owner, repo, ...data});
    return response.data;
  }
  return {
    refresh: (plan, files, recheck) =>
      refresh('https://github.com/' + owner + '/' + repo + '.git', token, plan, files, recheck),
    get: endpoint => request('GET', endpoint),
    post: (endpoint, data) => request('POST', endpoint, data),
    patch: (endpoint, data) => request('PATCH', endpoint, data),
    async optional(endpoint) {
      try {
        return await request('GET', endpoint);
      } catch (error) {
        if (error.status !== 404) throw error;
        return null;
      }
    },
    async list(endpoint) {
      const results = [];
      for (let page = 1; ; page++) {
        const batch = await request('GET', endpoint, {per_page: 100, page});
        results.push(...batch);
        if (batch.length < 100) return results;
      }
    },
  };
}

function syncChart(changes, version, owner) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'prepare-release-'));
  try {
    const file = path.join(dir, 'Chart.yaml');
    fs.writeFileSync(file, changes.get(chart).content);
    fs.writeFileSync(path.join(dir, changelog), changes.get(changelog).content);
    execFileSync('bash', [path.join(__dirname, 'prepare-release-chart.sh')], {
      cwd: dir, env: {PATH: process.env.PATH, OWNER: owner, CHART_DIR: '.', CHART_VERSION: version},
    });
    const updated = fs.readFileSync(file, 'utf8');
    for (const key of ['version', 'appVersion']) {
      const line = updated.split('\n').find(line => line.startsWith(key + ':'));
      if (line?.split(':')[1].trim().replace(/["']/g, '') !== version) throw Error('Wrong chart ' + key);
    }
    changes.get(chart).content = updated;
  } finally {
    fs.rmSync(dir, {recursive: true, force: true});
  }
}

// Release Please otherwise warns and continues when the search depth is
// exhausted. Refuse a partial changelog instead.
function trackHistory(github) {
  const reader = Object.create(github);
  const seen = new Set();
  reader.mergeCommitIterator = async function* (branch, options) {
    for await (const commit of github.mergeCommitIterator(branch, options)) {
      seen.add(commit.sha);
      yield commit;
    }
  };
  return {reader, seen};
}

function previousStable(history, {major, minor, patch}) {
  const headings = history.matchAll(/^## \[?(\d+\.\d+\.\d+)(?:\]| |$)/gm);
  const tags = Array.from(headings, match => match[1]);
  if (patch === 0) {
    // Main archives patch notes from maintenance branches. Their tags are outside its history.
    const previousMinor = `${major}.${minor - 1}.0`;
    return tags.find(tag => tag === previousMinor);
  }
  return tags.find(tag => tag.startsWith(`${major}.${minor}.`));
}

async function generate(github, plan) {
  const {base, head, version, title} = plan;
  const {reader, seen} = trackHistory(github);
  const release = await Manifest.fromManifest(reader, base, 'release-please-config.json',
    manifest, {}, undefined, version);
  const current = release.releasedVersions['.'];
  if (!plan.published.includes(current.toString())) throw Error('Source manifest is not published');
  const target = Version.parse(version);
  if (target.compare(current) <= 0 ||
      (base !== 'main' && !current.toString().startsWith(version.slice(0, 4)))) {
    throw Error('Version must advance the source manifest on its own line');
  }

  // Rebuild stable notes from the previous stable on this branch. This gives
  // Release Please the full commit range even when HEAD is the last RC.
  let previous;
  const promotion = current.toString().startsWith(version + '-rc.');
  if (version === '0.8.0' && !promotion) throw Error('Publish an RC before stable');
  if (promotion) {
    const file = await github.getFileContentsOnBranch(changelog, base);
    const history = Buffer.from(file.content, 'base64').toString('utf8');
    previous = previousStable(history, target);
    if (!previous || !plan.published.includes(previous) || Version.parse(previous).compare(current) >= 0) {
      throw Error('Missing previous stable section');
    }
    release.releasedVersions['.'] = Version.parse(previous);
  }
  const strategy = (await release.getStrategiesByPath())['.'];
  const build = strategy.buildReleasePullRequest.bind(strategy);
  strategy.buildReleasePullRequest = (commits, latest, ...args) => {
    if (!latest?.sha || !seen.has(latest.sha)) throw Error('Incomplete release history');
    return build(commits, latest, ...args);
  };
  const candidates = await release.buildPullRequests();
  const candidate = candidates[0];
  if (candidates.length !== 1 || candidate.title.toString() !== title ||
      candidate.headRefName !== head || candidate.version.toString() !== version) {
    throw Error('Expected one exact release proposal with the canonical title and branch');
  }
  const changes = await github.buildChangeSet(candidate.updates.filter(update => update.path !== 'version.txt'), base);
  if (changes.size !== files.length || files.some(file => !changes.has(file)) ||
      JSON.parse(changes.get(manifest).content)['.'] !== version) {
    throw Error('Unexpected release files or manifest version');
  }
  const notes = changes.get(changelog).content;
  if (previous && (!notes.includes('/compare/' + previous + '...' + version + ')') ||
      !notes.includes('## [' + current.toString() + ']'))) {
    throw Error('Incomplete stable changelog rollup');
  }
  syncChart(changes, version, github.repository.owner);
  return {candidate, changes};
}

async function prepare(github, api, input) {
  const plan = await inspect(api, input);
  const {candidate, changes} = await generate(github, plan);
  if ((await api.get('git/ref/heads/' + plan.base)).object.sha !== plan.sha) throw Error('Base moved');
  if (input.operation === 'preview') {
    return {preview: changes.get(changelog).content, plan};
  }
  return {number: await submit(api, input, plan, changes, candidate)};
}

async function main(env) {
  if (env.GITHUB_EVENT_NAME !== 'workflow_dispatch' || env.GITHUB_REF !== 'refs/heads/main' ||
      !env.RELEASE_TOKEN) throw Error('Dispatch from main with the appropriate token');
  const [owner, repo] = env.GITHUB_REPOSITORY.split('/');
  const github = await GitHub.create({owner, repo, defaultBranch: 'main', token: env.RELEASE_TOKEN});
  const result = await prepare(github, transport(github, env.RELEASE_TOKEN), {
    repository: env.GITHUB_REPOSITORY, dispatchSha: env.GITHUB_SHA,
    version: env.RELEASE_AS, operation: env.OPERATION,
    migrationOnly: env.MIGRATION_ONLY === 'true', expectedHead: env.EXPECTED_HEAD,
  });
  if (result.preview) {
    fs.appendFileSync(env.GITHUB_STEP_SUMMARY,
      result.plan.base + ' at ' + result.plan.sha + '\n\n' + result.preview.split(/\n(?=## )/).slice(0, 2).join('\n'));
  } else {
    console.log('Prepared release PR #' + result.number);
  }
}

module.exports = {prepare, transport};
if (require.main === module) main(process.env).catch(error => {
  console.error(error.message);
  process.exitCode = 1;
});
