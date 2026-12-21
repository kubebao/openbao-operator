'use strict';

const {execFileSync} = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

// The REST ref endpoint only checks ancestry. An exact lease also rejects
// a rewind between inspection and push. Build the tree from the NEW base,
// with the old proposal as a parent so this is still a fast-forward.
async function refresh(remote, token, plan, files, recheck) {
  const {head, base, sha, previous, title} = plan;
  const ref = 'refs/heads/' + head;
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'release-refresh-'));
  const env = {
    PATH: process.env.PATH, HOME: dir, GIT_CONFIG_NOSYSTEM: '1',
    GIT_TERMINAL_PROMPT: '0', GH_TOKEN: token,
  };
  function git(args, input) {
    return execFileSync('git', [
      '-c', 'credential.helper=!gh auth git-credential',
      '-c', 'user.name=openbao-operator-release-pr[bot]',
      '-c', 'user.email=270663009+openbao-operator-release-pr[bot]@users.noreply.github.com',
      ...args,
    ], {cwd: dir, env, input, encoding: 'utf8', stdio: 'pipe'}).trim();
  }
  try {
    git(['init', '--bare', '--quiet']);
    git(['fetch', '--depth=1', '--no-tags', remote,
      'refs/heads/' + base + ':refs/source', ref + ':refs/proposal']);
    if (git(['rev-parse', 'refs/source']) !== sha || git(['rev-parse', 'refs/proposal']) !== previous) {
      throw Error('Source or proposal moved before refresh');
    }
    git(['read-tree', sha]);
    for (const file of files) {
      const blob = git(['hash-object', '-w', '--stdin'], file.content);
      git(['update-index', '--add', '--cacheinfo', file.mode, blob, file.path]);
    }
    const tree = git(['write-tree']);
    await recheck();
    // A depth-one fetch hides parents from revision walks. Read the stored
    // headers because every generated proposal records its source as a parent.
    const headers = git(['cat-file', 'commit', previous]).split('\n\n', 1)[0].split('\n');
    if (headers.includes('tree ' + tree) && headers.includes('parent ' + sha)) return previous;
    const commit = git(['commit-tree', tree, '-p', previous, '-p', sha, '-m', title]);
    git(['push', '--force-with-lease=' + ref + ':' + previous, remote, commit + ':' + ref]);
    return commit;
  } finally {
    fs.rmSync(dir, {recursive: true, force: true});
  }
}

module.exports = {refresh};
