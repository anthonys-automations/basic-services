FROM docker.io/anthonysautomations/dante-client:2026.12.03.1

RUN apk update && apk add --no-cache transmission-daemon jq

COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh

# Build-time provenance: the Git commit this image was built from, requested so a
# running container can be traced back to source for audit. Kept as an env var
# (not just an OCI label) so it is readable from inside the container, and
# declared after the package layers so a new commit does not invalidate the apk
# cache.
ARG GIT_COMMIT=unknown
ENV GIT_COMMIT=${GIT_COMMIT}

USER 100:101
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
