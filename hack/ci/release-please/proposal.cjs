'use strict';

const app = 'openbao-operator-release-pr[bot]';
const manifest = '.release-please-manifest.json';
const chart = 'charts/openbao-operator/Chart.yaml';
const changelog = 'CHANGELOG.md';
const files = [manifest, chart, changelog];

// Exclusive end of the announced support for the 0.7.x API migrator.
const migrationEnd = '2027-05-01T00:00:00Z';

function route(version, published, migrationOnly, now = Date.now(), cutoff = migrationEnd) {
  const match = /^0\.(7|8)\.(0|[1-9]\d{0,7})(?:-rc\.([1-9]\d{0,7}))?$/.exec(version);
  if (!match) throw Error('Unsupported release version');
  const [, minor, patch] = match;
  if (published.some(tag => /^(?:[1-9]\d*\.|0\.(?:9|[1-9]\d+)\.)/.test(tag))) {
    throw Error('Review maintenance policy for the new minor line');
  }
  const shipped = published.includes('0.8.0');
  if (patch === '0') {
    if (minor !== '8' || shipped || migrationOnly) throw Error('Unsupported minor');
    return 'main';
  }
  const exception = shipped && minor === '7';
  if (exception !== migrationOnly || (exception && !(now < Date.parse(cutoff)))) {
    throw Error('Migration exception unavailable');
  }
  if (minor === '8' && !shipped) throw Error('Maintenance line not published');
  return 'release-0.' + minor;
}

function identity(version, base) {
  return {version, base, head: 'release-please--branches--' + base,
    title: 'chore(' + base + '): release ' + version};
}

function verifyPR(pr, plan) {
  if (pr.user.login !== app || pr.head.repo?.full_name !== plan.repository ||
      pr.head.ref !== plan.head || pr.base.ref !== plan.base || pr.title !== plan.title) {
    throw Error('Unexpected release PR identity');
  }
}

async function inspect(api, input) {
  const {version, operation, expectedHead, migrationOnly, repository} = input;
  if (typeof version !== 'string' || version !== version.trim()) throw Error('Invalid version');
  if (!['preview', 'create', 'refresh'].includes(operation) ||
      (operation === 'refresh' ? !/^[a-f0-9]{40}$/.test(expectedHead) : expectedHead)) {
    throw Error('Invalid operation or expected head');
  }
  const releases = await api.list('releases');
  const published = releases.filter(r => !r.draft && !r.prerelease).map(r => r.tag_name);
  const base = route(version, published, migrationOnly);
  const plan = {...identity(version, base), repository};
  plan.published = releases.filter(r => !r.draft).map(r => r.tag_name).sort();
  if (releases.some(r => r.tag_name === version) || await api.optional('git/ref/tags/' + version)) {
    throw Error('Version already exists');
  }
  const source = await api.get('git/ref/heads/' + base);
  plan.sha = source.object.sha;
  if (operation === 'preview') return plan;
  if (input.dispatchSha && (await api.get('git/ref/heads/main')).object.sha !== input.dispatchSha) {
    throw Error('Dispatch is behind main');
  }
  // Older maintenance branches can still open proposals on every push.
  for (const name of ['release-please', 'prepare-release-as-pr']) {
    if (await api.optional('contents/.github/workflows/' + name + '.yml?ref=' + plan.sha)) {
      throw Error('Retire legacy release workflows on ' + base + ' first');
    }
  }
  const open = (await api.list('pulls')).filter(pr =>
    /^(release-please--branches--|automation\/release-as-|release-as-)/.test(pr.head.ref) ||
    /^chore\([^)]+\): release \d/.test(pr.title));
  const ref = await api.optional('git/ref/heads/' + plan.head);
  if (operation === 'create') {
    if (open.length || ref) throw Error('Existing proposal or release branch');
    return plan;
  }
  if (open.length !== 1) throw Error('Refresh requires exactly one open proposal');
  const pr = open[0];
  verifyPR(pr, plan);
  if (ref?.object.sha !== expectedHead || pr.head.sha !== expectedHead ||
      pr.labels.some(label => ['release:ready', 'release:candidate'].includes(label.name))) {
    throw Error('Stale or qualifying release PR');
  }
  const changed = await api.list('pulls/' + pr.number + '/files');
  if (!changed.length || changed.some(f => !files.includes(f.filename) || f.previous_filename)) {
    throw Error('Preserve hand-written content before refreshing');
  }
  return {...plan, number: pr.number, previous: expectedHead};
}

// Only create a new ref or fast-forward the reviewed head. Never write tags or base refs.
async function submit(api, input, plan, changes, candidate) {
  const {sha, title, head, base, previous, number} = plan;
  const body = candidate.body.toString();
  if (!body || body.length > 65536) throw Error('Invalid release PR body length');
  const tree = files.map(path => ({path, mode: '100644', type: 'blob', content: changes.get(path).content}));
  async function recheck() {
    if (JSON.stringify(await inspect(api, input)) !== JSON.stringify(plan)) {
      throw Error('Proposal changed during preparation');
    }
  }
  let pr;
  let expected;
  if (previous) {
    expected = await api.refresh(plan, tree, recheck);
    // A previous attempt may have pushed successfully but failed here.
    pr = await api.patch('pulls/' + number, {body});
  } else {
    const source = await api.get('git/commits/' + sha);
    const next = await api.post('git/trees', {base_tree: source.tree.sha, tree});
    const commit = await api.post('git/commits', {message: title, tree: next.sha, parents: [sha]});
    await recheck();
    expected = commit.sha;
    await api.post('git/refs', {ref: 'refs/heads/' + head, sha: expected});
    pr = await api.post('pulls', {title, head, base, body, draft: true});
  }
  verifyPR(pr, plan);
  if (pr.head.sha !== expected || (number && pr.number !== number)) throw Error('PR head changed');
  await api.post('issues/' + pr.number + '/labels', {labels: candidate.labels});
  return pr.number;
}

module.exports = {route, inspect, submit, manifest, chart, changelog, files};
