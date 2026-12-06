import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { GlobalConfig } from '/usr/local/renovate/dist/config/global.js';
import { init } from '/usr/local/renovate/dist/logger/index.js';
import { extractPackageFile } from '/usr/local/renovate/dist/modules/manager/custom/regex/index.js';
import { getExpression } from '/usr/local/renovate/dist/util/jsonata.js';
import { doAutoReplace } from '/usr/local/renovate/dist/workers/repository/update/branch/auto-replace.js';

await init();
const config = JSON.parse(await readFile('/workspace/renovate.json', 'utf8'));
const content = await readFile('/workspace/nextcloud/apps.txt', 'utf8');
const manager = config.customManagers.find((item) => item.datasourceTemplate === 'custom.nextcloud-app');
const deps = extractPackageFile(content, 'nextcloud/apps.txt', manager).deps;
assert.equal(deps.length, 8);
assert.ok(deps.some((dep) => dep.depName === 'spreed' && dep.packageName === 'nextcloud-releases/spreed'));

const digest = 'a'.repeat(64);
for (const [packageName, assetName] of [
    ['nextcloud-releases/notes', 'notes-v6.2.0.tar.gz'],
    ['nextcloud/tasks', 'tasks.tar.gz'],
]) {
    const template = config.customDatasources['nextcloud-app'].transformTemplates[0]
        .replaceAll('{{{packageName}}}', packageName);
    const expression = getExpression(template);
    if (expression instanceof Error) throw expression;
    const releases = [
        { tag_name: 'v6.2.0', draft: false, prerelease: false, assets: [{ name: assetName, digest: `sha256:${digest}` }] },
        { tag_name: 'v6.3.0', draft: false, prerelease: true, assets: [{ name: assetName, digest: `sha256:${digest}` }] },
        { tag_name: 'v6.4.0', draft: false, prerelease: false, assets: [{ name: assetName, digest: null }] },
    ];
    const result = await expression.evaluate(releases);
    assert.equal(result.releases.length, 1);
    assert.equal(result.releases[0].version, '6.2.0');
    assert.equal(result.releases[0].digest, digest);
}

const dir = await mkdtemp(join(tmpdir(), 'nextcloud-renovate-test-'));
try {
    await mkdir(join(dir, 'nextcloud'));
    await writeFile(join(dir, 'nextcloud/apps.txt'), content);
    GlobalConfig.set({ localDir: dir });
    const update = {
        ...manager,
        ...deps[0],
        manager: 'regex',
        packageFile: 'nextcloud/apps.txt',
        depIndex: 0,
        newValue: '6.2.0',
        newDigest: digest,
    };
    const updated = await doAutoReplace(update, content, false);
    assert.ok(updated.includes(`notes nextcloud-releases/notes 6.2.0 ${digest}`));
} finally {
    await rm(dir, { recursive: true, force: true });
}
console.log('Nextcloud Renovate extraction, lookup and replacement passed');
