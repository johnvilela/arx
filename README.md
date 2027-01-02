# arx

A light and safe way to deploy apps on your own Linux server.

Arx groups services into projects and deploys them to one Docker host. The dashboard has HTTPS and a single admin login.

## Install

Use a Linux server with systemd (x86-64 or ARM64). For a local build, run `make release` in a trusted checkout. Copy `install.sh` and the complete `dist` folder to a private directory on the server. As root, run the following command from that directory.

```sh
ARX_RELEASE_URL="file://$PWD/dist" sh ./install.sh
```

### Signed releases

For a published release, obtain the maintainer's PEM public key through a trusted channel. Install it as `/etc/arx/release.pub`, owned by root and writable only by root. Install OpenSSL and curl. Run the following as root with the version you want in place of the example.

```sh
(
  set -eu
  version=v0.1.0
  url="https://github.com/johnvilela/arx/releases/download/$version"
  dir=$(mktemp -d)
  trap 'rm -rf "$dir"' EXIT
  for file in install.sh install.sh.sig; do
    curl -q -fsSL --proto '=https' --tlsv1.2 "$url/$file" -o "$dir/$file"
  done
  openssl dgst -sha256 -verify /etc/arx/release.pub -signature "$dir/install.sh.sig" "$dir/install.sh"
  test "$(sed -n '2p' "$dir/install.sh")" = "# arx $version" || { echo "install.sh is not $version" >&2; exit 1; }
  ARX_VERSION="$version" sh "$dir/install.sh"
)
```

The installer verifies the signed checksum list and checks the binary against it. It rejects a different version from the one requested. Without `ARX_VERSION`, it requests the latest release. Use `ARX_RELEASE_URL` for an HTTPS mirror, or `file:///` and an absolute path for a folder on the server. Only trusted local builds can use an unsigned checksum list.

Before replacing the binary, the installer records the signed version in `/etc/arx/release.version` and rejects older signed versions on subsequent runs. If an update stops after this step, run it again with the same version or a newer one. A server has no record before its first signed install, so always set `ARX_VERSION` there: without it, a mirror can give an older signed release. To go back to an older release on purpose, delete `/etc/arx/release.version` first.

### Server setup

