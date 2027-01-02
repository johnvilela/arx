#!/bin/sh
# arx development
# Install or update arx on a Linux server with systemd:
#
#   Verify install.sh.sig with your trusted /etc/arx/release.pub, then
#   run this script as root. See README.md for the commands.
#
# The script downloads the newest release, checks it, and runs it as a
# service with its own user. It installs Docker Engine from the packages of
# Docker when the server does not have it, and stops when the server has one
# older than 28.3.3. Traefik runs as the service arx-proxy: it receives the
# visitors on ports 80 and 443, and gets the HTTPS certificates from Let's
# Encrypt, so you accept the terms of Let's Encrypt.
# Run it again to update: it keeps the data in /var/lib/arx and the settings
# of 'systemctl edit arx' and 'systemctl edit arx.socket'.
#
# Environment variables:
#   ARX_RELEASE_URL   Folder with the files of the release, for a mirror.
#   ARX_VERSION       Exact signed release to install, for example v1.2.3.
#   ARX_PROXY_URL     Folder with the archive of Traefik, for a mirror.
#   ARX_AUTO_UPDATES Set to 1 to enable unattended upgrades on Debian or Ubuntu.
#   ARX_PUBLIC_IP     Public IPv4 address, when the script finds a wrong one.
#
# Keep it POSIX: sh is dash on Debian and Ubuntu. The style is plain shell,
# so that root does not run one more download.
set -eu

releases=https://github.com/johnvilela/arx/releases
release="${ARX_RELEASE_URL:-$releases/latest/download}"
if [ -n "${ARX_VERSION:-}" ]; then
  release="${ARX_RELEASE_URL:-$releases/download/$ARX_VERSION}"
fi
release_key=/etc/arx/release.pub
release_version=/etc/arx/release.version
binary=/usr/local/bin/arx
unit=/etc/systemd/system/arx.service
socket_unit=/etc/systemd/system/arx.socket

# The checksums are here, so a mirror cannot change Traefik.
traefik_version=v3.8.3
traefik_amd64=363fd1d499dd6a17b9acab8650a254f9d3581f115c0d46c8f6ad21fc98743cd1
traefik_arm64=eba6d6d2ba625e757aa1c4eb0556aff69427939defa769199e45792d4b6dea23
traefik_release="${ARX_PROXY_URL:-https://github.com/traefik/traefik/releases/download/$traefik_version}"
proxy=/usr/local/bin/arx-proxy
proxy_unit=/etc/systemd/system/arx-proxy.service
routes=/var/lib/arx-routes
# This file stays when the installer stops before it restarts the proxy, so
# that the next run does it. A reboot removes it, and restarts the proxy too.
proxy_changed=/run/arx-proxy-changed

# The checksums of the keys that sign the packages of Docker, for apt and for
# dnf, so nobody can change a key on its way. The fingerprints of the keys, to
# compare with the documentation of Docker:
#   9DC8 5822 9FC7 DD38 854A E2D8 8D81 803C 0EBF CD88 (apt)
#   060A 61C5 1B55 8A7F 742B 77AA C52F EB6B 621E 9F35 (dnf)
docker_apt_key=1500c1f56fa9e26b9b8f42452a553675796ade0807cdce11975eb98170b3a570
docker_dnf_key=e6c650e0700b1bf4868b693b30761b926844befc8a0acb7ac0dd9b1faf1b7423

set_style() {
  terminal="" green="" red="" dim="" bold="" reset=""
  if [ -t 1 ] && [ "${TERM:-dumb}" != dumb ] && [ -z "${NO_COLOR:-}" ]; then
    terminal=1
    escape=$(printf '\033')
    green="${escape}[32m" red="${escape}[31m" dim="${escape}[2m" bold="${escape}[1m" reset="${escape}[0m"
  fi
  case "${LC_ALL:-${LC_CTYPE:-${LANG:-}}}" in
    *UTF-8* | *utf-8* | *UTF8* | *utf8*)
      done_mark="✓" fail_mark="✗" frames="⠋ ⠙ ⠹ ⠸ ⠼ ⠴ ⠦ ⠧ ⠇ ⠏"
      top="╭──────────────────────────────╮" side="│" bottom="╰──────────────────────────────╯"
      ;;
    *)
      done_mark="+" fail_mark="x" frames="- \\ | /"
      top="+------------------------------+" side="|" bottom="+------------------------------+"
      ;;
  esac
}

