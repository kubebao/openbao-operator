'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const {GitHub} = require('release-please');
const {prepare, transport} = require('../run-release-please-exact.js');
const {route, inspect, manifest, chart, changelog, files} = require('./proposal.cjs');

const repository = 'kubebao/openbao-operator';
const bot = 'openbao-operator-release-pr[bot]';
const sha = 'a'.repeat(40);
const old = 'b'.repeat(40);
const rc = '0.8.0-rc.1';
const chartText = fs.readFileSync(__dirname + '/../../../' + chart, 'utf8');

function fixture(version = rc, operation = 'create') {
  const input = {version, repository, operation, expectedHead: '', migrationOnly: false};
  const base = version.startsWith('0.7.') ? 'release-0.7' : 'main';
  const head = 'release-please--branches--' + base;
  const previous = version === '0.8.0' ? rc : base === 'main' ? '0.7.0' : '0.7.1';
  const history = previous === rc ? '## [0.8.0-rc.1](https://example.test/rc)\n\n### Features\n\n* first feature\n\n' : '';
  const content = {
    [manifest]: JSON.stringify({'.': previous}),
    [chart]: chartText,
    [changelog]: '# Changelog\n\n' + history + '## [0.7.0](https://example.test/stable)\n\n* old\n',
  };
  const writes = [];
  const pulls = [];
  const releases = [{tag_name: '0.7.0'}, {tag_name: '0.7.1'}];
  if (previous === rc) releases.push({tag_name: rc, prerelease: true});
  const refs = {['git/ref/heads/' + base]: {object: {sha}}};
  const github = {
    repository: {owner: 'kubebao', repo: 'openbao-operator'},
    async getFileJson(file, branch) {
      assert.equal(branch, base);
      return file === manifest ? JSON.parse(content[file]) : require('../../../release-please-config.json');
    },
    async getFileContentsOnBranch(file, branch) {
      assert.equal(branch, base);
      assert.ok(content[file], file);
      return {content: Buffer.from(content[file]).toString('base64')};
    },
    async *releaseIterator() {
      if (previous === rc) yield {tagName: rc, sha};
      yield {tagName: base === 'main' ? '0.7.0' : previous, sha: old};
    },
    async *mergeCommitIterator(branch) {
      assert.equal(branch, base);
      if (previous === rc) yield {sha, message: 'chore(main): release ' + rc, files};
      yield {sha: 'd'.repeat(40), message: 'feat: first feature', files: ['main.go']};
      yield {sha: old, message: 'chore: release', files};
    },
    buildChangeSet: GitHub.prototype.buildChangeSet,
  };
  const api = {
    list: async endpoint => endpoint === 'releases' ? releases :
      endpoint === 'pulls' ? pulls : files.map(filename => ({filename})),
    optional: async endpoint => refs[endpoint],
    get: async endpoint => endpoint.startsWith('git/commits/') ? {tree: {sha: old}} : refs[endpoint],
    async post(endpoint, data) {
      writes.push({endpoint, data});
      if (endpoint === 'git/trees') return {sha: 'tree'};
      if (endpoint === 'git/commits') return {sha: 'c'.repeat(40)};
      if (endpoint === 'git/refs') {
        assert.equal(data.ref, 'refs/heads/' + head);
        refs['git/ref/heads/' + head] = {object: {sha: data.sha}};
      } else if (endpoint === 'pulls') {
        assert.equal(data.base, base);
        assert.equal(data.head, head);
        const pr = {number: 42, user: {login: bot}, labels: [], title: data.title, base: {ref: base},
          head: {ref: head, sha: refs['git/ref/heads/' + head].object.sha, repo: {full_name: repository}}};
        pulls.push(pr);
        return pr;
      } else assert.equal(endpoint, 'issues/42/labels');
    },
    async refresh(plan, tree, recheck) {
      await recheck();
      const next = 'f'.repeat(40);
      if (plan.previous !== next) {
        writes.push({endpoint: 'refresh', plan, tree});
        pulls[0].head.sha = next;
        refs['git/ref/heads/' + head].object.sha = next;
      }
      return next;
    },
    async patch(endpoint, data) {
      assert.equal(endpoint, 'pulls/42');
      writes.push({endpoint, data});
      pulls[0].body = data.body;
      return pulls[0];
    },
  };
  return {input, refs, pulls, releases, writes, api, github, head, content,
    run: () => prepare(github, api, input)};
}

