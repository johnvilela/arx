#!/bin/sh
# A light test server on this PC: a container with systemd and SSH. Use it
# with 'make vps', 'make vps-stop' and 'make vps-reset'.
#
#   vps.sh ssh [COMMAND]   Start the server when needed, and enter it.
#   vps.sh stop            Stop the server and keep its data.
#   vps.sh reset           Delete the server and its data.
#
# Environment variables:
#   VPS        Name of the server (arx-vps).
#   VPS_PORT   Port of this PC that opens the page (8080).
#
# shortcut: it shares the kernel of this PC, use a real VPS to test a kernel
# or a firewall.
set -eu

cd "$(dirname "$0")/../.."
name="${VPS:-arx-vps}"
port="${VPS_PORT:-8080}"
state=".vps-$name" # the SSH key, so that nothing goes in ~/.ssh

create() {
  base=arx-install-test:ubuntu-24.04
  docker build -q -t "$base" --build-arg BASE=ubuntu:24.04 test/install
  docker build -q -t arx-vps test/vps
  # The options of the installer tests. The volumes keep the apps after a
  # reboot, and the limits protect this PC.
  docker run -d --name "$name" --hostname arx-vps \
    --memory=1g --memory-swap=1g --cpus=2 \
    --cap-add=SYS_ADMIN --cap-add=NET_ADMIN --cap-add=SYS_RESOURCE --cgroupns=private \
    --security-opt=seccomp=unconfined --security-opt=apparmor=unconfined --security-opt=systempaths=unconfined \
    -v "$PWD/.cache:/arx/traefik:ro" --tmpfs=/run --tmpfs=/tmp -v /var/lib/docker -v /var/lib/containerd \
    --stop-signal=SIGRTMIN+3 arx-vps
}

start() {
  if ! docker container inspect "$name" >/dev/null 2>&1; then
    echo "Creating the server..."
    create >/dev/null
  fi
  docker start "$name" >/dev/null
  if [ ! -f "$state/key" ]; then
    mkdir -p "$state"
    ssh-keygen -q -t ed25519 -N '' -C arx-vps -f "$state/key"
  fi
  docker exec -i "$name" sh -c 'cat >/root/.ssh/authorized_keys' <"$state/key.pub"
  docker cp -q install.sh "$name:/arx/install.sh"
  docker cp -q dist/. "$name:/arx/dist"
  address=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$name")
  # A real VPS keeps its address, but Docker can give a new one after a stop.
  docker exec "$name" sh -c '
    sed -i "/^ARX_PUBLIC_IP=/d" /etc/environment && echo "ARX_PUBLIC_IP=$1" >>/etc/environment
    unit=/etc/systemd/system/arx.service
    if [ -f "$unit" ] && ! grep -qx "Environment=ARX_PUBLIC_IP=$1" "$unit"; then
      sed -i "s/^Environment=ARX_PUBLIC_IP=.*/Environment=ARX_PUBLIC_IP=$1/" "$unit"
      systemctl daemon-reload && systemctl restart arx
    fi' sh "$address"
  tries=0
  until server true 2>/dev/null; do
    tries=$((tries + 1))
    [ "$tries" -lt 60 ] || { echo "the server does not answer: see 'docker logs $name'"; return 1; }
    sleep 0.5
  done
  # Wait for the services too, such as arx after a reboot.
  server systemctl is-system-running --wait >/dev/null || true
}

# HostKeyAlias: the address can change after a restart.
server() {
  ssh -i "$state/key" -o IdentitiesOnly=yes -o HostKeyAlias=arx-vps -o ConnectTimeout=5 \
    -o UserKnownHostsFile="$state/known_hosts" -o StrictHostKeyChecking=accept-new -o LogLevel=ERROR "root@$address" "$@"
}

case "${1:-}" in
  ssh)
    shift
    start >&2
    [ $# -gt 0 ] || cat <<EOF
When arx is installed, open https://$address. The browser warns, because the
certificate is from Pebble, a local copy of Let's Encrypt. While this session
is open, http://127.0.0.1:$port works too.
EOF
    server -L "$port:127.0.0.1:8080" "$@"
    ;;
  stop)
    docker stop -t 30 "$name" >/dev/null
    echo "The server is stopped. 'make vps' starts it again with its data."
    ;;
  reset)
    docker rm -fv "$name" >/dev/null 2>&1 || true
    rm -rf "$state"
    echo "The server is deleted. 'make vps' creates a new one."
    ;;
  *)
    echo "usage: vps.sh ssh [COMMAND] | stop | reset" >&2
    exit 2
    ;;
esac
