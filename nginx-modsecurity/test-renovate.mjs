import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { GlobalConfig } from '/usr/local/renovate/dist/config/global.js';
import { init } from '/usr/local/renovate/dist/logger/index.js';
import { extractPackageFile as extractDockerfile } from '/usr/local/renovate/dist/modules/manager/dockerfile/extract.js';
import { extractPackageFile } from '/usr/local/renovate/dist/modules/manager/custom/regex/index.js';
import { doAutoReplace } from '/usr/local/renovate/dist/workers/repository/update/branch/auto-replace.js';

await init();
const packageFile = 'nginx-modsecurity/Dockerfile';
const config = JSON.parse(await readFile('/workspace/renovate.json', 'utf8'));
const content = await readFile(`/workspace/${packageFile}`, 'utf8');
const manager = config.customManagers.find((item) =>
    item.managerFilePatterns.some((pattern) => new RegExp(pattern.slice(1, -1)).test(packageFile)));
const deps = extractPackageFile(content, packageFile, manager).deps;
assert.deepEqual(deps.map((dep) => [dep.datasource, dep.depName]), [
    ['github-tags', 'owasp-modsecurity/ModSecurity'],
    ['github-tags', 'owasp-modsecurity/ModSecurity-nginx'],
    ['github-tags', 'coreruleset/coreruleset'],
    ['github-tags', 'coreruleset/nextcloud-rule-exclusions-plugin'],
]);
for (const dep of deps) {
    assert.match(dep.currentValue, /^v\d+\.\d+\.\d+$/);
    assert.match(dep.currentDigest, /^[a-f0-9]{40}$/);
}

// The release workflow takes the version from the first FROM, so the NGF base
// must be the first image the dockerfile manager sees, pinned by tag and digest.
const base = extractDockerfile(content, packageFile, {}).deps.find((dep) => dep.depType !== 'syntax');
assert.equal(base.depName, 'ghcr.io/nginx/nginx-gateway-fabric/nginx');
assert.match(base.currentValue, /^\d+\.\d+\.\d+$/);
assert.match(base.currentDigest, /^sha256:[a-f0-9]{64}$/);

const dir = await mkdtemp(join(tmpdir(), 'nginx-modsecurity-renovate-test-'));
try {
    await mkdir(join(dir, 'nginx-modsecurity'));
    await writeFile(join(dir, packageFile), content);
    GlobalConfig.set({ localDir: dir });
    const newDigest = 'b'.repeat(40);
    const update = {
        ...manager,
        ...deps[2],
        manager: 'regex',
        packageFile,
        depIndex: 2,
        newValue: 'v4.99.0',
        newDigest,
    };
    const updated = await doAutoReplace(update, content, false);
    assert.ok(updated.includes(`ARG CRS_VERSION=v4.99.0\nARG CRS_COMMIT=${newDigest}\n`));
    assert.ok(updated.includes(`ARG MODSECURITY_COMMIT=${deps[0].currentDigest}\n`));
} finally {
    await rm(dir, { recursive: true, force: true });
}
console.log('nginx-modsecurity Renovate extraction and replacement passed');
