# Nextcloud

This image extends the official `nextcloud` FPM Alpine image. It bundles Notes,
Calendar, Contacts, Forms, Preview Generator, Talk, Tasks, and
Whiteboard as verified app-store release archives. See the
[official image documentation](https://hub.docker.com/_/nextcloud/) for database,
storage, reverse-proxy, upgrade, and environment configuration.
The FPM image requires a separate web server configured to communicate with it
over FastCGI.

On startup the image installs the bundled apps and upgrades older copies in
`/var/www/html/custom_apps` to the bundled versions, including their database
migrations. It never downgrades a newer app. Apps are installed disabled;
administrators decide which to enable. Existing enabled, disabled and
group-restricted settings are retained. For a web-based first installation,
restart the container after completing setup to install the apps.

The versions come from the image, not a live app-store lookup at startup. Pull
and restart with a newer image to receive app updates. Back up Nextcloud before
upgrading and stop other replicas during an upgrade: replacing shared app files
while another server is running can disrupt requests.

Renovate updates the pinned versions and SHA-256 hashes in [apps.txt](apps.txt)
together from upstream GitHub release assets. The build rejects app versions
incompatible with the base image. Incompatible app updates need attention before
validation can pass. A major Nextcloud upgrade may also require updating other
installed apps separately. Apps removed from the image are not uninstalled from
existing persistent installations; an administrator can remove them in Nextcloud.
Whiteboard requires a separate
[collaboration server](https://github.com/nextcloud/whiteboard#running-the-websocket-server)
to save edits. Preview Generator also needs its background jobs configured.
Talk calls between users on different networks need a TURN server, and larger
calls need the
[High-performance backend](https://nextcloud-talk.readthedocs.io/en/latest/quick-install/).

Release tags follow the exact upstream base tag, e.g. `35.0.2-fpm-alpine`, then
`35.0.2-fpm-alpine.1`, `35.0.2-fpm-alpine.2`, etc. for rebuilds of that same base. Tags are immutable
multi-architecture manifests; `latest` is a moving convenience alias. Manual
arm64-only releases use an independent `-arm64` stream. For downstream
Renovate, use:

```yaml
# renovate: datasource=docker depName=anthonysautomations/nextcloud versioning=regex:^(?<major>\d+)\.(?<minor>\d+)\.(?<patch>\d+)-(?<compatibility>fpm-alpine)(?:\.(?<build>\d+))?$
image: anthonysautomations/nextcloud:35.0.2-fpm-alpine
```

Nextcloud only supports upgrading one major version at a time; configure
downstream Renovate and deployment policies accordingly. Back up the database
and data before upgrades.
