#!/bin/sh
set -eu

mkdir -p /var/www/html/custom_apps
(
    flock -x 9
    for source in /opt/nextcloud-apps/*; do
        app=${source##*/}
        dest="/var/www/html/custom_apps/$app"
        backup="/var/www/html/custom_apps/.${app}.previous"

        # Recover an interrupted directory swap before comparing versions.
        if [ -e "$backup" ]; then
            if [ ! -e "$dest" ]; then
                mv "$backup" "$dest"
            else
                rm -rf "$backup"
            fi
        fi

        if [ -e "$dest" ]; then
            # shellcheck disable=SC2016
            versions=$(php -r '
                foreach (array_slice($argv, 1) as $path) {
                    $xml = simplexml_load_file($path . "/appinfo/info.xml");
                    if ($xml === false || (string)$xml->version === "") {
                        throw new RuntimeException("Invalid app metadata: " . $path);
                    }
                    echo (string)$xml->version, "\n";
                }
            ' "$dest" "$source")
            current=$(printf '%s\n' "$versions" | sed -n '1p')
            bundled=$(printf '%s\n' "$versions" | sed -n '2p')
            # shellcheck disable=SC2016
            if php -r 'exit(version_compare($argv[1], $argv[2], ">=") ? 0 : 1);' "$current" "$bundled"; then
                continue
            fi
        fi

        (
            temp=$(mktemp -d "/var/www/html/custom_apps/.${app}.XXXXXX")
            trap '[ -e "$dest" ] || { [ ! -e "$backup" ] || mv "$backup" "$dest"; }; rm -rf "$temp"' EXIT
            cp -R "$source/." "$temp/"
            if [ -e "$dest" ]; then
                mv "$dest" "$backup"
            fi
            mv "$temp" "$dest"
            rm -rf "$backup"
        )
    done

    case "$0" in
        */pre-upgrade/*) exit 0 ;;
    esac
    for source in /opt/nextcloud-apps/*; do
        php /opt/manage-apps.php "${source##*/}"
    done
) 9> /var/www/html/custom_apps/.bundled-apps.lock
