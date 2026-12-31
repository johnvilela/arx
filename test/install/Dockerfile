# A small server with systemd, like a new VPS, to test install.sh.
ARG BASE
FROM ghcr.io/letsencrypt/pebble@sha256:0c81f05db371f436c97fb894bd6d2ab8fc9c8e2ce40f8bef8a8e15941bcd75ef AS pebble

FROM ${BASE}
RUN if command -v apt-get >/dev/null; then \
      apt-get update && apt-get install -y --no-install-recommends systemd curl ca-certificates && rm -rf /var/lib/apt/lists/*; \
    else \
      dnf install -y systemd procps-ng && dnf clean all; \
    fi
# Pebble takes the place of Let's Encrypt.
COPY --from=pebble /app /pebble/pebble
COPY --from=pebble /test/certs /pebble/certs
COPY pebble.json trust.sh /pebble/
COPY pebble.service /etc/systemd/system/
COPY pebble.conf /etc/systemd/system/arx-proxy.service.d/
RUN systemctl enable pebble
# systemd needs to write to its cgroup, and a container mounts it read only.
CMD ["/bin/sh", "-c", "mount -o remount,rw /sys/fs/cgroup && exec /usr/lib/systemd/systemd"]
