'use strict';

const assert = require('node:assert/strict');
const {createRequire} = require('node:module');
const {Manifest} = require('release-please');
const {RepositoryFileCache} = require('@google-automations/git-file-utils');

async function testReleaseNotes() {
  const github = {
    repository: {owner: 'fixture', repo: 'operator'},
    async getFileJson(path, branch) {
      assert.equal(branch, 'release-0.7');
      if (path === 'release-please-config.json') {
        return require('../../../release-please-config.json');
      }
      assert.equal(path, '.release-please-manifest.json');
      return {'.': '0.7.0'};
    },
  };
  const manifest = await Manifest.fromManifest(github, 'release-0.7');
  const strategy = (await manifest.getStrategiesByPath())['.'];

  // Exercise the HTML parser through the same strategy that reads release PRs.
  const body = [
    'Release notes', '---',
    '<details><summary>operator: 0.7.1</summary>Fix <code>backup</code> retries.</details>',
    '<details><summary>chart: 0.7.2</summary>Update defaults.</details>',
    '---', 'End',
  ].join('\n');
  const parsed = await strategy.parsePullRequestBody(body);
  assert.deepEqual(
    parsed.releaseData.map(({component, version, notes}) => [component, version.toString(), notes]),
    [['operator', '0.7.1', 'Fix backup retries.'], ['chart', '0.7.2', 'Update defaults.']]
  );
  const single = await strategy.parsePullRequestBody('Release notes\n---\n## [0.7.1]\n\n* Fix retries.\n---');
  assert.equal(single.releaseData.length, 1);
  assert.equal(single.releaseData[0].version.toString(), '0.7.1');
}

async function main() {
  await testReleaseNotes();
  const paths = [
    'package.json',
    'charts/openbao-operator/Chart.yaml',
    'charts/openbao-operator/values.yaml',
    '.github/workflows/release.yml',
    'services/worker/package.json',
    'services/worker/src/main.js',
    'services/api/package.json',
    'README.md',
  ];
  const tree = paths.map(path => ({path, type: 'blob', mode: '100644'}));
  tree.push({path: 'services/submodule/package.json', type: 'commit', mode: '160000'});
  let requests = 0;
  const octokit = {
    git: {
      getTree: async request => {
        assert.equal(request.owner, 'fixture');
        assert.equal(request.repo, 'fixture');
        assert.equal(request.tree_sha, 'main');
        requests++;
        return {data: {tree, truncated: false}};
      },
    },
  };
  const cache = new RepositoryFileCache(octokit, {owner: 'fixture', repo: 'fixture'});
  const cases = [
    ['*.json', undefined, ['package.json']],
    ['**/package.json', undefined, [
      'package.json', 'services/worker/package.json', 'services/api/package.json',
    ]],
    ['charts/**/*.{yaml,yml}', undefined, [
      'charts/openbao-operator/Chart.yaml', 'charts/openbao-operator/values.yaml',
    ]],
    ['.github/workflows/*.yml', undefined, ['.github/workflows/release.yml']],
    ['services/+(worker|api)/package.json', undefined, [
      'services/worker/package.json', 'services/api/package.json',
    ]],
    ['services/worker/**', 'services/worker', ['package.json', 'src/main.js']],
    ['missing/**/*.json', undefined, []],
  ];
  for (const [glob, prefix, expected] of cases) {
    assert.deepEqual(await cache.findFilesByGlob(glob, 'main', prefix), expected, glob);
  }
  assert.equal(requests, 1, 'the fixture tree must be cached');
  const consumerRequire = createRequire(require.resolve('@google-automations/git-file-utils'));
  const version = consumerRequire('minimatch/package.json').version;
  console.log(`release-please file discovery passed ${cases.length} cases with minimatch ${version}`);
}

main().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