box() {
  printf '\n  %s%s%s\n' "$green" "$top" "$reset"
  printf '  %s%s%s  %s%-28s%s%s%s%s\n' "$green" "$side" "$reset" "$bold" "$1" "$reset" "$green" "$side" "$reset"
  printf '  %s%s%s\n\n' "$green" "$bottom" "$reset"
}

fail() {
  printf '  %s%s%s %s\n' "$red" "$fail_mark" "$reset" "$1" >&2
  exit 1
}

# step LABEL COMMAND... stops the installer when the command fails.
step() {
  try "$@"
  [ "$status" -eq 0 ] || exit 1
}

# try LABEL COMMAND... runs the command with a spinner, and sets $status. It
# shows the output of the command only when it fails. Never use it with ||:
# then the command does not stop at its first error.
try() {
  label=$1
  shift
  "$@" >"$temporary/log" 2>&1 </dev/null 9>&- &
  job=$!
  if [ -n "$terminal" ]; then
    printf '\033[?25l'
    while kill -0 "$job" 2>/dev/null; do
      for frame in $frames; do
        printf '\r  %s%s%s %s' "$green" "$frame" "$reset" "$label"
        sleep 0.08
        kill -0 "$job" 2>/dev/null || break
      done
    done
    printf '\r\033[2K\033[?25h'
  fi
  status=0
  wait "$job" || status=$?
  job=""
  if [ "$status" -ne 0 ]; then
    printf '  %s%s%s %s\n\n' "$red" "$fail_mark" "$reset" "$label" >&2
    sed 's/^/    /' "$temporary/log" >&2
    return 0
  fi
  printf '  %s%s%s %s\n' "$green" "$done_mark" "$reset" "$label"
}

clean_up() {
  [ -z "$job" ] || kill "$job" 2>/dev/null || true
  rm -rf "$temporary" "$proxy.new"
  [ -z "$terminal" ] || printf '\033[?25h'
}

# Only HTTPS, also after a redirect. file:/// is a folder of this server.
download() {
  case "$1" in
    file:///*)
      cp "${1#file://}" "$2" || fail "cannot download $1"
      return
      ;;
  esac
  curl -q -gfsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --retry 3 --connect-timeout 15 --url "$1" -o "$2" || {
    echo "cannot download $1"
    return 1
  }
}

valid_version() {
  case "$1" in *[!v0-9.]*) return 1 ;; esac
  echo "$1" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
}

download_release() {
  [ -z "${ARX_VERSION:-}" ] || valid_version "$ARX_VERSION" || fail "invalid release version"
  # Only an explicit local build may omit the signature. Use a literal
  # absolute path so the signature check and the download see the same file.
  case "$release" in
    file:///*)
      signature=${release#file://}/checksums.txt.sig
      if [ -e "$signature" ] || [ -L "$signature" ]; then
        download "$release/checksums.txt.sig" "$temporary/checksums.txt.sig"
      fi
      ;;
    *) download "$release/checksums.txt.sig" "$temporary/checksums.txt.sig" ;;
  esac
  download "$release/checksums.txt" "$temporary/checksums.txt"
  download "$release/$asset" "$temporary/$asset"
}

check_release() {
  cd "$temporary"
  if [ -f checksums.txt.sig ]; then
    [ -f "$release_key" ] || fail "install the trusted release key at $release_key to verify checksums.txt.sig"
    command -v openssl >/dev/null || fail "the installer needs openssl to verify signatures"
    openssl dgst -sha256 -verify "$release_key" -signature checksums.txt.sig checksums.txt ||
      fail "invalid release signature in checksums.txt.sig"
    version=$(sed -n '1s/^# arx //p' checksums.txt)
    valid_version "$version" || fail "invalid signed release version"
    [ "${ARX_VERSION:-$version}" = "$version" ] || fail "the signed release does not match the requested version"
    if [ -e "$release_version" ]; then
      previous=$(cat "$release_version")
      valid_version "$previous" || fail "invalid installed release version"
      printf '%s\n' "$previous" "$version" | sort -V -C || fail "refusing an older release"
    fi
    echo "$version" >release.version
  else
    case "$release" in file:///*) ;; *) fail "missing release signature" ;; esac
    if [ -n "${ARX_VERSION:-}" ] || grep -q '^# arx ' checksums.txt; then
      fail "missing release signature"
    fi
  fi
  # Only hash our asset. Never pass filenames from a manifest to sha256sum.
  expected=$(awk -v name="$asset" '$2 == name && NF == 2 { print $1 }' checksums.txt)
  actual=$(sha256sum "$asset")
  [ "$expected" = "${actual%% *}" ] || fail "the checksum of $asset is wrong: nothing was installed"
}

