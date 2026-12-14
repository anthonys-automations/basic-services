# syntax=docker/dockerfile:1.28

# The Python runtime the exporter has always run on (the k8s-infra sidecar's
# image). Renovate moves the tag and digest together; it must stay the first
# FROM: the release workflow records it as the base image.
FROM python:3.15.2-alpine3.24@sha256:0f9552bb28711333da16915ec146f5e6bb44a7fdac9ced15dc17c2e0206346dd AS base

FROM base AS image
# WORKDIR creates /app as 0755; a COPY --chmod would apply its mode to the new directory too.
WORKDIR /app
COPY --chmod=0444 wazuh_exporter.py /app/wazuh_exporter.py

# Runs on every build and architecture, so no release can publish a program
# that fails its tests on this exact interpreter. openssl only makes the
# synthetic test certificates; it never reaches the published image.
FROM image AS verify
RUN apk add --no-cache openssl
COPY tests/ /app/tests/
RUN PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s tests && touch /tmp/verified

FROM image
# Makes the verify stage a dependency of the published image without copying
# anything out of it.
RUN --mount=type=bind,from=verify,source=/tmp/verified,target=/run/verified true

ENV PYTHONUNBUFFERED=1 \
    PYTHONDONTWRITEBYTECODE=1
USER 65534:65534
EXPOSE 9500
ENTRYPOINT ["python3", "-u", "-B", "/app/wazuh_exporter.py"]
LABEL org.opencontainers.image.description="Prometheus exporter for the Wazuh manager API and Wazuh indexer alert and vulnerability aggregates"

ARG GIT_COMMIT=unknown
ENV GIT_COMMIT=${GIT_COMMIT}
