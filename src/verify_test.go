package main

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"arx/src/catalog"
	"arx/src/storage"
)

func TestVerify(t *testing.T) {
	backupPassword(t)
	ctx := t.Context()
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	path := t.TempDir() + "/live.db"
	db, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := catalog.SetSecret(ctx, db, "test", "private"); err != nil {
		t.Fatal(err)
	}
	file := t.TempDir() + "/config"
	if err := configuration(ctx, "backup", path, file); err != nil {
		t.Fatal(err)
	}
	volume := t.TempDir()
	if err := os.WriteFile(volume+"/data", bytes.Repeat([]byte("rows"), 50000), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(volume+"/data", volume+"/hard"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("data", volume+"/link"); err != nil {
		t.Fatal(err)
	}
	if err := writeBackup(ctx, file+".volume", func(w io.Writer) error {
		return archiveVolume(w, volume, volumeName)
	}); err != nil {
		t.Fatal(err)
	}
	verify := func(file string) error {
		return run(ctx, []string{"verify", file}, env(map[string]string{
			"ARX_DB": tmp + "/db", "ARX_DOCKER_SOCKET": tmp + "/missing",
		}), nil, io.Discard)
	}
	for _, archive := range []string{file, file + ".volume"} {
		if err := verify(archive); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(archive)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range [][]byte{data[:len(data)-1], append(data, 1)} {
			if err := os.WriteFile(file+".bad", bad, 0600); err != nil {
				t.Fatal(err)
			}
			if verify(file+".bad") == nil {
				t.Fatal("accepted damaged backup")
			}
		}
	}
	backupPassword(t)
	if verify(file) == nil {
		t.Fatal("accepted wrong password")
	}
	if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
		t.Fatal("verification left files", files, err)
	}
	t.Setenv("TMPDIR", tmp+"/missing")
	if err := verify(file); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestVerifyInvalidContents(t *testing.T) {
	backupPassword(t)
	var tarball bytes.Buffer
	tw := tar.NewWriter(&tarball)
	for _, h := range []tar.Header{
		{Name: volumeName, Typeflag: tar.TypeDir},
		{Name: volumeName + "/link", Typeflag: tar.TypeSymlink, Linkname: "../outside"},
	} {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"unknown", configHeader + "\x00invalid database", tarball.String()} {
		file := t.TempDir() + "/bad"
		if err := writeBackup(t.Context(), file, func(w io.Writer) error {
			_, err := io.Copy(w, strings.NewReader(data))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if run(t.Context(), []string{"verify", file}, env(nil), nil, io.Discard) == nil {
			t.Fatal("accepted malformed backup")
		}
	}
}

func TestVerifyVolumeName(t *testing.T) {
	backupPassword(t)
	dir := t.TempDir()
	file := t.TempDir() + "/unrelated"
	if err := writeBackup(t.Context(), file, func(w io.Writer) error {
		return archiveVolume(w, dir, "other")
	}); err != nil {
		t.Fatal(err)
	}
	if run(t.Context(), []string{"verify", file}, env(nil), nil, io.Discard) == nil {
		t.Fatal("accepted an unrelated tar archive")
	}
}