proxy_is_current() {
  [ "$("$proxy" version 2>/dev/null | awk '/^Version:/ { print "v" $2 }')" = "$traefik_version" ]
}

download_proxy() {
  download "$traefik_release/$traefik" "$temporary/$traefik"
  echo "$traefik_sum  $temporary/$traefik" | sha256sum -c - || {
    echo "the checksum of $traefik is wrong: nothing was installed"
    return 1
  }
}

# The proxy needs both ports. /proc shows the user of each program that listens.
check_ports() {
  proxy_user=$(id -u arx-proxy 2>/dev/null) || proxy_user=none
  for port in 80 443; do
    if cat /proc/net/tcp /proc/net/tcp6 2>/dev/null | awk -v end="$(printf ':%04X' "$port")" -v user="$proxy_user" \
      '$4 == "0A" && substr($2, length($2) - 4) == end && $8 != user { used = 1 } END { exit !used }'; then
      fail "another program uses port $port, and arx needs ports 80 and 443. Find it with 'ss -ltnp', stop it with 'systemctl disable --now NAME' and run the installer again"
    fi
  done
}

is_ipv4() {
  case "$1" in
    "" | *[!0-9.]*) return 1 ;;
  esac
  echo "$1" | awk -F . '{
    for (i = 1; i <= NF; i++) if ($i !~ /^(0|[1-9][0-9]?[0-9]?)$/ || $i > 255) exit 1
    exit NF != 4
  }'
}

# Let's Encrypt gives no certificate for a private or a reserved address.
is_public_ipv4() {
  is_ipv4 "$1" && echo "$1" | awk -F . '{
    exit $1 == 0 || $1 == 10 || $1 == 127 || $1 >= 224 || ($1 == 100 && $2 >= 64 && $2 < 128) ||
      ($1 == 169 && $2 == 254) || ($1 == 172 && $2 >= 16 && $2 < 32) || ($1 == 192 && $2 == 168)
  }'
}

# An update keeps the address, because the user can have corrected it. A new
# server uses the address of this SSH session, or its first public one.
# Behind NAT, a service of Amazon tells it.
find_public_ip() {
  if [ -n "${ARX_PUBLIC_IP:-}" ]; then
    echo "$ARX_PUBLIC_IP"
    return
  fi
  address=$(sed -n 's/^Environment=ARX_PUBLIC_IP=//p' "$unit" 2>/dev/null) || address=""
  if [ -n "$address" ]; then
    echo "$address"
    return
  fi
  for address in $(echo "${SSH_CONNECTION:-}" | cut -d ' ' -f 3) $(hostname -I 2>/dev/null); do
    if is_public_ipv4 "$address"; then
      echo "$address"
      return
    fi
  done
  address=$(curl -4 -fsS --proto '=https' --tlsv1.2 --max-time 10 https://checkip.amazonaws.com 2>/dev/null) || address=""
  if is_public_ipv4 "$address"; then
    echo "$address"
  fi
}

# Docker publishes the port of each app only on 127.0.0.1, for the proxy.
# Docker Engine before 28.0.0 lets the hosts of the same network segment reach
# such a port, and a reload of firewalld opens it again before 28.3.3. A
# version that the installer cannot read counts as an old one.
check_docker() {
  engine=$(dockerd --version 2>/dev/null | sed -n '1s/^Docker version \([^ ,]*\).*/\1/p')
  # A test version comes before its release: 28.3.3-rc.1 is older than 28.3.3.
  minimum=28.3.3
  case "$engine" in *-*) minimum=28.3.4 ;; esac
  echo "${engine%%[-+]*}" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' &&
    printf '%s\n' "$minimum" "${engine%%[-+]*}" | sort -V -C ||
    fail "Docker Engine ${engine:-of an unknown version} is not safe for arx: before 28.3.3, other hosts of the same network can reach the ports of the apps, which arx opens only on 127.0.0.1. Update Docker Engine to 28.3.3 or newer and run the installer again"
}

set_up_docker() {
  if ! command -v dockerd; then
    install_docker "docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin git"
    check_docker
  fi
  # Before the first change of a Docker that the server already had.
  block_metadata
  if ! docker compose version || ! docker buildx version || ! command -v git; then
    install_docker "docker-buildx-plugin docker-compose-plugin git"
  fi
  # A Docker that did not run shows only now if it uses the chain.
  systemctl start docker
  block_metadata
  systemctl enable docker
}

