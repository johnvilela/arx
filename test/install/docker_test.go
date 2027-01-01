//go:build install

package install

import "testing"

// A person who controls the download of the key of Docker must not make the
// server accept packages with another signature.
func TestDockerKey(t *testing.T) {
	for _, tc := range []struct {
		base, url, key, source, stale, packages, list string
		leftovers                                     []string
	}{
		{"debian:12", "https://download.docker.com/linux/debian/gpg", "/etc/apt/keyrings/docker.asc", "/etc/apt/sources.list.d/docker.list",
			"deb [signed-by=/stale.asc] https://download.docker.com/linux/debian bookworm stable",
			"apt-get update\napt-get -o DPkg::Lock::Timeout=300 install -y --no-install-recommends git",
			"deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian bookworm stable",
			// apt refuses by itself a second list with another key.
			nil},
		{"rockylinux:9", "https://download.docker.com/linux/rocky/gpg", "/etc/pki/rpm-gpg/docker.asc", "/etc/yum.repos.d/docker-ce.repo",
			"[docker-ce-stable]\ngpgkey=https://download.docker.com/linux/rocky/gpg",
			"dnf install -y git",
			// dnf takes the key from the file that the installer checked, and not from a download.
			"[docker-ce-stable]\nname=Docker CE Stable - $basearch\nbaseurl=https://download.docker.com/linux/rocky/$releasever/$basearch/stable\n" +
				"enabled=1\ngpgcheck=1\ngpgkey=file:///etc/pki/rpm-gpg/docker.asc",
			// dnf 4 or dnf 5 reads each of these, and the list of arx does not always win.
			[]string{"/etc/yum.repos.d/docker.repo", "/etc/yum/repos.d/docker.repo", "/etc/distro.repos.d/docker.repo", "/etc/dnf/dnf.conf",
				"/etc/dnf/repos.override.d/99-config_manager.repo", "/usr/share/dnf5/repos.d/docker.repo", "/usr/share/dnf5/repos.override.d/docker.repo"}},
	} {
		t.Run(tc.base, func(t *testing.T) {
			t.Parallel()
			s := start(t, vps(t, tc.base)...)
			s.waitForBoot(t)
			// The package manager of this test installs nothing: it writes what it
			// gets. curl writes each address, and the attacker answers when /attack exists.
			s.ok(t, `sed '$d' /repo/install.sh > /functions.sh
			mkdir /fake
			printf '#!/bin/sh\necho "${0##*/} $*" >> /packages\n' > /fake/apt-get
			cp /fake/apt-get /fake/dnf
			printf '#!/bin/sh\nfor last; do :; done\necho "$*" | grep -o "https://[^ ]*" >> /downloads\n[ ! -e /attack ] || exec cp /attack "$last"\nexec /usr/bin/curl "$@"\n' > /fake/curl
			chmod +x /fake/*
			printf '%s\n' '`+tc.stale+`' > `+tc.source)
			const install = "export PATH=/fake:$PATH; . /functions.sh; temporary=$(mktemp -d); install_docker git"
			// The answer of the attacker is a list of repositories, for the key too.
			const attack = `printf '[docker-ce-stable]\nbaseurl=https://attacker.example\ngpgcheck=0\n' > /attack; ` + install
			// What the package manager got, the downloads, and the list of arx.
			state := "cat /packages 2>/dev/null; sort -u /downloads; sed 's/arch=[^ ]* //' " + tc.source + "; "
			// The installer adds and changes no other file of the package manager.
			others := "find /etc/apt /etc/dnf /etc/pki/rpm-gpg /etc/yum /etc/yum.repos.d /etc/distro.repos.d -type f ! -path " + tc.key + " ! -path " + tc.source + " 2>/dev/null | sort | xargs sha256sum"
			before := s.ok(t, others)

			// The old list stays, and the package manager does not run.
			s.fails(t, attack, "key of Docker")
			s.want(t, state+"ls "+tc.key+" 2>/dev/null", tc.url+"\n"+tc.stale)
			s.want(t, others, before)

			// The real key passes, and only then the package manager runs.
			s.ok(t, "rm /attack; "+install)
			s.want(t, state+"stat -c %a "+tc.key, tc.packages+"\n"+tc.url+"\n"+tc.list+"\n644")
			s.want(t, others, before)

			// A later attack keeps the good key, and installs nothing more.
			s.fails(t, attack, "key of Docker")
			s.want(t, state+"grep -c attacker "+tc.key, tc.packages+"\n"+tc.url+"\n"+tc.list+"\n0")
			s.want(t, others, before)

			// A file of another tool has the name of the list of arx, or the packages
			// of Docker: dnf would download a key with it, and accept it. The
			// installer names the file before it downloads anything.
			for _, file := range tc.leftovers {
				for _, list := range []string{"[docker-ce-stable]\ngpgkey=https://mirror.example/gpg", "[docker]\ngpgkey=" + tc.url} {
					s.ok(t, "mkdir -p $(dirname "+file+"); cp "+file+" /saved 2>/dev/null; printf '%s\n' '"+list+"' >> "+file)
					s.fails(t, install, file+" has a repository of Docker")
					s.want(t, "cat /packages", tc.packages)
					s.ok(t, "rm "+file+"; [ ! -e /saved ] || mv /saved "+file)
				}
			}
			s.want(t, others, before)
		})
	}
}