for (const version of ['0.7.2', rc, '0.8.0']) {
  test('one synchronized proposal for ' + version, async () => {
    const f = fixture(version);
    assert.equal((await f.run()).number, 42);
    assert.equal(f.pulls.length, 1);
    assert.deepEqual(f.writes.at(-1).data.labels, ['autorelease: pending']);
    assert.equal(f.writes.find(w => w.endpoint === 'pulls').data.draft, true);
    const tree = f.writes[0].data.tree;
    const file = name => tree.find(entry => entry.path === name).content;
    assert.equal(JSON.parse(file(manifest))['.'], version);
    assert.ok(file(chart).includes('ghcr.io/kubebao/openbao-operator:' + version));
    assert.ok(file(changelog).includes('first feature'));
    if (version === '0.8.0') {
      assert.match(file(changelog), /compare\/0\.7\.0\.\.\.0\.8\.0\)[\s\S]*first feature[\s\S]*## \[0\.8\.0-rc\.1\]/);
    }
    await assert.rejects(f.run(), /Existing proposal/);
  });
}

test('preview does not write', async () => {
  const f = fixture(rc, 'preview');
  assert.match((await f.run()).preview, /first feature/);
  assert.deepEqual(f.writes, []);
});

test('main promotion keeps archived patches but compares from the previous minor', async () => {
  const f = fixture('0.8.0', 'preview');
  const patch = '## [0.7.1](https://example.test/patch)\n\n* maintenance fix\n\n';
  f.content[changelog] = f.content[changelog].replace('## [0.7.0]', patch + '## [0.7.0]');
  // The releases API includes the patch, but main's commit history does not.
  f.github.releaseIterator = async function* () {
    yield {tagName: rc, sha};
    yield {tagName: '0.7.1', sha: 'c'.repeat(40)};
    yield {tagName: '0.7.0', sha: old};
  };
  const {preview} = await f.run();
  assert.match(preview, /compare\/0\.7\.0\.\.\.0\.8\.0\)[\s\S]*first feature/);
  assert.ok(preview.endsWith(f.content[changelog].slice(f.content[changelog].indexOf('## ['))));
  assert.deepEqual(f.writes, []);
});

test('main promotion rejects a missing minor baseline instead of falling back to older history', async () => {
  const f = fixture('0.8.0');
  f.content[changelog] = f.content[changelog].replace('## [0.7.0]', '## [0.6.0]');
  f.releases.push({tag_name: '0.6.0'});
  f.github.releaseIterator = async function* () {
    yield {tagName: rc, sha};
    yield {tagName: '0.6.0', sha: old};
  };
  await assert.rejects(f.run(), /Missing previous stable section/);
  assert.deepEqual(f.writes, []);
});

test('maintenance promotion compares from the previous patch', async () => {
  const f = fixture('0.7.2', 'preview');
  const candidate = '0.7.2-rc.1';
  f.releases.push({tag_name: candidate, prerelease: true});
  f.content[manifest] = JSON.stringify({'.': candidate});
  f.content[changelog] = '# Changelog\n\n## [0.7.2-rc.1]\n\n## [0.7.1]\n\n## [0.7.0]\n';
  const {preview} = await f.run();
  assert.match(preview, /compare\/0\.7\.1\.\.\.0\.7\.2\)[\s\S]*first feature[\s\S]*## \[0\.7\.2-rc\.1\]/);
  assert.deepEqual(f.writes, []);
});

test('migration exception is time bounded and inactive until stable publication', () => {
  const now = Date.UTC(2030, 0, 1);
  const shipped = ['0.8.0'];
  assert.equal(route('0.7.2', [rc], false), 'release-0.7');
  assert.equal(route('0.8.1', shipped, false), 'release-0.8');
  assert.equal(route('0.7.2', shipped, true, now, '2030-01-02T00:00:00Z'), 'release-0.7');
  for (const end of [undefined, 'invalid', '2030-01-01T00:00:00Z', '2029-12-31T23:59:59Z']) {
    assert.throws(() => route('0.7.2', shipped, true, now, end), /exception/);
  }
  assert.throws(() => route('0.7.2', shipped, false), /exception/);
  assert.throws(() => route('0.8.1', [], false), /not published/);
  for (const invalid of ['0.6.4', '0.7.0', '0.9.0', '0.8.0-rc.01', '0.8.0-beta.1', 'v0.8.0']) {
    assert.throws(() => route(invalid, [], false));
  }
});

test('reject tags, drafts, open proposals, stale branches and legacy writers', async () => {
  for (const setup of [
    f => { f.refs['git/ref/tags/' + rc] = {}; },
    f => f.releases.push({tag_name: rc, draft: true}),
    f => f.pulls.push({head: {ref: 'automation/release-as-main-' + rc}}),
    f => f.pulls.push({head: {ref: 'release-please--branches--release-0.7'}}),
    f => { f.refs['git/ref/heads/' + f.head] = {}; },
    f => { f.refs['contents/.github/workflows/release-please.yml?ref=' + sha] = {}; },
    f => { f.input.operation = 'refresh'; },
  ]) {
    const f = fixture();
    setup(f);
    await assert.rejects(inspect(f.api, f.input), /exists|Existing|legacy|expected head/);
    assert.deepEqual(f.writes, []);
  }
});