# The metadata service of a cloud can give the passwords of the server to each
# program that asks. Docker sends the traffic of the containers and of the
# steps of a build through DOCKER-USER, when it uses iptables.
block_metadata() {
  write_firewall >"$temporary/arx-firewall"
  command -v iptables && command -v ip6tables &&
  { ! systemctl is-active --quiet docker || iptables -w 10 -C FORWARD -j DOCKER-USER; } &&
    sh "$temporary/arx-firewall" ||
    fail "arx cannot keep the apps away from the metadata service of a cloud, 169.254.169.254: it needs the commands iptables and ip6tables, and a Docker Engine that uses them. Remove 'iptables' and 'firewall-backend' from /etc/docker/daemon.json, restart Docker and run the installer again"
}

write_firewall() {
  cat <<'EOF'
#!/bin/sh
# install.sh writes this file again on each update.
# docker.service runs it before each start, because a reboot removes the rules:
# no container and no step of a build reaches the metadata service of a cloud.
set -eu

# rule COMMAND RULE... adds the rule when it is missing.
rule() {
  command=$1
  shift
  "$command" -w 10 -C DOCKER-USER "$@" 2>/dev/null || "$command" -w 10 -I DOCKER-USER "$@"
}

# Docker keeps a chain that exists. Port 53 stays open: the name server of
# Google Cloud and of Amazon has a link-local address too.
iptables -w 10 -N DOCKER-USER 2>/dev/null || true
rule iptables -d 169.254.0.0/16 -p tcp ! --dport 53 -j REJECT
rule iptables -d 169.254.0.0/16 -p udp ! --dport 53 -j REJECT
# A kernel without IPv6 has no such file, and needs no rule.
if [ -e /proc/net/if_inet6 ]; then
  ip6tables -w 10 -N DOCKER-USER 2>/dev/null || true
  rule ip6tables -d fd00:ec2::254 -j REJECT
fi
EOF
}

# docker_key CHECKSUM FILE downloads the key that signs the packages of
# Docker. The file gets the key only when it is the one that arx knows.
docker_key() {
  download "$repository/gpg" "$temporary/docker.asc"
  echo "$1  $temporary/docker.asc" | sha256sum -c - || {
    echo "the signing key of Docker is not the one that arx knows: nothing was installed"
    return 1
  }
  place 644 "$2" <"$temporary/docker.asc"
}

