# arx

A light and safe way to deploy apps on your own Linux server.

Arx is at its start: today it installs itself, with HTTPS and a login. It does not deploy apps yet.

## Install

On a Linux server with systemd (x86-64 or ARM64), as root:

```sh
curl -fsSL https://raw.githubusercontent.com/johnvilela/arx/master/install.sh | sh
```

With another user, put `sudo` before `sh`. The installer adds [Docker Engine](https://docs.docker.com/engine/) from the packages of Docker when the server does not have it (Debian, Ubuntu, Fedora, RHEL, CentOS, Rocky Linux and AlmaLinux). On another distribution, install Docker Engine first.

Arx runs as the service `arx`, with its own user. It can use Docker, which is the same as root access to the server: protect your access to arx like your access to root.

Run the install command again to update. It keeps your data in `/var/lib/arx` and the settings that you change with `systemctl edit arx` and `systemctl edit arx-proxy`.

### Open the dashboard

After the install, open `https://` and the IP address of the server, for example `https://203.0.113.10`. The certificate is from [Let's Encrypt](https://letsencrypt.org), and you accept its terms when you install arx.

- Ports 80 and 443 must be free on the server and open in the firewall of your cloud provider. The installer opens them in firewalld and ufw.
- To use your own domain, create a DNS record of type A that points to the server, then add the domain in the dashboard. The IP address continues to work.
- The address must be a public IPv4 address. If the installer finds a wrong one, or if the address changes later, run it again with yours before `sh`: `ARX_PUBLIC_IP=203.0.113.10 sh`. The next updates keep it.
- If HTTPS does not work, the installer shows an SSH command that opens the page from your computer.
- If a certificate expired, open the ports and run `sudo systemctl restart arx-proxy`.
- If HTTPS does not come back, for example after a full disk, the file of the certificates can be damaged. Get new ones with `sudo systemctl stop arx-proxy`, `sudo rm /var/lib/arx-proxy/acme.json` and `sudo systemctl start arx-proxy`.

[Traefik](https://traefik.io/traefik/) receives the visitors, as the service `arx-proxy`. It has its own user, and no access to Docker or to the data of arx. It uses about 120 MB of memory. An update of arx restarts it only when Traefik or its settings change.

### Admin

The installer asks for the email and the password of the admin. The password needs at least 8 characters, with a number, a lower case letter, an upper case letter and a symbol. To change the email or the password, or if you forget it, run this on the server. It also ends all sessions:

```sh
sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin
```

## Development

It needs Go 1.27.5 or newer, and Docker Engine.

```sh
make setup      # turn on the commit hook
make dev        # create the admin the first time, then http://127.0.0.1:8080
make -j check   # all tests and checks
make prod       # build bin/arx
```

### Test server

A container that works like a new VPS, with systemd, SSH and root. It changes nothing on your PC outside Docker and this folder, and uses at most 1 GB of memory and 2 CPUs.

```sh
make vps         # create or start it, and enter it with the arx of this folder
make vps-stop    # stop it and keep its data
make vps-reset   # delete it: the next 'make vps' starts from zero
```

Inside, run `curl -fsSL file:///arx/install.sh | sh`. Then open the `https://` address that `make vps` shows. Your browser warns about the certificate, because it is from [Pebble](https://github.com/letsencrypt/pebble), a local copy of Let's Encrypt. While the session is open, the page is also at http://127.0.0.1:8080 on your PC; use `VPS_PORT=8081 make vps` for another port. It shares the kernel of your PC, so test a kernel or a firewall on a real VPS.

Push a tag, for example `v0.1.0`, to publish a release.

## Settings

| Variable   | Default          | Use                      |
| ---------- | ---------------- | ------------------------ |
| `ARX_ADDR` | `127.0.0.1:8080` | Address of the web page  |
| `ARX_DB`   | `arx.db`         | Path of the database file |
| `ARX_DOCKER_SOCKET` | `/var/run/docker.sock` | Socket of Docker Engine |
| `ARX_ROUTES` | | Folder of the routes for Traefik. Without it, the page has no domain section |
| `ARX_PUBLIC_IP` | | Public IPv4 address of the server, for `https://IP` |
