package main

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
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
		{Name: "setuid", Mode: 04755}, {Name: "device", Typeflag: tar.TypeBlock},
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
