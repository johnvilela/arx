#!/bin/sh
# Install or update arx on a Linux server with systemd:
#
#   curl -fsSL https://raw.githubusercontent.com/johnvilela/arx/master/install.sh | sh
#
# The script downloads the newest release, checks it, and runs it as a
# service with its own user. It installs Docker Engine from the packages of
# Docker when the server does not have it. Run it again to update: it keeps the data in
# /var/lib/arx and the settings of 'systemctl edit arx'.
#
# Environment variables:
#   ARX_RELEASE_URL   Folder with the files of the release, for a mirror.
#
# Keep it POSIX: sh is dash on Debian and Ubuntu. The style is plain shell,
# so that root does not run one more download.
set -eu

release="${ARX_RELEASE_URL:-https://github.com/johnvilela/arx/releases/latest/download}"
binary=/usr/local/bin/arx
unit=/etc/systemd/system/arx.service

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

# step LABEL COMMAND... runs the command with a spinner. It shows the
# output of the command only when it fails.
step() {
  label=$1
  shift
  "$@" >"$temporary/log" 2>&1 </dev/null &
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
    exit 1
  fi
  printf '  %s%s%s %s\n' "$green" "$done_mark" "$reset" "$label"
}

clean_up() {
  [ -z "$job" ] || kill "$job" 2>/dev/null || true
  rm -rf "$temporary"
  [ -z "$terminal" ] || printf '\033[?25h'
}

# Only HTTPS, also after a redirect. file:// is for a local release.
download() {
  curl -fsSL --proto '=https,file' --proto-redir '=https' --tlsv1.2 --retry 3 --connect-timeout 15 "$1" -o "$2" || {
    echo "cannot download $1"
    return 1
  }
}

download_release() {
  download "$release/checksums.txt" "$temporary/checksums.txt"
  download "$release/$asset" "$temporary/$asset"
}

check_release() {
  cd "$temporary"
  grep " $asset\$" checksums.txt | sha256sum -c - || {
    echo "the checksum of $asset is wrong: nothing was installed"
    return 1
  }
}

set_up_docker() {
  if ! command -v dockerd; then
    install_docker
  fi
  systemctl enable --now docker
}

# The package manager checks the signature of each package.
install_docker() {
  if [ -e /snap/bin/docker ]; then
    echo "arx cannot use the Docker of snap: remove it with 'snap remove docker' and run the installer again"
    return 1
  fi
  packages="docker-ce docker-ce-cli containerd.io"
  . /etc/os-release
  # Docker calls AlmaLinux alma.
  repository="https://download.docker.com/linux/${ID%linux}"
  case "$ID" in
    debian | ubuntu)
      install -d -m 755 /etc/apt/keyrings
      download "$repository/gpg" /etc/apt/keyrings/docker.asc
      chmod 644 /etc/apt/keyrings/docker.asc
      echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] $repository $VERSION_CODENAME stable" \
        >/etc/apt/sources.list.d/docker.list
      apt-get update
      # A new server can hold the lock while it installs its first updates.
      DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends $packages
      ;;
    almalinux | centos | fedora | rhel | rocky)
      download "$repository/docker-ce.repo" /etc/yum.repos.d/docker-ce.repo
      dnf install -y $packages
      ;;
    *)
      echo "arx cannot install Docker Engine on $ID: install it and run the installer again"
      return 1
      ;;
  esac
}

create_user() {
  id -u arx >/dev/null 2>&1 ||
    useradd --system --user-group --no-create-home --home-dir /var/lib/arx --shell /usr/sbin/nologin arx
}

# Each file moves to its place in one step, so a stop leaves no half file.
install_files() {
  install -m 755 "$temporary/$asset" "$binary.new"
  mv -f "$binary.new" "$binary"
  write_unit >"$unit.new"
  chmod 644 "$unit.new"
  mv -f "$unit.new" "$unit"
  # SELinux, on the family of Red Hat, needs the label of the folder.
  if command -v restorecon >/dev/null 2>&1; then
    restorecon "$binary" "$unit"
  fi
}

write_unit() {
  cat <<'EOF'
# install.sh writes this file again on each update.
# Change the settings with 'systemctl edit arx'.
[Unit]
Description=arx
After=network-online.target docker.service
Wants=network-online.target docker.service

[Service]
Type=notify
ExecStart=/usr/local/bin/arx
Environment=ARX_DB=/var/lib/arx/arx.db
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

# arx can write only to its own folder and has no privilege. But access to
# Docker is the same as root: arx itself must protect it.
NoNewPrivileges=yes
CapabilityBoundingSet=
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

# The unit has Type=notify: systemctl waits until arx accepts connections.
start_service() {
  systemctl daemon-reload
  systemctl enable arx
  systemctl restart arx || {
    journalctl -u arx -n 10 --no-pager -o cat
    return 1
  }
}

# The user arx runs the command, so that the service can write the database.
# The questions come from the terminal: the input of the script is the script.
create_admin() {
  set -- runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db "$binary" admin
  if (: </dev/tty) 2>/dev/null; then
    "$@" --if-missing </dev/tty && return
  else
    "$@" --if-missing </dev/null >/dev/null 2>&1 && return
  fi
  admin_command="sudo $*"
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
    x86_64 | amd64) asset=arx-linux-amd64 ;;
    aarch64 | arm64) asset=arx-linux-arm64 ;;
    *) fail "arx has no release for $(uname -m)" ;;
  esac
  for tool in curl sha256sum useradd; do
    command -v "$tool" >/dev/null 2>&1 || fail "the installer needs $tool"
  done

  update=""
  if systemctl is-active --quiet arx; then update=1; fi

  job=""
  temporary=$(mktemp -d)
  trap clean_up EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM HUP

  step "Download arx" download_release
  step "Check the download" check_release
  step "Set up Docker Engine" set_up_docker
  step "Create the user arx" create_user
  step "Install the service" install_files
  step "Start arx" start_service
  admin_command=""
  create_admin

  if [ -n "$update" ]; then
    box "arx is up to date"
    echo "  Your data and your settings did not change."
    echo
  else
    box "arx is ready"
    echo "  Only this server can open the page. On your computer, run:"
    echo
    echo "    ${bold}ssh -L 8080:127.0.0.1:8080 ${SUDO_USER:-root}@$(server_address)${reset}"
    echo
    echo "  Then open ${bold}http://127.0.0.1:8080${reset}"
    echo
  fi
  if [ -n "$admin_command" ]; then
    echo "  arx has no admin, so nobody can log in. Create it on this server:"
    echo
    echo "    ${bold}$admin_command${reset}"
    echo
  fi
}

# The last line starts everything: a download that stops halfway runs nothing.
main "$@"
