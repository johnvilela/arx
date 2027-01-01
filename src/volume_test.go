package main

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestVolumeArchive(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(src+"/data", 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src+"/data/db", []byte("rows"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src+"/data/db", src+"/hard"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data/db", src+"/link"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := archiveVolume(&buf, src, "test"); err != nil {
		t.Fatal(err)
	}
	if err := extractVolume(bytes.NewReader(buf.Bytes()), dst, "test"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst + "/link")
	if err != nil || string(data) != "rows" {
		t.Fatalf("got %q %v", data, err)
	}
	a, _ := os.Stat(dst + "/data/db")
	b, _ := os.Stat(dst + "/hard")
	orig, _ := os.Stat(src + "/data/db")
	if !os.SameFile(a, b) || a.Mode() != orig.Mode() || a.Sys().(*syscall.Stat_t).Uid != orig.Sys().(*syscall.Stat_t).Uid {
		t.Fatal("lost link or metadata")
	}
	for _, bad := range [][]byte{nil, buf.Bytes()[:10], buf.Bytes()[:len(buf.Bytes())-100], append(buf.Bytes(), 1)} {
		if extractVolume(bytes.NewReader(bad), t.TempDir(), "test") == nil {
			t.Fatal("accepted damaged archive")
		}
	}
	if extractVolume(bytes.NewReader(buf.Bytes()), t.TempDir(), "another") == nil {
		t.Fatal("wrong volume")
	}
	if archiveVolume(io.Discard, src+"/missing", "test") == nil {
		t.Fatal("missing source")
	}
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()
	if archiveVolume(full, src, "test") == nil {
		t.Fatal("full disk")
	}
	if err := os.Symlink("/etc/passwd", src+"/outside"); err != nil {
		t.Fatal(err)
	}
	if archiveVolume(io.Discard, src, "test") == nil {
		t.Fatal("external symlink")
	}
	if err := syscall.Mkfifo(src+"/fifo", 0600); err != nil {
		t.Fatal(err)
	}
	if archiveVolume(io.Discard, src, "test") == nil {
		t.Fatal("fifo")
	}
}

func TestVolumeRejectsUnsafeEntries(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../outside"}, {Name: "/absolute"}, {Name: "a/../b"},
		{Name: "setuid", Mode: 04755}, {Name: "setgid", Mode: 02755}, {Name: "sticky", Mode: 01755},
		{Name: "setuid-directory", Typeflag: tar.TypeDir, Mode: 04755}, {Name: "device", Typeflag: tar.TypeBlock},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
		{Name: "link", Typeflag: tar.TypeLink, Linkname: "/etc/shadow"},
		{Name: "missing/file"}, {Name: "dir/sub", Typeflag: tar.TypeDir},
		{Name: "link", Typeflag: tar.TypeLink, Linkname: "missing"},
		{Name: "file", Size: 1 << 60},
	} {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{Name: "test", Typeflag: tar.TypeDir, Mode: 0700, Uid: os.Getuid(), Gid: os.Getgid()}); err != nil {
			t.Fatal(err)
		}
		h.Name = "test/" + h.Name
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		tw.Close()
		parent := t.TempDir()
		dir := filepath.Join(parent, "stage")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := extractVolume(&buf, dir, "test"); err == nil {
			t.Errorf("accepted %q", h.Name)
		}
		if _, err := os.Lstat(parent + "/outside"); !os.IsNotExist(err) {
			t.Fatal("wrote outside volume")
		}
	}
}

func TestVolumeMissingDirectory(t *testing.T) {
	if extractVolume(bytes.NewReader(nil), t.TempDir()+"/missing", "test") == nil {
		t.Fatal("missing destination")
	}
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/unreadable", nil, 0000); err != nil {
		t.Fatal(err)
	}
	if archiveVolume(io.Discard, dir, "test") == nil && os.Getuid() != 0 {
		t.Fatal("unreadable file")
	}
}