test('refresh checks version, branch, actor, PR head, labels and competing proposals', async () => {
  const f = fixture();
  await f.run();
  const pr = f.pulls[0];
  f.input.operation = 'refresh';
  f.input.expectedHead = pr.head.sha;
  for (const [object, key, wrong] of [
    [pr.user, 'login', 'someone-else'], [pr.base, 'ref', 'release-0.7'],
    [pr.head.repo, 'full_name', 'fork/operator'], [pr, 'title', 'chore(main): release 0.8.0'],
    [f.input, 'expectedHead', old], [pr, 'labels', [{name: 'release:candidate'}]],
    [pr, 'labels', [{name: 'release:ready'}]],
  ]) {
    const value = object[key];
    object[key] = wrong;
    await assert.rejects(inspect(f.api, f.input), /identity|Stale/);
    object[key] = value;
  }
  f.pulls.push(pr);
  await assert.rejects(inspect(f.api, f.input), /exactly one/);
  f.pulls.pop();
  f.refs['git/ref/heads/main'].object.sha = 'e'.repeat(40);
  assert.equal((await f.run()).number, 42);
  assert.equal(f.writes.filter(w => w.endpoint === 'pulls').length, 1);
  const {plan} = f.writes.find(w => w.endpoint === 'refresh');
  assert.equal(plan.previous, f.input.expectedHead);
  assert.equal(plan.sha, 'e'.repeat(40));
});

test('a concurrent proposal blocks branch creation even after generating the tree', async () => {
  const f = fixture();
  const post = f.api.post;
  f.api.post = async (endpoint, data) => {
    if (endpoint === 'git/commits') f.pulls.push({head: {ref: f.head}});
    return post(endpoint, data);
  };
  await assert.rejects(f.run(), /Existing proposal/);
  assert.deepEqual(f.writes.map(w => w.endpoint), ['git/trees', 'git/commits']);
});

test('only missing refs are treated as absent', async () => {
  const f = fixture();
  f.github.octokit = {request: async () => { throw Object.assign(Error('forbidden'), {status: 403}); }};
  await assert.rejects(transport(f.github).optional('git/ref/tags/' + rc), /forbidden/);
});

test('normal pushes cannot dispatch preparation or tag a proposal branch', () => {
  const workflow = name => fs.readFileSync(__dirname + '/../../../.github/workflows/' + name + '.yml', 'utf8');
  const prepare = workflow('prepare-release');
  assert.match(prepare, /on:\n  workflow_dispatch:/);
  assert.doesNotMatch(prepare, /^  (push|pull_request|workflow_run):/m);
  assert.match(prepare, /github.ref == 'refs\/heads\/main'/);
  assert.match(prepare, /group: prepare-release\n  cancel-in-progress: false/);
  assert.match(prepare, /if: inputs.operation == 'create' \|\| inputs.operation == 'refresh'/);
  assert.match(prepare, /inputs.operation == 'preview' && github.token/);
  assert.match(workflow('release-tag'), /!release-please--branches--\*/);
});

test('reject unpublished RC, truncated history and stale dispatch before writing', async () => {
  const draft = fixture('0.8.0');
  draft.releases.at(-1).draft = true;
  await assert.rejects(draft.run(), /not published/);
  const incomplete = fixture('0.8.0');
  incomplete.github.mergeCommitIterator = async function* () {
    yield {sha, message: 'feat: incomplete history', files};
  };
  await assert.rejects(incomplete.run(), /Incomplete release history/);
  const stale = fixture();
  stale.input.dispatchSha = old;
  await assert.rejects(stale.run(), /behind main/);
  for (const f of [draft, incomplete, stale]) assert.deepEqual(f.writes, []);
});

test('reject a non-App author before labeling the proposal', async () => {
  const f = fixture();
  const post = f.api.post;
  f.api.post = async (endpoint, data) => {
    const response = await post(endpoint, data);
    if (endpoint === 'pulls') response.user.login = 'github-actions[bot]';
    return response;
  };
  await assert.rejects(f.run(), /identity/);
  assert.equal(f.writes.at(-1).endpoint, 'pulls');
});

test('refuse refresh of hand-written files', async () => {
  const f = fixture();
  await f.run();
  f.input.operation = 'refresh';
  f.input.expectedHead = f.pulls[0].head.sha;
  const list = f.api.list;
  f.api.list = endpoint => endpoint.endsWith('/files') ?
    [{filename: 'release-notes/' + rc + '.md'}] : list(endpoint);
  await assert.rejects(f.run(), /hand-written/);
  assert.ok(!f.writes.some(w => w.endpoint === 'refresh'));
});

