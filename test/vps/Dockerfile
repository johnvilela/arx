# The server of the installer tests, with SSH and the tools of a VPS.
FROM arx-install-test:ubuntu-24.04
RUN apt-get update && \
    apt-get install -y --no-install-recommends openssh-server systemd-sysv dbus sudo nano less iproute2 && \
    rm -rf /var/lib/apt/lists/* && \
    mkdir -p /arx/dist && install -d -m 700 /root/.ssh && \
    printf 'ARX_RELEASE_URL=file:///arx/dist\nARX_PROXY_URL=file:///arx/traefik\n' >>/etc/environment && \
    printf '\n  Install the arx of your folder:\n\n    curl -fsSL file:///arx/install.sh | sh\n\n' >/etc/motd