# The package manager checks the signature of each package. apt accepts only
# this key for the packages of Docker. dnf adds it to the keys that the server
# already trusts, and accepts a package that one of them signs.
install_docker() {
  if [ -e /snap/bin/docker ]; then
    echo "arx cannot use the Docker of snap: remove it with 'snap remove docker' and run the installer again"
    return 1
  fi
  packages=$1
  . /etc/os-release
  # Docker calls AlmaLinux alma.
  repository="https://download.docker.com/linux/${ID%linux}"
  case "$ID" in
    debian | ubuntu)
      install -d -m 755 /etc/apt/keyrings
      docker_key "$docker_apt_key" /etc/apt/keyrings/docker.asc
      echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] $repository $VERSION_CODENAME stable" \
        >/etc/apt/sources.list.d/docker.list
      apt-get update
      # A new server can hold the lock while it installs its first updates.
      DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends $packages
      ;;
    almalinux | centos | fedora | rhel | rocky)
      # dnf downloads a key and accepts it when a list says so: the list of
      # Docker does, and another file can take the place of the list of arx.
      for file in /etc/dnf/dnf.conf /etc/yum.repos.d/*.repo /etc/yum/repos.d/*.repo /etc/distro.repos.d/*.repo \
        /etc/dnf/repos.override.d/*.repo /usr/share/dnf5/repos*.d/*.repo; do
        if [ "$file" != /etc/yum.repos.d/docker-ce.repo ] && grep -qs -e download.docker.com -e '^\[docker-ce-stable\]' "$file"; then
          echo "$file has a repository of Docker that arx cannot check: remove it and run the installer again"
          return 1
        fi
      done
      docker_key "$docker_dnf_key" /etc/pki/rpm-gpg/docker.asc
      place 644 /etc/yum.repos.d/docker-ce.repo <<EOF
[docker-ce-stable]
name=Docker CE Stable - \$basearch
baseurl=$repository/\$releasever/\$basearch/stable
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/docker.asc
EOF
      dnf install -y $packages
      ;;
    *)
      echo "arx cannot install Docker Engine on $ID: install it and run the installer again"
      return 1
      ;;
  esac
}

# Keep the distribution's allowed origins and reboot policy.
enable_updates() {
  apt-get update
  DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends unattended-upgrades
  place 644 /etc/apt/apt.conf.d/90arx-updates <<'EOF'
APT::Periodic::Enable "1";
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF
  systemctl enable --now apt-daily.timer apt-daily-upgrade.timer
}

create_users() {
  for user in arx arx-proxy; do
    id -u "$user" >/dev/null 2>&1 ||
      useradd --system --user-group --no-create-home --home-dir "/var/lib/$user" --shell /usr/sbin/nologin "$user"
  done
}

# place MODE FILE writes its input to the file. The file moves to its place
# in one step, so a stop leaves no half file.
place() {
  cat >"$2.new"
  chmod "$1" "$2.new"
  mv -f "$2.new" "$2"
  # SELinux, on the family of Red Hat, needs the label of the folder.
  if command -v restorecon >/dev/null 2>&1; then
    restorecon "$2"
  fi
}

install_files() {
  # Set the minimum version first. If the binary write fails, a retry
  # with this release or a newer one can finish the update.
  if [ -f "$temporary/release.version" ]; then
    place 644 "$release_version" <"$temporary/release.version"
  fi
  place 755 "$binary" <"$temporary/$asset"
  # systemd keeps the port of arx: see write_socket. With ARX_ADDR, a setting
  # of 'systemctl edit arx', arx listens itself as before: systemd must not
  # keep a port that arx does not use. The reload reads the newest settings.
  requires=Requires=arx.socket
  systemctl daemon-reload
  case " $(systemctl show -p Environment --value arx)" in
    *[\ \"]ARX_ADDR=*) requires="" ;;
  esac
  write_unit | place 644 "$unit"
  write_socket | place 644 "$socket_unit"
  write_firewall | place 755 /usr/local/sbin/arx-firewall
  # The - starts Docker also when the script fails: the apps must not stay
  # offline for it. 'journalctl -u docker' shows the failure.
  mkdir -p /etc/systemd/system/docker.service.d
  place 644 /etc/systemd/system/docker.service.d/arx.conf <<'EOF'
# install.sh writes this file again on each update.
[Service]
ExecStartPre=-/usr/local/sbin/arx-firewall
EOF
  install_backups
  # arx writes the routes here, and the proxy can only read them.
  install -d -o arx -g arx-proxy -m 2750 "$routes"
  if [ -f "$temporary/$traefik" ]; then
    touch "$proxy_changed"
    tar -xzOf "$temporary/$traefik" traefik | place 755 "$proxy"
  fi
  if [ "$(cat "$proxy_unit" 2>/dev/null)" != "$(write_proxy_unit)" ]; then
    touch "$proxy_changed"
    write_proxy_unit | place 644 "$proxy_unit"
  fi
}

# The operator sets up a private password file before enabling this timer.
# Updates keep both the timer's enabled state and the optional copy hook.
install_backups() {
  place 644 /etc/systemd/system/arx-backup.timer <<'EOF'
[Unit]
Description=Daily arx configuration backup

[Timer]
OnCalendar=daily
Persistent=yes

[Install]
WantedBy=timers.target
EOF
  place 644 /etc/systemd/system/arx-backup.service <<'EOF'
[Unit]
Description=Back up the arx configuration
After=arx.service network-online.target
Wants=network-online.target

[Service]
Type=oneshot
TimeoutStartSec=1h
User=arx
Group=arx
UMask=0077
StateDirectory=arx-backups
StateDirectoryMode=0700
Environment=ARX_DB=/var/lib/arx/arx.db
Environment=ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass
ExecStart=/usr/local/bin/arx-backup
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ReadWritePaths=/var/lib/arx
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
EOF
  place 755 /usr/local/bin/arx-backup <<'EOF'
#!/bin/sh
set -eu
export LC_ALL=C
dir=/var/lib/arx-backups
stamp=$(date -u +%Y%m%dT%H%M%SZ)
archive="$dir/config-$stamp.age"
/usr/local/bin/arx backup "$archive"

# Keep this backup and the six most recent others, even if the clock moved
# back. Match only scheduled filenames, in timestamp order.
set --
for file in "$dir"/config-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z.age; do
  [ "$file" != "$archive" ] && [ -f "$file" ] && [ ! -L "$file" ] || continue
  set -- "$@" "$file"
  if [ "$#" -gt 6 ]; then
    rm "$1"
    shift
  fi
done

hook=/usr/local/bin/arx-backup-copy
if [ -e "$hook" ] || [ -L "$hook" ]; then
  "$hook" "$archive" >/dev/null 2>&1 || {
    echo "cannot copy $archive with $hook" >&2
    exit 1
  }
fi
EOF
}

write_unit() {
  cat <<EOF
# install.sh writes this file again on each update.
# Change the settings with 'systemctl edit arx'.
[Unit]
Description=arx
# After the proxy, which removes the routes of an arx that ended with the
# server: see ExecStartPre there.
After=network-online.target docker.service arx-proxy.service
Wants=network-online.target docker.service
$requires

[Service]
Type=notify
ExecStart=/usr/local/bin/arx
# The proxy sends the password of the admin to the address in this file. arx
# removes it at its end. systemd removes it when arx ends in another way,
# such as a kill or a server without memory.
ExecStopPost=/bin/rm -f $routes/dashboard.yml
Environment=ARX_DB=/var/lib/arx/arx.db
Environment=ARX_ROUTES=$routes
Environment=ARX_PUBLIC_IP=$public_ip
Environment=ARX_TRAEFIK_VERSION=$traefik_version
Restart=on-failure
RestartSec=5

# arx comes before the apps when they compete for CPU, disk or memory: the
# default weight is 100. When memory ends, Linux stops an app and not arx.
CPUWeight=1000
IOWeight=1000
MemorySwapMax=0
OOMScoreAdjust=-900

User=arx
Group=arx
# Only this service can use Docker. The user arx is not in the group.
SupplementaryGroups=docker
StateDirectory=arx
StateDirectoryMode=0700
UMask=0077

# arx can write only to its own folders and has no privilege. But access to
# Docker is the same as root: arx itself must protect it.
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ReadWritePaths=$routes
ProtectHome=yes
ProtectProc=invisible
ProtectClock=yes
ProtectHostname=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
PrivateTmp=yes
PrivateDevices=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources

[Install]
WantedBy=multi-user.target
EOF
}

# While arx does not run, another program of the server could take its port,
# and the proxy would send it the password of the admin. So systemd keeps the
# port: it opens the socket before arx starts, gives it to each new arx, and
# keeps it while arx starts again after a failure. A stop of arx frees the
# port: nothing needs the socket then.
write_socket() {
  cat <<'EOF'
# install.sh writes this file again on each update.
# Change the address with 'systemctl edit arx.socket'.
[Unit]
Description=Port of arx
StopWhenUnneeded=yes

[Socket]
ListenStream=127.0.0.1:8080
# After a stop of arx, the proxy follows the routes that went a moment
# later: 0.1 seconds, and up to 3.3 on a server with too much work. It sends
# the cookie of the admin to the port until then, so systemd keeps the port
# for this time, and accepts nothing there.
ExecStopPre=/bin/sleep 5
EOF
}

write_proxy_unit() {
  cat <<'EOF'
# install.sh writes this file again on each update.
# Change the settings with 'systemctl edit arx-proxy'.
[Unit]
Description=HTTPS proxy of arx (Traefik)
After=network-online.target
Wants=network-online.target

[Service]
Type=notify
Environment=ARX_ACME_URL=https://acme-v02.api.letsencrypt.org/directory
# The routes of an arx that ended with the server, such as without power,
# have the address of arx. They go before the proxy reads them: arx writes
# them again when it starts. Only root can do it: the proxy cannot write
# the folder.
ExecStartPre=+/bin/sh -c 'systemctl is-active --quiet arx || rm -f /var/lib/arx-routes/dashboard.yml'
# Port 80 answers Let's Encrypt and sends the visitors to port 443. A
# certificate for an address, and not for a domain, is always a short one.
# The proxy follows each change of the routes at once, and not 2 seconds
# after the change before: a route that arx removed must not stay.
ExecStart=/usr/local/bin/arx-proxy \
  --global.checknewversion=false \
  --global.sendanonymoususage=false \
  --log.nocolor=true \
  --providers.providersthrottleduration=0 \
  --providers.file.directory=/var/lib/arx-routes \
  --entrypoints.web.address=:80 \
  --entrypoints.web.http.redirections.entrypoint.to=websecure \
  --entrypoints.websecure.address=:443 \
  --certificatesresolvers.ip.acme.caserver=${ARX_ACME_URL} \
  --certificatesresolvers.ip.acme.storage=/var/lib/arx-proxy/acme.json \
  --certificatesresolvers.ip.acme.httpchallenge.entrypoint=web \
  --certificatesresolvers.ip.acme.profile=shortlived \
  --certificatesresolvers.ip.acme.certificatesduration=160 \
  --certificatesresolvers.domain.acme.caserver=${ARX_ACME_URL} \
  --certificatesresolvers.domain.acme.storage=/var/lib/arx-proxy/acme.json \
  --certificatesresolvers.domain.acme.httpchallenge.entrypoint=web
Restart=on-failure
RestartSec=5

# After arx and before the apps, which need the proxy too.
CPUWeight=500
IOWeight=500
OOMScoreAdjust=-500

User=arx-proxy
Group=arx-proxy
StateDirectory=arx-proxy
StateDirectoryMode=0700
UMask=0077

# The visitors talk to this service. It can only listen on the ports, read
# the routes and write its certificates: no Docker and no data of arx.
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
ProtectProc=invisible
ProtectClock=yes
ProtectHostname=yes
ProtectKernelLogs=yes
ProtectKernelModules=yes
ProtectKernelTunables=yes
ProtectControlGroups=yes
PrivateTmp=yes
PrivateDevices=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallFilter=~@privileged @resources

[Install]
WantedBy=multi-user.target
EOF
}

# The units have Type=notify: systemctl waits until they accept connections.
start_service() {
  systemctl daemon-reload
  systemctl enable "$1"
  systemctl "$2" "$1" || {
    # Not -u: it can lose the line of the helper of systemd that says why
    # the socket got no port. Only root writes the lines with UNIT here.
    log=$(journalctl -n 10 --no-pager -o cat _SYSTEMD_UNIT="$1.service" + _UID=0 UNIT="$1.service" UNIT="$1.socket")
    printf '%s\n' "$log"
    # The reason in plain words, when it is the port of the socket.
    address=$(printf '%s\n' "$log" | sed -n 's/.*Failed to create listening socket (\(.*\)): Address already in use.*/\1/p' | tail -n 1)
    if [ -n "$address" ] && systemctl is-failed --quiet "$1.socket"; then
      echo "Another program has the port of $1, $address. Find it with 'sudo ss -ltnp', stop it and run the installer again."
    fi
    return 1
  }
}

