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