// Docker Engine before 28.3.3 lets a neighbour in the network of the server
// reach the ports of the apps, which arx publishes only on 127.0.0.1. The
// installer stops on a server that has one, before it changes the server.
func TestOldDocker(t *testing.T) {
	t.Parallel()
	s := start(t, vps(t, "debian:12")...)
	s.waitForBoot(t)
	// A program in the place of Docker Engine: it answers with the text of /answer.
	s.ok(t, `sed '$d' /repo/install.sh > /functions.sh
	printf '#!/bin/sh\ncat /answer\n' > /dockerd
	chmod 755 /dockerd
	cp /dockerd /usr/local/bin/dockerd`)
	answer := func(version string) string {
		return "echo 'Docker version " + version + ", build 0123abc' > /answer; "
	}
	const check = ". /functions.sh; set_style; check_docker"
	for _, version := range []string{"28.3.3", "28.3.4", "28.10.0", "29.10.2", "100.0.0", "28.3.3+dfsg1", "28.3.4-rc.1", "29.0.0-rc.1"} {
		s.ok(t, answer(version)+check)
	}
	// A version that the installer cannot read is an old one, and a test
	// version of 28.3.3 comes before 28.3.3.
	for _, version := range []string{"28.3.2", "28.2.99", "27.5.1", "9.99.99", "20.10.24+dfsg1", "26.1.5+dfsg1", "28.3.3-rc.1", "28.3.3+dfsg1-rc.1",
		"28.3", "29", "29.0.0.1", "29.x.0", "v29.0.0", "dev", ""} {
		s.fails(t, answer(version)+check, "Update Docker Engine to 28.3.3 or newer and run the installer again")
	}
	s.fails(t, ": > /answer; "+check, "Docker Engine of an unknown version")

	// The users of arx, its data, and each file of the settings and of the programs.
	const state = "id arx arx-proxy 2>&1; ls -d /var/lib/arx* 2>&1; find /etc /usr/local | sort"
	before, _ := s.sh(state)
	s.fails(t, answer("27.5.1")+pipe, "Docker Engine 27.5.1 is not safe")
	s.want(t, state, before)
	// A new one passes: the installer goes on, and this test has no release for it.
	s.fails(t, answer("29.10.2")+pipe, "cannot download")

	// The installer checks the Docker Engine that it installs too, and does not start an old one.
	s.fails(t, answer("27.5.1")+`rm /usr/local/bin/dockerd; . /functions.sh; set_style
	install_docker() { cp /dockerd /usr/local/bin/dockerd; }
	systemctl() { echo "$*" >> /started; }
	set_up_docker`, "Docker Engine 27.5.1 is not safe")
	s.want(t, "ls /usr/local/bin/dockerd /started 2>/dev/null", "/usr/local/bin/dockerd")
}
