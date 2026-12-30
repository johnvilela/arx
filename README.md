# arx

A light and safe way to deploy apps on your own Linux server.

Arx is at its start: today it serves a hello world page.

## Install

On a Linux server with systemd (x86-64 or ARM64), as root:

```sh
curl -fsSL https://raw.githubusercontent.com/johnvilela/arx/master/install.sh | sh
```

With another user, put `sudo` before `sh`. The installer adds [Docker Engine](https://docs.docker.com/engine/) from the packages of Docker when the server does not have it (Debian, Ubuntu, Fedora, RHEL, CentOS, Rocky Linux and AlmaLinux). On another distribution, install Docker Engine first.

Arx runs as the service `arx`, with its own user. It can use Docker, which is the same as root access to the server: protect your access to arx like your access to root. Only the server itself can open the page: the installer shows the SSH command to open it from your computer.

Run the same command again to update. It keeps your data in `/var/lib/arx` and the settings that you change with `systemctl edit arx`.

## Development

It needs Go 1.27.5 or newer, and Docker Engine.

```sh
make setup      # turn on the commit hook
make dev        # http://127.0.0.1:8080
make -j check   # all tests and checks
make prod       # build bin/arx
```

Push a tag, for example `v0.1.0`, to publish a release.

## Settings

| Variable   | Default          | Use                      |
| ---------- | ---------------- | ------------------------ |
| `ARX_ADDR` | `127.0.0.1:8080` | Address of the web page  |
| `ARX_DB`   | `arx.db`         | Path of the database file |
| `ARX_DOCKER_SOCKET` | `/var/run/docker.sock` | Socket of Docker Engine |