The installer adds [Docker Engine](https://docs.docker.com/engine/) from the packages of Docker when the server does not have it (Debian, Ubuntu, Fedora, RHEL, CentOS, Rocky Linux and AlmaLinux). On another distribution, install Docker Engine, the Compose and Buildx plugins, and Git first.

A Docker Engine that the server already has must be 28.3.3 or newer: an older one lets other hosts of the same network segment reach the ports of the apps, which arx publishes only on `127.0.0.1`. The installer stops on an older one before it changes the server: update Docker Engine, then run the installer again. When Docker Engine becomes older later, for example after a downgrade, arx still runs and deploys, and its home page shows a warning.

Arx runs as the service `arx`, with its own user. It can use Docker, which is the same as root access to the server: protect your access to arx like your access to root.

Use the server only for arx and its apps: give no account to another person, and run no other program there. The proxy sends the visitors to ports on `127.0.0.1`, and such a port belongs to the first program that takes it. A program of another user could take a port while it is free, and get the password of the admin or the visitors of an app. Arx closes the ways that it can:

- systemd keeps the port of arx, as the unit `arx.socket`, from the start of the server until you stop arx, also while arx starts again after a failure.
- When arx ends in any way, the routes of the dashboard go. The proxy follows them a moment later, in 0.1 seconds on a calm server. So after a stop of arx, systemd keeps the port 5 seconds more and reads nothing there.
- When a job leaves an app without a running container, the domain of the app goes: see [Public domains](#public-domains).

It cannot close all of them. The port of an app is free for a moment in each deployment, and a program of another user can take it then and make the deployment fail. And the 5 seconds after a stop of arx are a margin, not a proof: in tests with far too much work for the server, the proxy needed up to 3.3 seconds. If it ever needs more than 5, a program that waits for the port gets a request of the dashboard.

Run the install command again to update. It keeps your data in `/var/lib/arx` and the settings that you change with `systemctl edit arx`, `systemctl edit arx.socket` and `systemctl edit arx-proxy`. On a server where arx has its port itself, such as an arx from before `arx.socket`, the update removes the routes of the dashboard and waits 7 seconds before it starts arx again. If another program takes the port of arx in that moment, it gets no request, and the installer tells you how to find it.

Before an update changes the schema of the database, arx saves a copy of the database next to it, which only arx can read (default on the VPS is `/var/lib/arx/arx.db.before-update`). The next such update replaces the copy. Until then the copy keeps, next to the key file that opens them, the encrypted secrets that you delete later: a webhook secret, the variables of a service, the key of a GitHub App. A stop of arx during the copy can leave a part of it, with `.new` at the end of the name. When the update works, you can delete the two files.

An older arx does not start with the database of a newer one: it tells that the database is from a newer arx. Only in this case, after a failed update, go back to the copy:

1. Run `sudo systemctl stop arx`.
2. In `/var/lib/arx`, delete `arx.db-wal` and `arx.db-shm` if they exist, and move `arx.db.before-update` to `arx.db`. You lose the changes from after the update.
3. Set the password again with [the command of the admin](#admin). The copy has the password from before the update, and the sessions that ended after it are valid again until they expire: the command ends them.
4. Run `sudo systemctl start arx`.

### Optional system updates

On Debian and Ubuntu, set `ARX_AUTO_UPDATES=1` in the environment of the verified installer to enable daily package lists and unattended upgrades. This installs `unattended-upgrades`, writes `/etc/apt/apt.conf.d/90arx-updates` and starts the two APT timers. Omit the setting or use `0` to leave the current policy unchanged. Other distributions need their own update setup.

Review the allowed origins and restart policy with `sudo unattended-upgrade --dry-run --debug`. Arx keeps the system's rules for package sources and reboots. Check Docker packages separately. Schedule restarts after kernel updates. Update Arx and Traefik together with the verified installer. The dashboard compares the version of Traefik recorded by that installer with the version expected by the Arx build. It does not check the internet for new releases.

### Open the dashboard

After the install, open `https://` and the IP address of the server, for example `https://203.0.113.10`. The certificate is from [Let's Encrypt](https://letsencrypt.org), and you accept its terms when you install arx.

- Ports 80 and 443 must be free on the server and open in the firewall of your cloud provider. The installer opens them in firewalld and ufw.
- To use your own domain, create a DNS record of type A that points to the server, then add the domain in the dashboard. The IP address continues to work.
- The address must be a public IPv4 address. If the installer finds a wrong one, or if the address changes later, run it again with yours before `sh`: `ARX_PUBLIC_IP=203.0.113.10 sh`. The next updates keep it.
- If HTTPS does not work, the installer shows an SSH command that opens the page from your computer.
- If a certificate expired, open the ports and run `sudo systemctl restart arx-proxy`.
- If HTTPS does not come back, for example after a full disk, the file of the certificates can be damaged. Get new ones with `sudo systemctl stop arx-proxy`, `sudo rm /var/lib/arx-proxy/acme.json` and `sudo systemctl start arx-proxy`.

[Traefik](https://traefik.io/traefik/) receives the visitors, as the service `arx-proxy`. It has its own user, and no access to Docker or to the data of arx. It uses about 120 MB of memory. An update of arx restarts it only when Traefik or its settings change.

### Port of arx

Arx listens on `127.0.0.1:8080`, and the proxy sends the visitors of the dashboard there. systemd opens the port and gives it to arx. For another port, run `sudo systemctl edit arx.socket` and write these lines. The empty value removes the port from before.

```ini
[Socket]
ListenStream=
ListenStream=127.0.0.1:9090
```

Then run `sudo systemctl restart arx.socket arx`.

The setting `ARX_ADDR` continues to work, but it is less safe: arx then opens the port itself, and systemd does not keep it. When arx ends without a stop, such as after a kill, the port is free until arx starts again, and only the removal of the routes keeps the proxy away from it. At a stop or a restart, arx removes the routes and keeps the port 5 seconds more.

Write `ARX_ADDR` only as an `Environment=` line of `systemctl edit arx`, and run the installer again after you add or remove it: it turns `arx.socket` off or on. The installer does not see `ARX_ADDR` in another place, such as a file of `EnvironmentFile=`. Arx does not start with `ARX_ADDR` and the socket of systemd together: its message in `journalctl -u arx` tells what to change.

### Admin

The installer asks for the email and the password of the admin. New passwords need at least 15 characters. You can use a passphrase with spaces. Arx rejects some common passwords. Existing passwords still work after an update. To change the email or the password, or if you forget it, run this on the server. It also ends all sessions:

```sh
sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin
```

After 5 wrong logins in 15 minutes, arx refuses the logins from that address until the oldest of the 5 is 15 minutes old. For all addresses together, arx checks at most 20 passwords in one minute, and at most 8 logins wait for their turn. Every other login gets the answer "Too many logins" at once. A part of these limits, 5 passwords and 2 places, is only for the addresses of your correct logins of the last 30 days and for the SSH tunnel. The other addresses have 15 passwords a minute together.

This has a cost. During a flood of wrong logins, and 15 a minute are a flood, an admin on an address with no correct login in the last 30 days gets "Too many logins". The way in is the SSH tunnel that the installer shows, which always has its part: run `ssh -L 8080:127.0.0.1:8080 USER@SERVER` on your computer and open `http://127.0.0.1:8080`. After the update that adds these limits, and after a new email or password, arx knows no address until the next correct login. The 15 passwords a minute are a decision of 2027-01-01 and the number to review if admins get "Too many logins" from a new address in normal use: a higher number makes it cost an attacker more to keep an admin out, and it protects the CPU of a small VPS less.

Arx records the logins and the dangerous changes in the journal of systemd: read it with `sudo journalctl -u arx`. It has a line, with the address of the visitor, for each login whose password arx checked, each block of an address, each logout, each change of the domain, each connection or disconnection of GitHub, each new or changed service, each new webhook secret, and each deletion of a project, a service or a webhook. A deployment, a stop and a start make no line: they are in the history of the service. A visitor through the SSH tunnel has the name `local` in the place of an address, here and on the home page. The line of a good login tells when it is the first one that arx knows: the admin is new, or the command above changed it. The same line also comes one time after the update to the first version with this record, with no change of the admin: arx had no logins to compare then. With a [second factor](#second-factor), the line of a wrong login tells when the password was correct and the code was wrong, missing or used before, and arx writes one line when the fifth wrong code closes the login and one for each correct login that it refuses while the login is closed: if these logins were not yours, somebody knows your password. The logins that arx refuses without a check of the password, and the webhooks that it refuses, are only a count for each minute: arx writes it with its next line, or when it stops. The record holds no secret: no password, no email of the login form, no code of the second factor, no token, no session and no webhook secret. The home page shows the last good login from each address in the last 30 days, and the wrong logins of the last 15 minutes.

### Second factor

The login can ask for a second factor: a code of 6 digits from an authenticator app (TOTP), such as Aegis, 2FAS or Google Authenticator. It is off until you turn it on. Only a command on the server turns it on and off, never the dashboard: a stolen session cannot turn it off.

```sh
sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin second-factor on
```

The command shows a secret, one time only, as text and as an `otpauth://` link. Type the text in the app, or give the link to a tool that draws a QR code on your own computer. Give it to no web site: who has the secret makes your codes. Then type the code that the app shows. The second factor starts only with a correct code, so a typing error does not keep you out. From then on, the login asks for the email, the password and a code. The command ends all sessions and makes arx forget the addresses of your good logins. A login that arx checks at the moment when the second factor changes, on or off, opens no session: try it again. Arx keeps the secret encrypted with the key file, and the [configuration backup](#platform-configuration) has it. Run the command again for a new secret: the old one stops working.

The codes depend on the time. The clock of the server and the clock of the phone must be correct: arx accepts the code of this moment, the one of 30 seconds before and the one of 30 seconds after. Check the clock of the server with `timedatectl`. A code works one time: for a second login, wait for the next code.

The clock of the server must not go back. Arx refuses every code that is not newer than the last one of a login. So after the clock went back, no code works until the clock passes the time of your last login. To log in before that, turn the second factor on again.

If you lose the phone, turn the second factor off on the server, log in with the password, and turn it on again with the new phone. There are no recovery codes: the access to the server is the recovery.

```sh
sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin second-factor off
```

A person who knows your password can try codes from many addresses. So 5 wrong codes close the login, for all addresses together. Arx then accepts no code until you set a new password on the server with [the command of the admin](#admin), or until 24 hours after the first of the 5 wrong codes. The next wrong code after these 24 hours is the first of the next 5.

A wrong code counts only when it is a guess: the correct password with 6 digits that are the code of no moment near now. These logins do not count:

- A wrong password, with any code: a stranger cannot close your login.
- No code, or a code that is not 6 digits.
- A code that a login used before, or an older one. After the clock of the server went back, every code is one of these.

Arx refuses them with the same answer as a wrong password, and they count for the limit of the address. A good login does not start the count again. `arx restore` keeps the count, and a login that was closed in the backup is closed on the restored server: a restore gives no new guesses.

Only a login with the correct password and a correct code gets a page that says that the login is closed. Every other login gets the same answer as before, so nobody learns from it that a password is correct. If the wrong codes were not yours, somebody knows your password, and the new password keeps that person out. If they were yours, you can also wait, or turn the second factor on again.

## Projects and services

Open **Projects**, create a project and choose **New service**. Save the settings: arx opens the page of the new service. Later, choose the name of a service in the list to open its page. Each service has its own page with its state, its history, its webhook, its settings and its deletion. The state shows the result of the last deployment, stop or start, or a saved edit that waits for a deployment (Changed). Next to it, the page shows what Docker says about each container at this moment: see [Monitoring](#monitoring).

**Deploy** adds a job to a queue. Arx runs the jobs in the background, one at a time, in the order of arrival. A second click while a deployment waits adds no second job. The page of a job shows the output of Docker while the job runs, also without JavaScript. You can close the page: the job continues. **Cancel** stops a job that waits, or a deployment that runs. The button is on the page of the job, and on the page of the service. A start, a stop or a restart that already runs has no button: Docker ends it. A job that runs when arx stops fails, and the last line of its output says so: deploy again. A job that waits runs when arx starts again.

A deployment has 10 minutes for the download, the build and the start: arx stops a longer one, and the output says so. After the build, the containers have 90 seconds to start. Arx then checks that they stay up: see [Health checks](#health-checks).

**Stop**, **Start** and **Restart** are jobs of the same queue. They use the containers of the last deployment, with the settings of that deployment: only **Deploy** uses new settings. A service has these buttons after its first deployment. A stop sets the state Stopped, and a start or a restart sets Deployed. A service that is Changed or Failed keeps this state until the next deployment. Each of them has 1 minute: arx then waits no longer, the job fails and the output says so. Docker can still end what it began, so the state of the service is then Failed. It is Failed too when arx stops in the middle of one of them. Deploy again: this repairs the state.

**Logs** opens a page with the last 200 lines of each container of the service, then the new lines while the page stays open, also without JavaScript. Each line has its time in UTC. The logs are in Docker, not in arx: they go away with the containers. Docker uses its `local` log driver, rotates each container’s log at 10 MB and keeps three files. Deploy existing services again to apply these limits. The logs show what the app prints. Each open page of logs uses about 64 MB of the memory of the server, for the Docker program that reads the logs. So at most two pages can follow logs at the same time. A page of logs or of a job ends when the browser takes none of its text for 30 seconds, and a page of logs also ends after 30 minutes: open it again.

When arx cannot write to its database, for example on a full disk, the dashboard stays and the jobs wait. The log of arx has the reason. Make room, then choose **Cancel** or **Deploy**: arx tries again. A job whose end arx could not save shows as failed, with this reason in the last line of its output, and so does the service of a start, a stop or a restart.

The history of a service keeps its last 20 jobs. Arx keeps the output of each job, at most the first 4 MiB that Docker prints, in a folder next to the database (default on the VPS is `/var/lib/arx/arx.db.logs`) that only arx can read. Arx does not write the values of the variables there, but the output shows what a build prints. The files are plain text: arx takes out the colors and the other control sequences, so a terminal that shows a file obeys nothing in it.

Cancel the jobs of a service before deleting it: a service with a job that waits or runs stays. Deleting a service also removes its history. When Docker refuses the deletion, the service stays in the state **Deleting**: it takes no job and no change of its settings. Check that Docker runs, then delete the service again. A webhook on GitHub or GitLab that calls the service stays there: remove it there. Remove all services before deleting a project.

Each container runs with `no-new-privileges`, at most 512 processes, and without the capabilities `NET_RAW` and `MKNOD`. An app cannot open raw sockets or create device files, also as root; `ping` still works. Deploy existing services again to apply this.

Use only sources you trust. The deployed code can read its variables, mounted data and network. Arx supports three sources.

- **Docker image** pulls a public Docker Hub or GHCR image on deployment. Use a digest to pin a version.
- **Git + Dockerfile** builds an HTTPS repository on github.com or gitlab.com: a public one, or a private one on GitHub that the GitHub App of arx can read (see [Private repositories](#private-repositories)). Supply the repository URL without credentials. Put the Dockerfile at the repository root. Enter a **Branch** to build it, or leave it blank for the default branch. **Deploy on push** deploys the service after a push to this branch on GitHub: see [Deploy on push](#deploy-on-push). A repository has some limits: see [Git repositories](#git-repositories).
- **Docker Compose** accepts a small YAML subset with 1–16 image services. Use two spaces per level, with no extra keys, comments or blank lines. Arx builds its own Compose configuration. It rejects privileged settings, host mounts and a `build`: a stack has only images.

```yaml
services:
  app:
    image: nginx:alpine
  cache:
    image: redis:alpine
```

The following settings apply to the only container or to `app` in a stack.

- **Variables** use one `KEY=value` per line. Blank keeps existing values. A new list replaces all values. A single `-` clears them. A value can use the address or a variable of another service of the project: see [References in variables](#references-in-variables). Arx encrypts values in SQLite. Docker administrators can inspect the running container's environment. Use [a platform backup](#backups-and-recovery) to protect the database and its separate key file (default on the VPS is `/var/lib/arx/arx.db.key`). Keep the key private with mode 0600.
- **Volumes** use one `name:/container/path` per line. Renaming or redeploying a service preserves its named volumes. Deleting a service removes its containers and its stack network but leaves volumes in Docker. A new service gets its own volumes. See [volume backup and restore](#named-volumes).
- **Port** accepts one TCP mapping such as `8081:80`. This binds port 8081 on the server's loopback address only. To open the app to visitors, add a public domain: see [Public domains](#public-domains). Without one, use an SSH tunnel. Each service needs its own host port. After a change of the port, the old port stays with the service until its next deployment that ends well: its containers have the old port until then. Arx refuses its own port (8080, or the one that you set: see [Port of arx](#port-of-arx)) and the ports below 1024: an app on the port of arx would get the password of the admin from the proxy.
- **Public domain** and **Health check path** are optional, and both need a port: see [Public domains](#public-domains) and [Health checks](#health-checks).
- **Limits** accept a number of CPU cores, such as `0.5` or `2`, and an amount of memory in MB, from 6. New service forms start at 256 MB. Blank means no limit. For a stack with multiple containers and no `app`, clear the memory limit. Sidecars have no limit. Docker refuses more cores than the server has. The container gets no swap past the memory limit: the kernel stops an app that needs more.

## Project networks

**After an upgrade**, deploy each service again to join the project network. Two services cannot have the same host port any more: arx refuses an edit or a deployment of such a service until you change one of the ports. Two services of one project cannot have names that give the same address, such as `My DB` and `my-db`: arx refuses an edit or a deployment of such a service until you rename one of them. The browser must log in again one time. All main containers in one project can then reach each other on every listening port. Group only services that trust one another. Keep database authentication on. Use separate projects for different trust boundaries.

For example, a service named `My DB` is available at `my-db.internal` on its container port. No host port is necessary. Arx converts names to lowercase, replaces groups of punctuation and spaces with one hyphen, and uses up to 63 characters. Two services in a project cannot use the same address. After a rename, deploy the service again to release its old address.

In a Compose stack, only `app` joins the project network. The sidecars stay on the stack network. A stack with multiple containers and no `app` stays private to that stack. Deleting the last service keeps the project network until you delete the project. If the network is missing, deploy again to create it.

### Metadata service of the cloud

Many clouds give each server a metadata service at `169.254.169.254`, sometimes with passwords or tokens of the server. The installer blocks it for the apps and for the `RUN` steps of a build: they cannot reach `169.254.0.0/16`, except for DNS on port 53, or `fd00:ec2::254`. The server itself still can. A script adds the rules before each start of Docker: see them with `sudo iptables -S DOCKER-USER` and `sudo ip6tables -S DOCKER-USER`. When they are missing, `sudo journalctl -u docker` tells why, because Docker starts also without them; `sudo /usr/local/sbin/arx-firewall` adds them again. If an app really needs the service, run `sudo systemctl edit docker`, add these lines with the subnet of the network of the app, and run `sudo systemctl restart docker`, which stops the apps for a moment:

```ini
[Service]
ExecStartPre=-/usr/sbin/iptables -w 10 -I DOCKER-USER -s 172.20.0.0/16 -d 169.254.169.254 -j RETURN
```

`ADD <url>` in a Dockerfile runs in the Docker daemon, and no rule covers it: it still reaches the metadata service, so build only code that you trust.

### Servers without local builds

Docker can still contact local services and cloud metadata when it downloads a file or authenticates with a registry during a build. On a server that must avoid this risk, build elsewhere and deploy trusted images. Run `sudo systemctl edit arx` and add the following lines.

```ini
[Service]
Environment=ARX_BUILD_POLICY=images
```

Run `sudo systemctl restart arx`. All Git deployment jobs, including automatic deployments, now fail before cloning. Existing containers keep running. Docker image and image-only Compose deployments still work. An unset policy or the exact value `trusted` permits local builds for trusted sources. Any other value blocks them.

## References in variables

A variable can take the address or a variable of another service of the same project. Arx puts the values in when it deploys:

- `$docker.db` gives the address of the service `db` on the project network: `db.internal`.
- `$docker.db.POSTGRES_PASSWORD` gives the value of that variable of the service `db`.
- `$docker.custom_db_url` is the short form. It works for a key with an underscore that exactly one other service of the project has, whatever the name of that service.
- `$$docker.` gives the text `$docker.` itself.

The name of the service is its address without `.internal`: see [Project networks](#project-networks). For example, an app next to a service `db` can have:

```
DATABASE_URL=postgres://app:$docker.db.POSTGRES_PASSWORD@$docker.db:5432/app
```

Or the service `db` has `DATABASE_URL` with its full address, and the app has `DATABASE_URL=$docker.DATABASE_URL`.

A referenced value can have references too. One pair of double quotes around a whole value with a reference goes away, as in a `.env` file. The values with all references together can have 64 KiB.

To change a password, change it in one service and deploy the services that use it. The page of a service says when a value that it uses changed after its last deployment, or when arx no longer finds it: the service runs with the old value until you deploy it again. A deployment fails before Docker starts when a reference has no value, and the output says which variable.

A reference never leaves its project, and a page never shows a value. A variable that had the text `$docker.` before the update that added references stays as it is until you save the variables again.

## Public domains

A service with a **Port** can have a **Public HTTPS domain**, such as `app.example.com`. The same proxy that serves the dashboard then sends the visitors of this domain to the port of the service, with a certificate from Let's Encrypt.

1. Create a DNS record of type A for the domain that points to the server. Arx refuses a domain that has no address.
2. Enter the port and the domain in the settings of the service, and save.
3. Deploy. The domain answers some seconds after the deployment ends: the proxy first gets the certificate. When the proxy gets no certificate, such as with a DNS record that points to another server, correct the cause and deploy or restart the service: the proxy then asks again.

The page of the service shows if the domain is public. The rules:

- The domain becomes public after a deployment, a start or a restart that ends well, when the settings are the deployed ones.
- It stays public during a later deployment, and after a job that fails while the app still runs: the visitors get the containers that Docker has.
- A deployment, a start or a restart that fails and leaves the app without a running container takes the domain away. The port of the app is free then, and another program on the server could take it and answer the visitors. The output of the job says so. When Docker says that the address is already in use, another program has the port: find it with `sudo ss -ltnp`. The next deployment that ends well gives the domain back.
- **Stop** and the deletion of the service take the domain away first. So does a save that changes the domain or the port: the domain is then off until the next deployment. When Docker then fails, the domain stays off too: after a stop that failed, deploy the service again, and after a deletion that failed, delete it again.
- One domain is for one service. A domain that a service had cannot become the domain of the dashboard later, and a domain that the dashboard had cannot go to a service: a browser keeps data of the old use, such as the session of the admin. Use another name.
- When the dashboard leaves a domain, arx ends the other sessions.

The app gets plain HTTP from the proxy on its port, and the proxy tells it the address of the visitor in `X-Forwarded-For`. The proxy sends visitors of port 80 to HTTPS.

An app on a domain next to the domain of the dashboard, such as `app.example.com` and `arx.example.com`, cannot read the session of the admin, but it can end it. Arx answers a page of another site only when a person opens the dashboard in a tab, such as with a link: a page of the app cannot load the dashboard in the background. For a strong separation, open the dashboard by its IP address, or give it a domain of its own.

The routes of the services stay in the proxy while arx is down or starts again, so the apps stay public. Arx changes the routes only when it runs with the proxy (`ARX_ROUTES`), as the installer sets it up.

## Health checks

Each deployment ends with a check of the containers that Docker started:

- No container can restart in its first 5 seconds. An app that stops at once fails the deployment, and the output names the container.
- A container whose image has a `HEALTHCHECK` must be healthy.
- With a **Health check path**, such as `/ready`, arx asks the app at this path on the port of the service, one time each second for at most 30 seconds. An answer from 200 to 299 passes. Arx follows no redirect and reads no body. The path starts with `/` and has no query.

A deployment that fails this check has the state Failed. Arx checks only at the deployment: it asks nothing while the server is at rest.

## Monitoring

The list of the projects shows the state of each container of a service: Running, Exited or Restarting, and the health when the image has a `HEALTHCHECK`. The page of a service also shows the memory and the CPU of each running container. 100% CPU is one core that works all the time. The first value of the CPU comes after some seconds, because it needs two measures.

These pages get new values every 5 seconds while they are open in a visible tab. Arx asks Docker only then. **Unknown** means that Docker gave no answer, and **No container** means that Docker has no container of the service: deploy it again.

## Git repositories

Arx gets the code of a repository, public or private, with Git on the server, without its submodules and without following a redirect, and Docker then builds the folder. Docker never gets the address of a repository: it would get the code, with the submodules, in the network of the server. This is only about the code: the build itself still downloads in the network of the server. `ADD <url>` in a Dockerfile reaches the services that only the server reaches. During the build, the code is on the disk in a folder that only arx can read, next to the output of the jobs (default on the VPS is `/var/lib/arx/arx.db.logs/source`). Arx removes it at the end of the build, also when the build fails, and when arx starts after a crash.

A repository has these limits:

- Arx does not get its submodules.
- At the top of the repository, `Dockerfile`, `.dockerignore` and each name that starts with `Dockerfile` must not be a link: the Docker CLI can follow a link to a file of the server. A folder with such a name is no problem.
- The top of the repository must have no file `Dockerfile.rego`: Docker would run it on the server, as a policy of the build.
- The top of the repository must have no file or link with the name `HEAD`: Git would take the code for a repository of its own, and obey the settings in it. A folder with this name is no problem.
- Arx follows no redirect. After a new name of the repository, the deployment fails and says so: enter the new address in the service.
- Files of Git LFS stay pointers: arx does not download them.

## Connect GitHub

Arx uses a GitHub App of your own. GitHub makes it for you, and only its owner can install it. The App reads the code of the repositories that you choose, also the private ones, and GitHub tells arx about each push to them. The App asks for the permissions **Contents**: read-only and **Metadata**: read-only and for the event **Push**: it can change nothing.

1. Open arx at its public HTTPS address: GitHub sends you back to the address where you start. On the home page, in the part **GitHub**, choose **Connect a GitHub App**.
2. For the repositories of an organization, enter the name of the organization and choose **Use**: the App must belong to it. Leave it empty for the repositories of your own account.
3. Choose **Create the App on GitHub**. GitHub shows the name of the App: confirm it there.
4. GitHub sends you back to arx. Arx gets the key of the App and its webhook secret from GitHub, one time. It encrypts them in SQLite with the same key file as the variables, and never shows them.
5. On the home page, choose **Choose the repositories on GitHub** and install the App on the repositories that arx can use.

Arx takes an App only from a connection that you started in the same session of the browser, in the last hour, and one time. It refuses an App without a webhook secret. When GitHub gives arx no answer in step 4, the page says so: choose **Try again**, in the same hour. When a connection fails in another way after step 3, delete the new App on GitHub: arx does not use it.

The part **GitHub** shows the App, its owner and the address where GitHub sends each push. It is the public IP address of the server, or the domain when the server has no public IP address. When this address changes, or when GitHub did not confirm it, the page says so: choose **Send the address to GitHub**.

**Disconnect** deletes the key and the webhook secret from arx, and their encrypted bytes from the files of the database. A backup from before the disconnect still has them, encrypted, and so does [the copy that an update saved](#install) before the disconnect, until you delete it: only the key file opens them. Deployments from private repositories and on push with the App stop. The App stays on GitHub and its key still works there: arx shows the link to delete it.

## Private repositories

Arx builds a private repository of GitHub when the GitHub App of arx is installed on it (see [Connect GitHub](#connect-github)). For each deployment, arx asks GitHub for a token that can only read this one repository and that ends after 1 hour. Only Git has the token, when it gets the code (see [Git repositories](#git-repositories)). It is not in the build: the Dockerfile of the repository cannot read it. It is not in the image, in the output of the job or in the list of the processes of the server.

When arx has no App, or when the App is not installed on a repository, arx builds the repository as a public one. A private repository then fails, and the output tells you what to do: connect an App, or choose the repository in the App. When GitHub refuses the key of the App, for example after you deleted the App on GitHub, the output tells you to disconnect it.

## Deploy on push

A push can deploy a service without a click, in two ways. Both deploy only the branch of the service, or the default branch of the repository when the service has no branch. Arx does nothing for another branch, a tag, a deleted branch or another event.

The first deployment of a service is yours: before it, a push or a webhook deploys nothing, so you have the time to set the variables and the limits. A push or a webhook also does not start a service that you stopped, until you start or deploy it again. This holds after a stop that failed too, also when the service still runs: Docker can end such a stop later. A deployment of yours that fails counts as a deployment: push the correction, and arx deploys it. A start or a restart that fails does not count, and a job that you cancel does not count. The answer of arx tells the reason.

A deployment builds the newest commit of the branch at the time it runs. The history shows the commit of the push that asked for it: after other pushes, the deployment can build a newer one. Requests while a deployment waits add no second job.

### GitHub App

Connect the GitHub App first (see [Connect GitHub](#connect-github)) and install it on the repository. GitHub then tells arx about each push to the repositories of the App, at `/hooks/github`. Arx deploys every Git service that builds this repository from github.com, when **Deploy on push** is on in its settings. A new service has it on. A service that is older than this setting has it off: turn it on in its settings.

Arx accepts these events only with the signature of GitHub (`X-Hub-Signature-256`), made with the webhook secret of the App. A token does not work here.

### Webhook of a service

For GitLab, a script or a CI job. On the page of a service, choose **Make a webhook**. Arx shows the address and a secret one time: copy them. **New secret** replaces the secret, and **Remove** turns the webhook off. Both hold at once: the old secret opens nothing more, also for a request that is open at that moment. Arx encrypts the secret in SQLite with the same key file as the variables.

Send a `POST` request to the address, with the secret in one of three ways:

- **GitLab** sends the secret (`X-Gitlab-Token`). In the project, open **Settings**, **Webhooks** and **Add new webhook**. Enter the address, enter the secret as the secret token and choose **Push events**.
- **A script or a CI job** sends a bearer token: `curl -X POST -H "Authorization: Bearer SECRET" https://arx.example.com/hooks/123`. This request needs no push.
- **GitHub without the App** signs the request (`X-Hub-Signature-256`). In the repository, open **Settings**, **Webhooks** and **Add webhook**. Enter the address as the payload URL, choose the content type `application/json`, enter the secret and keep the push event.

### Safety

GitHub and GitLab need the public HTTPS address of arx. A secret is never a part of an address. A request without the correct signature or secret, or with a body of more than 1 MiB, gets the same status and text as an address that does not exist: 404. So does every webhook request while arx cannot read its key file. Then **New secret** fails too, and the log of arx tells why.

A caller can still learn that an address has a webhook: arx reads the body of a request only then, and the network shows that. This tells nothing about the secret, and the address of a service webhook has a random number of 63 bits that nobody can guess.

Arx deploys one time for each delivery that GitHub signed, so somebody who saw a delivery cannot use it again. For this, arx remembers the last 4096 deliveries that it accepted, also after a restart. The **Redeliver** button of GitHub does nothing for these deliveries: use the **Deploy** button of the service.

Arx hears at most 8 webhook requests at the same time, at most 4 per IPv4 address or IPv6 /64 network. Each one has 5 seconds to send its body. So requests without a secret cannot fill the memory of the server. While arx is busy, it answers 503: send the request again.

## Storage

On the home page, open **Review storage**. Arx asks Docker for volume sizes only when you open this page. It lists Arx volumes with no container and no saved service using them. A deleted service can leave important data here. The page gives manual commands for dangling images and build cache. It never deletes volumes.

## Backups and recovery

Run these commands on the VPS. Arx encrypts both kinds of backup with [age](https://age-encryption.org/) and a password. You do not need to install age. Set up a private password file **once**. The example uses OpenSSL and refuses to replace an existing file.

```sh
sudo runuser -u arx -- sh -c 'umask 077; set -C; openssl rand -base64 32 > /var/lib/arx/backup.pass'
```

Keep a separate, secure copy of the password off the server. On a replacement server, restore that same file with owner `arx` and mode `0600`. Without it you cannot recover the data. Use a regular file with a single random password of at least 24 bytes, up to 1024 bytes including the line ending.

An older version accepted a password from 16 bytes. Such a password still opens the old archives, but arx refuses a new backup with it: the daily backup fails until you set a new password, and `sudo journalctl -u arx-backup.service` shows why. Give the old file another name, keep it for the old archives and run the command above again. To verify or restore an old archive, give the old file in `ARX_BACKUP_PASSWORD_FILE`.

Use a new filename for every backup. Copy completed archives off the VPS and test recovery on an isolated server. Keep archives and the password away from the apps. Anyone with both can read all the saved secrets.

### Verify an archive

Run `arx verify FILE` with the backup password file. The command detects the archive type and checks the entire encrypted file. You can run it while arx and the apps are online. It needs read access to both files and a writable temporary directory.

```sh
sudo runuser -u arx -- env ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass /usr/local/bin/arx verify /var/lib/arx/config.age
sudo env ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass /usr/local/bin/arx verify /root/7-data.age
```

Success is silent and returns exit code 0. For configuration backups, arx checks a temporary copy of the database, its schema version and the key for encrypted settings. For volumes, arx checks the archive entries and links in a temporary directory with empty files. It discards file contents as it reads them. A test restore on a separate server also checks that your apps can use the data.

### Platform configuration

Run this while arx is online. Use a new file for each backup.

```sh
sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass /usr/local/bin/arx backup /var/lib/arx/config.age
```

The encrypted file contains a consistent SQLite snapshot and the key needed to open its secrets. Back up Docker volumes separately. The file excludes job logs, proxy certificates and system settings.

Restore on a fresh server with the same arx version. Use only a trusted backup. Stop arx and move the new installation's database, key and any SQLite journal files to a private folder for rollback. Leave the backup and password files readable by the arx user. Restore refuses an active server or an existing database, key or journal.

```sh
sudo systemctl stop arx
# After moving the installation's database files out of the way
sudo runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass /usr/local/bin/arx restore /var/lib/arx/config.age
```

Check that you still control the saved domains. Restore the volumes before deployment. Run `sudo systemctl start arx` and sign in with the admin credentials from the backup. A [second factor](#second-factor) that was on stays on, with the same secret and the same count of wrong codes. Restore clears sessions, login failures and jobs. Services return to Draft with their original settings. Review credentials and webhooks, then deploy each service to publish it again.

### Daily configuration backups

The installer adds a systemd timer. After you create the password file above, run one backup and enable the timer.

```sh
sudo systemctl start arx-backup.service
sudo systemctl enable --now arx-backup.timer
sudo systemctl list-timers arx-backup.timer
```

The timer runs at midnight on the server and catches up after downtime. It starts disabled. Updates keep your choice. The service runs as `arx` and keeps seven encrypted configuration backups in `/var/lib/arx-backups`. It names them `config-YYYYMMDDTHHMMSSZ.age` in UTC. Reserve that filename pattern for the service. Back up named volumes separately.

For off-server copies, install your own executable at `/usr/local/bin/arx-backup-copy` with owner `root` and mode `0755`. After local rotation, the service runs it as `arx` with the absolute path of the new archive as its only argument. The hook can use the network. Home directories are hidden. Keep credentials out of the script. Return a nonzero status if the copy fails.

The service has a one-hour timeout. A failed copy leaves the new archive on the server and marks the run as failed. Check `sudo journalctl -u arx-backup.service` for failures. The service discards hook output. To stop scheduled backups, run `sudo systemctl disable --now arx-backup.timer`.

### Named volumes

Back up each named volume separately. Record its service ID (for example, `7` in `/services/7`) and its name (`data` in `data:/var/lib/data`). Keep a matching configuration backup. A new service with the same name gets a different Docker volume.

1. Stop the service in the dashboard. Wait for the job to finish. Stop any other writers to the volume.
2. Stop Arx with `sudo systemctl stop arx`. Leave Docker running. Keep the service stopped and do not change Docker resources during the copy.
3. Run the backup as root on the Docker host. Change the ID, volume name and destination for each volume.

```sh
sudo env ARX_DB=/var/lib/arx/arx.db ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass \
  /usr/local/bin/arx volume backup 7 data /root/7-data.age
```

For recovery on a fresh host, restore the configuration first. Before you deploy, with Arx still stopped, restore each volume to its original service. The volume must be empty or absent. Arx refuses to replace existing data.

```sh
sudo env ARX_DB=/var/lib/arx/arx.db ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass \
  /usr/local/bin/arx volume restore 7 data /root/7-data.age
```

Start Arx with `sudo systemctl start arx`. Start the service again after a backup. After recovery, deploy the services and check their data before you send traffic to them.

Only local Docker volumes with standard storage and UTF-8 filenames are supported. A failed restore can leave a new, empty volume. You can retry the restore. Allow space for the uncompressed files. The archive keeps numeric owners, permissions, directories, regular files, hard links and safe relative symbolic links. A relative link can contain `..` when its parent path resolves inside the volume. Sticky and setgid permission bits are preserved on directories. The archive excludes ACLs and extended attributes. Directory modification times can change. Special files, other special permission bits and unsafe links cause the backup to fail with the name of the entry.

## Development

Use Go 1.27.5 or newer, Git and Docker Engine with Compose and Buildx. Browser checks require Chromium or Chrome.

```sh
make setup      # turn on the commit hook
make dev        # create the admin the first time, then http://127.0.0.1:8080
make -j check-fast # for each commit: vet, coverage, vulnerability and browser checks
make app-test   # about 20 seconds: an app with a public domain on a real server
make -j check   # before a push: also the race detector and the installer on real servers
make prod       # build bin/arx
```

The full check runs a local Docker deployment and boots three installer containers. They reuse signed package downloads in Docker volumes named `arx-install-test-<distribution>-<version>`. Each run starts with fresh systems.

`make app-test` installs arx on one more server, the container `arx-app-test`, and gives a public domain to an app there. This server stays after the test, with its Docker Engine: only the first run is slow. Each run starts with an arx that has no data. The server uses about 120 MB of memory at rest. `docker kill arx-app-test` removes it.

### Test server

A container that works like a new VPS, with systemd, SSH and root. It changes nothing on your PC outside Docker and this folder, and uses at most 1 GB of memory and 2 CPUs.

```sh
make vps         # create or start it, and enter it with the arx of this folder
make vps-stop    # stop it and keep its data
make vps-reset   # delete it: the next 'make vps' starts from zero
```

Inside, run `curl -fsSL file:///arx/install.sh | sh`. Then open the `https://` address that `make vps` shows. Your browser warns about the certificate, because it is from [Pebble](https://github.com/letsencrypt/pebble), a local copy of Let's Encrypt. While the session is open, the page is also at http://127.0.0.1:8080 on your PC; use `VPS_PORT=8081 make vps` for another port. It shares the kernel of your PC, so test a kernel or a firewall on a real VPS.

### Release signing

The release workflow runs on version tags such as `v0.1.0`. Before the first release, restrict the GitHub `release` environment to trusted release tags and reviewers. Store the RSA private key in PEM format as the environment secret `ARX_RELEASE_SIGNING_KEY`. Distribute the matching public key independently to server administrators. Turn on immutable releases in the settings of the repository, so that nobody can change the files of a published release.

After the checks pass, the workflow signs `install.sh` and the versioned `checksums.txt` with OpenSSL and SHA-256. It publishes both files, their detached `.sig` signatures and the two Linux binaries. Local `make release` builds contain the binaries and checksums only.

## Settings

| Variable   | Default          | Use                      |
| ---------- | ---------------- | ------------------------ |
| `ARX_ADDR` | `127.0.0.1:8080` | Address of the web page, when arx opens the port itself. Without it, arx uses the socket that systemd gives: see [Port of arx](#port-of-arx) |
| `ARX_BACKUP_PASSWORD_FILE` | None | Private password file for backup, verification and restore commands |
| `ARX_DB`   | `arx.db`         | Path of the database file. Only one arx server can use a database: its lock is the file with `.lock` at the end, and a second server does not start |
| `ARX_DOCKER_SOCKET` | `/var/run/docker.sock` | Socket of Docker Engine |
| `ARX_ROUTES` | | Folder of the routes for Traefik. Without it, the page has no domain section |
| `ARX_PUBLIC_IP` | | Public IPv4 address of the server, for `https://IP` |
