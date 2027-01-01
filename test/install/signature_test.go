//go:build install

package install

import "testing"

func TestSignedRelease(t *testing.T) {
	t.Parallel()
	s := start(t, vps(t, "debian:12")...)
	s.waitForBoot(t)
	// Serve the files over HTTPS inside this server. Neither private key is
	// in the served directory or survives the test.
	s.ok(t, `set -eu
	sed '$d' /repo/install.sh > /functions.sh
	. /functions.sh
	create_users
	mkdir /etc/arx /release /missing
	openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out /sign.pem
	openssl pkey -in /sign.pem -pubout -out /trusted.pub
	openssl req -x509 -newkey rsa:2048 -nodes -subj /CN=localhost -addext subjectAltName=DNS:localhost -keyout /tls.pem -out /tls.crt
	cd /release
	echo binary > arx-linux-amd64
	sha256sum arx-linux-amd64 > checksums.txt
	openssl s_server -accept 127.0.0.1:8443 -key /tls.pem -cert /tls.crt -WWW -quiet </dev/null >/dev/null 2>&1 &
	curl -fsS --retry 3 --retry-connrefused --cacert /tls.crt https://localhost:8443/checksums.txt
	# -WWW answers 200 for a file that does not exist. This server answers 404,
	# like GitHub for a release with no signature.
	cd /missing
	printf 'HTTP/1.0 404 Not Found\r\n\r\n' > checksums.txt.sig
	openssl s_server -accept 127.0.0.1:8444 -key /tls.pem -cert /tls.crt -HTTP -quiet </dev/null >/dev/null 2>&1 &
	curl -sS --retry 3 --retry-connrefused --cacert /tls.crt -o /dev/null https://localhost:8444/checksums.txt.sig
	# A program in the place of arx: it fails when it gets the lock of the installer.
	printf '#!/bin/sh\n[ ! -e /proc/self/fd/9 ]\n' > /no-lock
	chmod 755 /no-lock`)
	// The release workflow and the README find the version in this line.
	s.want(t, "sed -n 2p /repo/install.sh", "# arx development")
	const local = "ARX_RELEASE_URL=file:///release "
	const remote = "ARX_RELEASE_URL=https://localhost:8443 "
	const missing = "ARX_RELEASE_URL=https://localhost:8444 "
	const check = `export CURL_CA_BUNDLE=/tls.crt
	. /functions.sh
	set_style
	asset=arx-linux-amd64
	temporary=$(mktemp -d)
	download_release
	(check_release)
	`
	const install = `traefik=unused
	public_ip=127.0.0.2
	install_files`
	const sign = `cd /release && openssl dgst -sha256 -sign /sign.pem -out checksums.txt.sig checksums.txt`
	s.ok(t, local+check)
	s.ok(t, "cp -r /release '/local build'; ARX_RELEASE_URL='file:///local build' "+check)
	s.fails(t, local+check+"release=https://localhost:8443; check_release", "signature")
	s.fails(t, "flock /run/arx-install.lock env ARX_RELEASE_URL=file:///missing sh /repo/install.sh", "already running")
	s.fails(t, missing+check, "cannot download https://localhost:8444/checksums.txt.sig")
	s.ok(t, ". /functions.sh; exec 9>/run/arx-install.lock; binary=/no-lock admin_command=; create_admin; test -z \"$admin_command\"")
	s.fails(t, local+"ARX_VERSION=v1.2.3 "+check, "signature")
	s.ok(t, `cd /release && echo '# arx v1.10.0' > checksums.txt && sha256sum arx-linux-amd64 >> checksums.txt && `+sign)
	s.fails(t, local+check, "/etc/arx/release.pub")
	s.ok(t, "openssl pkey -in /tls.pem -pubout -out /etc/arx/release.pub")
	s.fails(t, remote+check, "signature")
	s.ok(t, "cp /trusted.pub /etc/arx/release.pub")
	s.ok(t, "mkdir /etc/arx/release.version.new")
	s.fails(t, remote+check+install, "release.version.new")
	s.ok(t, "rmdir /etc/arx/release.version.new && test ! -e /usr/local/bin/arx")
	s.ok(t, remote+"ARX_VERSION=v1.10.0 "+check+install)
	s.want(t, "cat /etc/arx/release.version", "v1.10.0")
	s.fails(t, "ARX_RELEASE_URL=file://localhost/release "+check, "cannot download")
	s.fails(t, remote+"ARX_VERSION=v1.11.0 "+check, "version")
	s.fails(t, local+"ARX_VERSION=../bad "+check, "version")
	s.ok(t, local+check)
	s.ok(t, "echo changed >> /release/arx-linux-amd64")
	s.fails(t, remote+check, "checksum")
	s.ok(t, "cd /release && sed -i '2d' checksums.txt && sha256sum arx-linux-amd64 >> checksums.txt")
	s.fails(t, local+check, "signature")
	s.fails(t, remote+check, "signature")
	s.ok(t, "cd /release && sed -i 's/v1.10.0/v1.9.9/' checksums.txt && "+sign)
	s.fails(t, remote+check, "older")
	s.ok(t, "cd /release && sed -i 's/v1.9.9/v1.11.0/' checksums.txt && sha256sum arx-linux-amd64 >> checksums.txt && "+sign)
	s.fails(t, remote+check, "checksum")
	s.ok(t, "cd /release && sed -i '3d' checksums.txt && "+sign)
	s.ok(t, remote+check+install)
	s.ok(t, "rm /release/checksums.txt.sig")
	s.fails(t, local+check, "signature")
	s.ok(t, "cd /release && sha256sum arx-linux-amd64 > checksums.txt")
	s.ok(t, local+check+install)
	s.want(t, "cat /etc/arx/release.version", "v1.11.0")
	s.want(t, `ARX_VERSION=v1.2.3; . /functions.sh; echo "$release"`, "https://github.com/johnvilela/arx/releases/download/v1.2.3")
}
