# A small server with systemd, like a new VPS, to test install.sh.
ARG BASE
FROM ${BASE}
RUN if command -v apt-get >/dev/null; then \
      apt-get update && apt-get install -y --no-install-recommends systemd curl ca-certificates && rm -rf /var/lib/apt/lists/*; \
    else \
      dnf install -y systemd procps-ng && dnf clean all; \
    fi
# systemd needs to write to its cgroup, and a container mounts it read only.
CMD ["/bin/sh", "-c", "mount -o remount,rw /sys/fs/cgroup && exec /usr/lib/systemd/systemd"]
