<?php
declare(strict_types=1);

define('OC_CONSOLE', 1);
require_once '/var/www/html/lib/base.php';

$config = \OCP\Server::get(\OCP\IConfig::class);
if (!$config->getSystemValueBool('installed', false)) {
    exit(0);
}

$app = $argv[1];
$manager = \OCP\Server::get(\OCP\App\IAppManager::class);
$versions = $manager->getAppInstalledVersions();
$available = $manager->getAppVersion($app, false);

if (!isset($versions[$app])) {
    if ($config->getAppValue($app, 'enabled', 'no') !== 'no') {
        throw new RuntimeException("$app is enabled but has no installed version");
    }
    \OCP\Server::get(\OC\Installer::class)->installApp($app);
    echo "$app $available installed (disabled)\n";
} elseif (version_compare($available, $versions[$app], '<')) {
    throw new RuntimeException("$app cannot be downgraded from {$versions[$app]} to $available");
} elseif (version_compare($available, $versions[$app], '>')) {
    if (!$manager->upgradeApp($app)) {
        throw new RuntimeException("Failed to upgrade $app");
    }
    echo "$app upgraded from {$versions[$app]} to $available\n";
}
