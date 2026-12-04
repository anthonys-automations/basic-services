FROM nextcloud:35.0.3-fpm-alpine

# These are app-store release archives, not source snapshots. Renovate updates
# each version and its hash together.
COPY apps.txt /tmp/apps.txt
RUN set -eu; \
    mkdir -p /opt/nextcloud-apps; \
    while read -r app repo version hash; do \
        if [ "$app" = tasks ]; then \
            url="https://github.com/${repo}/releases/download/v${version}/tasks.tar.gz"; \
        else \
            url="https://github.com/${repo}/releases/download/v${version}/${app}-v${version}.tar.gz"; \
        fi; \
        curl -fsSL --retry 3 "$url" -o /tmp/app.tar.gz; \
        echo "${hash}  /tmp/app.tar.gz" | sha256sum -c -; \
        tar -xzf /tmp/app.tar.gz -C /opt/nextcloud-apps; \
        test -f "/opt/nextcloud-apps/${app}/appinfo/info.xml"; \
        APP="$app" php -r '$x = simplexml_load_file("/opt/nextcloud-apps/" . getenv("APP") . "/appinfo/info.xml"); $v = getenv("NEXTCLOUD_VERSION"); $d = $x->dependencies->nextcloud[0]; if (!$d || version_compare($v, (string)$d["min-version"], "<") || version_compare(explode(".", $v)[0], (string)$d["max-version"], ">")) { fwrite(STDERR, getenv("APP") . " is incompatible with Nextcloud " . $v . "\n"); exit(1); }'; \
    done < /tmp/apps.txt; \
    rm /tmp/apps.txt /tmp/app.tar.gz; \
    chown -R www-data:www-data /opt/nextcloud-apps

COPY --chmod=755 install-apps.sh /docker-entrypoint-hooks.d/before-starting/install-apps.sh
COPY --chmod=755 install-apps.sh /docker-entrypoint-hooks.d/pre-upgrade/install-apps.sh
COPY --chmod=755 install-apps.sh /docker-entrypoint-hooks.d/post-installation/install-apps.sh
COPY manage-apps.php /opt/manage-apps.php

ARG GIT_COMMIT=unknown
ENV GIT_COMMIT=${GIT_COMMIT}