# An arx that listens itself has the port of ARX_ADDR: systemd frees the one
# that it kept for the arx from before. See install_files.
start_arx() {
  systemctl daemon-reload
  grep -q '^Requires=arx.socket$' "$unit" || systemctl stop arx.socket
  # The arx that runs has its port itself, such as an arx from before
  # arx.socket: the port is free for a moment at its end, and another program
  # of the server can take it. The proxy must send nothing there by then, so
  # the routes go first. A proxy from before this installer follows them up
  # to 2 seconds later by its own setting, and then it needs the same time
  # as for arx.socket: see write_socket.
  if systemctl is-active --quiet arx && ! systemctl is-active --quiet arx.socket; then
    rm -f "$routes/dashboard.yml"
    sleep 7
  fi
  start_service arx restart
}

# The apps are offline while the proxy restarts, so do it only when needed.
start_proxy() {
  if [ -f "$proxy_changed" ]; then
    start_service arx-proxy restart
    rm "$proxy_changed"
    touch "$temporary/proxy-restarted"
  else
    start_service arx-proxy start
  fi
}

# Do both: a reload of firewalld would remove the rules of Docker.
open_firewalld() {
  firewall-cmd --permanent --add-service=http --add-service=https
  firewall-cmd --add-service=http --add-service=https
}

