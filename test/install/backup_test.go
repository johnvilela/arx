//go:build install

package install

import "testing"

func TestScheduledBackup(t *testing.T) {
	t.Parallel()
	s := start(t, vps(t, "debian:12")...)
	s.waitForBoot(t)
	// Install the same files as an update, without installing Docker.
	const update = `. /functions.sh
	temporary=/dist
	asset=arx-linux-$(dpkg --print-architecture)
	traefik=unused
	public_ip=127.0.0.2
	install_files
	systemctl daemon-reload`
	s.ok(t, "sed '$d' /repo/install.sh > /functions.sh; . /functions.sh; create_users; "+update)
	s.want(t, "systemctl is-enabled arx-backup.timer", "disabled")
	s.want(t, "systemctl show -p TimeoutStartUSec --value arx-backup.service", "1h")
	s.ok(t, "systemctl enable --now arx-backup.timer")
	s.ok(t, "systemctl is-active --quiet arx-backup.timer && systemctl show -p Persistent --value arx-backup.timer | grep -x yes")
	s.ok(t, `install -d -o arx -g arx -m 700 /var/lib/arx
	printf 'user@example.com\nLong-Password-42\nLong-Password-42\n' | runuser -u arx -- env ARX_DB=/var/lib/arx/arx.db /usr/local/bin/arx admin`)
	const runBackup = "systemctl start arx-backup.service"
	s.fails(t, runBackup, "failed") // no password file
	s.ok(t, `runuser -u arx -- sh -c 'umask 077; head -c 32 /dev/urandom | base64 > /var/lib/arx/backup.pass'`)
	s.ok(t, runBackup)
	s.want(t, "stat -c '%U %a' /var/lib/arx-backups /var/lib/arx-backups/config-*.age", "arx 700\narx 600")
	s.ok(t, `cd /var/lib/arx-backups
	runuser -u arx -- env ARX_DB=/var/lib/arx/restored.db ARX_BACKUP_PASSWORD_FILE=/var/lib/arx/backup.pass /usr/local/bin/arx restore config-*.age`)

	// Preserve the user's hook and timer choice on upgrade.
	s.ok(t, `cat >/usr/local/bin/arx-backup-copy <<'EOF'
#!/bin/sh
test "$(id -un)" = arx && test "$#" = 1 && test -s "$1" && echo "$1" >/var/lib/arx-backups/copied
EOF
	chmod 755 /usr/local/bin/arx-backup-copy
	cd /var/lib/arx-backups
	touch manual.age config-custom.age
	for day in 01 02 03 04 05 06; do touch "config-200001${day}T000000Z.age"; done`)
	s.ok(t, update)
	s.want(t, "systemctl is-enabled arx-backup.timer", "enabled")
	s.ok(t, "sleep 1; "+runBackup)
	s.ok(t, `cd /var/lib/arx-backups
	test -f manual.age && test -f config-custom.age && test ! -f config-20000101T000000Z.age &&
	test -f config-20000102T000000Z.age && test "$(cat copied)" = "$(ls -1 /var/lib/arx-backups/config-2*.age | tail -1)"`)
	s.ok(t, "echo 'exit 1' >> /usr/local/bin/arx-backup-copy; sleep 1")
	s.fails(t, runBackup, "failed")
	s.ok(t, `cd /var/lib/arx-backups && test -s "$(cat copied)" && test ! -f config-20000102T000000Z.age`)
}