// A successful backup must be restorable through fs.ValidPath too.
func TestVolumeRejectsNonUTF8(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/\xff", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := archiveVolume(io.Discard, dir, "test"); err == nil {
		t.Fatal("backup accepted an unrestorable name")
	}
}

// A path that appears local after cleaning can resolve outside the
// volume if a component before ".." is itself a link to ".".
func TestVolumeRejectsParentAfterLink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(".", dir+"/same"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("same/../outside", dir+"/link"); err != nil {
		t.Fatal(err)
	}
	if err := archiveVolume(io.Discard, dir, "test"); err == nil {
		t.Fatal("backup accepted a link outside the volume")
	}
}

func TestVolumeSafeParentLinksAndDirectoryModes(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, path := range []string{"data", "nested"} {
		if err := os.Mkdir(filepath.Join(src, path), 0750); err != nil {
			t.Fatal(err)
		}
	}
	mode := os.ModeSticky | os.ModeSetgid | 0770
	if err := os.Chmod(src, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src+"/nested", mode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src+"/data/db", []byte("rows"), 0600); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"alias": "data", "nested/link": "../data/db", "nested/indirect": "../alias/../data/db", "nested/dangling": "../missing",
		"linked-link": "nested/link",
	}
	for path, target := range links {
		if err := os.Symlink(target, filepath.Join(src, path)); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := archiveVolume(&buf, src, "test"); err != nil {
		t.Fatal(err)
	}
	if err := extractVolume(&buf, dst, "test"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dst, dst + "/nested"} {
		info, err := os.Stat(path)
		if err != nil || info.Mode() != os.ModeDir|mode {
			t.Fatalf("directory mode not restored: %v %v", info, err)
		}
	}
	for path, target := range links {
		if got, err := os.Readlink(filepath.Join(dst, path)); err != nil || got != target {
			t.Errorf("link %s = %q, %v; want %q", path, got, err, target)
		}
	}
}

func TestVolumeUnsupportedEntryNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		make func(string) error
	}{
		{"fifo", func(path string) error { return syscall.Mkfifo(path, 0600) }},
		{"absolute-link", func(path string) error { return os.Symlink("/etc/passwd", path) }},
		{"escaping-link", func(path string) error { return os.Symlink("../outside", path) }},
		{"setuid-file", func(path string) error {
			if err := os.WriteFile(path, nil, 0600); err != nil {
				return err
			}
			return os.Chmod(path, os.ModeSetuid|0600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := tc.make(filepath.Join(dir, tc.name)); err != nil {
				t.Fatal(err)
			}
			if err := archiveVolume(io.Discard, dir, "test"); err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("missing failing entry name: %v", err)
			}
		})
	}
}

func TestVolumeRejectsSymlinkAliases(t *testing.T) {
	for name, entries := range map[string][]tar.Header{
		"forward link chain": {
			{Name: "test/ref", Typeflag: tar.TypeSymlink, Linkname: "link"},
			{Name: "test/link", Typeflag: tar.TypeSymlink, Linkname: "same/../outside"},
			{Name: "test/same", Typeflag: tar.TypeSymlink, Linkname: "."},
		},
		"entry under alias": {
			{Name: "test/alias", Typeflag: tar.TypeSymlink, Linkname: "."},
			{Name: "test/alias/link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
		},
		"hard link to symlink": {
			{Name: "test/nested", Typeflag: tar.TypeDir, Mode: 0700},
			{Name: "test/nested/link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
			{Name: "test/link", Typeflag: tar.TypeLink, Linkname: "test/nested/link"},
		},
		"duplicate entry": {
			{Name: "test/file", Typeflag: tar.TypeReg},
			{Name: "test/file", Typeflag: tar.TypeReg},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, h := range append([]tar.Header{{Name: "test", Typeflag: tar.TypeDir, Mode: 0700}}, entries...) {
				h.Uid, h.Gid = os.Getuid(), os.Getgid()
				if err := tw.WriteHeader(&h); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := extractVolume(&buf, t.TempDir(), "test"); err == nil {
				t.Fatal("accepted unsafe archive")
			}
		})
	}
}