open_ufw() {
  ufw allow 80/tcp
  ufw allow 443/tcp
}

# It connects to this server, because some networks do not let a server
# reach its own public address.
wait_for_https() {
  for attempt in $(seq 28); do
    curl -fsS -m 5 --noproxy '*' --connect-to "::127.0.0.1:" "https://$public_ip/healthz" 2>/dev/null && return
    # Only a new start makes Traefik try an expired certificate again at once.
    if [ "$attempt" -eq 10 ] && [ ! -f "$temporary/proxy-restarted" ]; then
      systemctl restart arx-proxy
    fi
    sleep 2
  done
  journalctl -u arx-proxy --no-pager -o cat | grep "Unable to obtain" | tail -n 1
  return 1
}

# The user arx runs the command, so that the service can write the database.
# The questions come from the terminal: the input of the script is the script.
# The user arx does not get the lock of the installer.
create_admin() {
  set -- runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db "$binary" admin
  if (: </dev/tty) 2>/dev/null; then
    "$@" --if-missing </dev/tty 9>&- && return
  else
    "$@" --if-missing </dev/null >/dev/null 2>&1 9>&- && return
  fi
  admin_command="sudo $*"
}

show_page_address() {
  if [ -n "$https" ]; then
    echo "  Open ${bold}https://$public_ip${reset}"
    echo
    echo "  If it does not open, allow ports 80 and 443 in the firewall of your"
    echo "  cloud provider."
    echo
    return
  fi
  if [ -n "$public_ip" ]; then
    echo "  https://$public_ip has no certificate yet. Let's Encrypt must reach this"
    echo "  server: allow ports 80 and 443 in the firewall of your cloud provider,"
    echo "  and run the installer again. If the address is wrong, put the correct one"
    echo "  before 'sh': ARX_PUBLIC_IP=203.0.113.10"
  else
    echo "  This server has no public IPv4 address, so arx has no HTTPS address yet."
  fi
  echo
  echo "  You can always open the page with SSH. On your computer, run:"
  echo
  echo "    ${bold}ssh -L 8080:127.0.0.1:8080 ${SUDO_USER:-root}@$(server_address)${reset}"
  echo
  echo "  Then open ${bold}http://127.0.0.1:8080${reset}"
  echo
}

