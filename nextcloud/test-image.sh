#!/usr/bin/env bash
set -euo pipefail

image=${1:?usage: test-image.sh IMAGE}
temp=$(mktemp -d)
container=
cleanup() {
    if [[ -n ${container} ]]; then
        docker rm -f -v "${container}" >/dev/null
    fi
    rm -rf "${temp}"
}
trap cleanup EXIT
curl -fsSL --retry 3 \
    https://github.com/nextcloud-releases/notes/releases/download/v6.0.0/notes-v6.0.0.tar.gz \
    -o "${temp}/notes.tar.gz"
echo "c62017cbb09e9d8355c60bbd2af5531f75c22632e946aab15eff9852c39a6fdd  ${temp}/notes.tar.gz" | sha256sum -c -
curl -fsSL --retry 3 \
    https://github.com/nextcloud-releases/calendar/releases/download/v6.6.5/calendar-v6.6.5.tar.gz \
    -o "${temp}/calendar.tar.gz"
echo "e3afbc2a10db87920f5347279423422411010550a809b2902c0e8cf2f2492107  ${temp}/calendar.tar.gz" | sha256sum -c -
curl -fsSL --retry 3 \
    https://github.com/nextcloud-releases/forms/releases/download/v5.4.4/forms-v5.4.4.tar.gz \
    -o "${temp}/forms.tar.gz"
echo "bc5a343c97d0888c0106ebc8646764176f5ed088d5b9bbf20985a7a481f6a9d9  ${temp}/forms.tar.gz" | sha256sum -c -
container=$(docker run -d \
    -e NEXTCLOUD_ADMIN_USER=testadmin \
    -e NEXTCLOUD_ADMIN_PASSWORD=testpassword \
    -e SQLITE_DATABASE=nextcloud \
    -v "${temp}/notes.tar.gz:/tmp/old-notes.tar.gz:ro" \
    -v "${temp}/calendar.tar.gz:/tmp/old-calendar.tar.gz:ro" \
    -v "${temp}/forms.tar.gz:/tmp/old-forms.tar.gz:ro" \
    --entrypoint /bin/sh "${image}" -c '
        if [ ! -e /tmp/notes-fixture-ready ]; then
            mv /opt/nextcloud-apps/notes /tmp/new-notes
            mv /opt/nextcloud-apps/calendar /tmp/new-calendar
            mv /opt/nextcloud-apps/forms /tmp/new-forms
            tar -xzf /tmp/old-notes.tar.gz -C /opt/nextcloud-apps
            tar -xzf /tmp/old-calendar.tar.gz -C /opt/nextcloud-apps
            tar -xzf /tmp/old-forms.tar.gz -C /opt/nextcloud-apps
            touch /tmp/notes-fixture-ready
        fi
        exec /entrypoint.sh apache2-foreground
    ')

wait_for_start() {
    local expected=$1 count
    for _ in {1..120}; do
        count=$(docker logs "${container}" 2>&1 | grep -c 'Finished executing the script.*before-starting/install-apps.sh' || true)
        if (( count >= expected )); then
            return
        fi
        if [[ $(docker inspect -f '{{.State.Running}}' "${container}") != true ]]; then
            break
        fi
        sleep 2
    done
    docker logs "${container}" >&2
    echo "error: Nextcloud startup did not complete" >&2
    return 1
}

wait_for_start 1
docker exec -u www-data "${container}" php /var/www/html/occ app:list --output=json |
    jq -e '(.disabled | has("notes") and has("calendar") and has("contacts") and has("forms") and has("previewgenerator") and has("tasks") and has("whiteboard") and (has("spreed") | not)) and (.enabled | has("spreed") | not)'

for app in notes calendar contacts forms previewgenerator tasks whiteboard; do
    docker exec -u www-data "${container}" php /var/www/html/occ config:app:get "$app" installed_version | grep -q .
done
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get notes installed_version)" = 6.0.0
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get calendar installed_version)" = 6.6.5
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get forms installed_version)" = 5.4.4
docker exec -u www-data "${container}" php /var/www/html/occ app:enable notes
docker exec -u www-data "${container}" php /var/www/html/occ group:add testgroup
docker exec -u www-data "${container}" php /var/www/html/occ app:enable --groups testgroup calendar
new_version=$(docker exec "${container}" php -r 'echo simplexml_load_file("/tmp/new-notes/appinfo/info.xml")->version;')
new_calendar=$(docker exec "${container}" php -r 'echo simplexml_load_file("/tmp/new-calendar/appinfo/info.xml")->version;')
new_forms=$(docker exec "${container}" php -r 'echo simplexml_load_file("/tmp/new-forms/appinfo/info.xml")->version;')
docker exec "${container}" sh -c 'rm -rf /opt/nextcloud-apps/notes /opt/nextcloud-apps/calendar /opt/nextcloud-apps/forms; mv /tmp/new-notes /opt/nextcloud-apps/notes; mv /tmp/new-calendar /opt/nextcloud-apps/calendar; mv /tmp/new-forms /opt/nextcloud-apps/forms'
docker restart "${container}" >/dev/null
wait_for_start 2
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get notes installed_version)" = "$new_version"
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get calendar installed_version)" = "$new_calendar"
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get forms installed_version)" = "$new_forms"
docker exec -u www-data "${container}" php /var/www/html/occ config:app:get calendar enabled | jq -e '. == ["testgroup"]'
docker exec -u www-data "${container}" php /var/www/html/occ app:list --output=json |
    jq -e '(.enabled | has("notes") and has("calendar")) and (.disabled | has("forms"))'

docker exec "${container}" sh -c 'rm -rf /opt/nextcloud-apps/notes; tar -xzf /tmp/old-notes.tar.gz -C /opt/nextcloud-apps'
docker restart "${container}" >/dev/null
wait_for_start 3
test "$(docker exec -u www-data "${container}" php /var/www/html/occ config:app:get notes installed_version)" = "$new_version"
test "$(docker exec "${container}" php -r 'echo simplexml_load_file("/var/www/html/custom_apps/notes/appinfo/info.xml")->version;')" = "$new_version"

docker rm -f -v "${container}" >/dev/null
container=
container=$(docker run -d "${image}")
wait_for_start 1
docker exec -u www-data "${container}" php /var/www/html/occ maintenance:install \
    --database=sqlite --admin-user=testadmin --admin-pass=testpassword
docker restart "${container}" >/dev/null
wait_for_start 2
docker exec -u www-data "${container}" php /var/www/html/occ app:list --output=json |
    jq -e '(.disabled | has("notes") and has("calendar") and has("contacts") and has("forms") and has("previewgenerator") and has("tasks") and has("whiteboard") and (has("spreed") | not)) and (.enabled | has("spreed") | not)'
docker exec -u www-data "${container}" php /var/www/html/occ config:app:get notes installed_version | grep -q .