test('retry repairs missing PR metadata after the ref was updated', async () => {
  const f = fixture();
  await f.run();
  const pr = f.pulls[0];
  f.input.operation = 'refresh';
  f.input.expectedHead = pr.head.sha;
  const patch = f.api.patch;
  f.api.patch = async () => { throw Error('interrupted'); };
  await assert.rejects(f.run(), /interrupted/);
  assert.notEqual(pr.head.sha, f.input.expectedHead);
  f.input.expectedHead = pr.head.sha;
  f.api.patch = patch;
  assert.equal((await f.run()).number, 42);
  assert.equal(f.writes.filter(w => w.endpoint === 'refresh').length, 1);
  assert.match(pr.body, /first feature/);
  assert.equal(f.writes.at(-1).endpoint, 'issues/42/labels');
});

test('an open proposal on a later page blocks creation', async () => {
  const f = fixture();
  f.github.octokit = {request: async (route, args) => {
    assert.equal(route, 'GET /repos/{owner}/{repo}/pulls');
    assert.equal(args.owner, 'kubebao');
    assert.equal(args.repo, 'openbao-operator');
    return {data: args.page === 1 ? Array(100).fill({head: {ref: 'ordinary'}}) : [{head: {ref: f.head}}]};
  }};
  const list = f.api.list;
  f.api.list = endpoint => endpoint === 'pulls' ? transport(f.github).list(endpoint) : list(endpoint);
  await assert.rejects(f.run(), /Existing proposal/);
  assert.deepEqual(f.writes, []);
});

test('Git lease rejects a rewind and refresh retains the late fix with only metadata changes', async t => {
  const {refresh} = require('./refresh.cjs');
  const {execFileSync} = require('node:child_process');
  const dir = fs.mkdtempSync(require('node:path').join(require('node:os').tmpdir(), 'proposal-test-'));
  t.after(() => fs.rmSync(dir, {recursive: true, force: true}));
  const git = (args, input) => execFileSync('git', [
    '-c', 'user.name=fixture', '-c', 'user.email=test@example.test', ...args,
  ], {cwd: dir, input, encoding: 'utf8', env: {PATH: process.env.PATH, HOME: dir, GIT_CONFIG_NOSYSTEM: '1'}}).trim();
  git(['init', '--bare', '--quiet']);
  function commit(file, content, parent) {
    const blob = git(['hash-object', '-w', '--stdin'], content);
    git(['update-index', '--add', '--cacheinfo', '100644', blob, file]);
    return git(['commit-tree', git(['write-tree']), '-m', file, ...(parent ? ['-p', parent] : [])]);
  }
  const start = commit('source.go', 'initial');
  const previous = commit(manifest, 'old metadata', start);
  git(['read-tree', start]);
  const late = commit('source.go', 'late fix', start);
  const head = 'release-please--branches--main';
  const ref = 'refs/heads/' + head;
  const plan = {head, base: 'main', previous, sha: late, title: 'fixture'};
  const tree = files.map(path => ({path, mode: '100644', content: 'updated ' + path}));
  git(['update-ref', 'refs/heads/main', late]);
  git(['update-ref', ref, previous]);
  await assert.rejects(refresh(dir, '', plan, tree, () => git(['update-ref', ref, start])), /stale info/);
  assert.equal(git(['rev-parse', ref]), start);
  git(['update-ref', ref, previous]);
  const next = await refresh(dir, '', plan, tree, () => {});
  assert.equal(git(['rev-parse', ref]), next);
  assert.equal(git(['show', next + ':source.go']), 'late fix');
  assert.equal(git(['show', '-s', '--format=%P', next]), previous + ' ' + late);
  assert.deepEqual(git(['diff', '--name-only', late, next]).split('\n').sort(), [...files].sort());
  assert.equal(await refresh(dir, '', {...plan, previous: next}, tree, () => {}), next);
  assert.equal(git(['rev-parse', ref]), next);

  // The generator overwrites this source edit, leaving the proposal tree identical.
  git(['read-tree', late]);
  const moved = commit(chart, 'late chart annotation', late);
  git(['update-ref', 'refs/heads/main', moved]);
  const updated = {...plan, previous: next, sha: moved};
  const merged = await refresh(dir, '', updated, tree, () => {});
  assert.notEqual(merged, next);
  assert.equal(git(['rev-parse', merged + '^{tree}']), git(['rev-parse', next + '^{tree}']));
  assert.equal(git(['show', '-s', '--format=%P', merged]), next + ' ' + moved);
  assert.equal(await refresh(dir, '', {...updated, previous: merged}, tree, () => {}), merged);
  assert.equal(git(['rev-parse', ref]), merged);
});