# The address that this SSH session uses, or the first one of the server.
server_address() {
  address=$(echo "${SSH_CONNECTION:-}" | cut -d ' ' -f 3)
  [ -n "$address" ] || address=$(hostname -I 2>/dev/null | cut -d ' ' -f 1) || true
  echo "${address:-your-server}"
}

main() {
  set_style
  printf '\n  %sarx%s %sinstaller%s\n\n' "$bold$green" "$reset" "$dim" "$reset"

  [ -d /run/systemd/system ] || fail "arx needs a Linux server with systemd"
  [ "$(id -u)" -eq 0 ] || fail "run the installer as root: put 'sudo' before 'sh'"
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 traefik_sum=$traefik_amd64 ;;
    aarch64 | arm64) arch=arm64 traefik_sum=$traefik_arm64 ;;
    *) fail "arx has no release for $(uname -m)" ;;
  esac
  asset=arx-linux-$arch
  traefik=traefik_${traefik_version}_linux_$arch.tar.gz
  for tool in awk curl flock gzip sha256sum tar useradd; do
    command -v "$tool" >/dev/null 2>&1 || fail "the installer needs $tool"
  done
  # Serialize the version check and install. Background steps close fd 9.
  exec 9>/run/arx-install.lock
  flock -n 9 || fail "an arx installer is already running"
  case "${ARX_AUTO_UPDATES:-0}" in
    0) ;;
    1)
      ( . /etc/os-release; [ "$ID" = debian ] || [ "$ID" = ubuntu ] ) ||
        fail "ARX_AUTO_UPDATES needs Debian or Ubuntu"
      ;;
    *) fail "ARX_AUTO_UPDATES must be 0 or 1" ;;
  esac
  [ -z "${ARX_PUBLIC_IP:-}" ] || is_ipv4 "$ARX_PUBLIC_IP" || fail "ARX_PUBLIC_IP is not an IPv4 address"
  check_ports
  # Before the first change: the installer installs Docker Engine, and never
  # updates the one that the server already has.
  if command -v dockerd >/dev/null 2>&1; then check_docker; fi
  public_ip=$(find_public_ip)

  update=""
  if systemctl is-active --quiet arx; then update=1; fi

  job=""
  temporary=$(mktemp -d)
  trap clean_up EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM HUP

  step "Download arx" download_release
  step "Check the download" check_release
  if ! proxy_is_current; then
    step "Download the proxy, Traefik $traefik_version" download_proxy
  fi
  step "Set up Docker Engine" set_up_docker
  if [ "${ARX_AUTO_UPDATES:-0}" = 1 ]; then
    step "Enable unattended upgrades" enable_updates
  fi
  step "Create the users arx and arx-proxy" create_users
  step "Install the services" install_files
  if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
    step "Open ports 80 and 443 in firewalld" open_firewalld
  fi
  if command -v ufw >/dev/null 2>&1 && LC_ALL=C ufw status | grep -q "Status: active"; then
    step "Open ports 80 and 443 in ufw" open_ufw
  fi
  step "Start arx" start_arx
  step "Start the proxy" start_proxy
  https=""
  if [ -n "$public_ip" ]; then
    echo "    ${dim}The certificate is from Let's Encrypt. You accept its terms:"
    echo "    https://letsencrypt.org/repository/${reset}"
    try "Get the HTTPS certificate" wait_for_https
    [ "$status" -ne 0 ] || https=1
  fi
  admin_command=""
  create_admin

  if [ -n "$update" ]; then
    box "arx is up to date"
    echo "  Your data and your settings did not change."
    echo
  else
    box "arx is ready"
  fi
  show_page_address
  if [ -n "$admin_command" ]; then
    echo "  arx has no admin, so nobody can log in. Create it on this server:"
    echo
    echo "    ${bold}$admin_command${reset}"
    echo
  fi
}

# The last line starts everything: a download that stops halfway runs nothing.
main "$@"
