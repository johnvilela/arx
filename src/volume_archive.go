package main

import (
	"archive/tar"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var errVolumeArchive = errors.New("invalid or unsafe volume archive")

// Only ordinary data belongs in a volume backup. Never follow links or
// carry device nodes or privileged mode bits to another machine.
func archiveVolume(w io.Writer, dir, name string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tw := tar.NewWriter(w)
	links := map[uint64]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		var info fs.FileInfo
		var f *os.File
		if err == nil {
			info, err = d.Info()
		}
		if err == nil && info.Mode().IsRegular() {
			f, err = root.Open(path)
			if err == nil {
				defer f.Close()
			}
		}
		if err != nil || !fs.ValidPath(path) {
			return errVolumeArchive
		}
		stat := info.Sys().(*syscall.Stat_t)
		h := &tar.Header{Name: filepath.Join(name, path), Uid: int(stat.Uid), Gid: int(stat.Gid), Mode: int64(stat.Mode & 07777), ModTime: info.ModTime(), Format: tar.FormatPAX}
		switch info.Mode().Type() {
		case fs.ModeDir:
			h.Typeflag = tar.TypeDir
		case fs.ModeSymlink:
			h.Typeflag = tar.TypeSymlink
			h.Linkname, err = root.Readlink(path)
		case 0:
			h.Typeflag, h.Size = tar.TypeReg, info.Size()
			if stat.Nlink > 1 {
				if prev := links[stat.Ino]; prev != "" {
					h.Typeflag, h.Linkname, h.Size = tar.TypeLink, prev, 0
				}
				links[stat.Ino] = h.Name
			}
		default:
			return errVolumeArchive
		}
		if err != nil || !safeVolumeHeader(h) {
			return errVolumeArchive
		}
		if err := tw.WriteHeader(h); err != nil || h.Typeflag != tar.TypeReg {
			return err
		}
		_, err = io.Copy(tw, f)
		return err
	})
	return errors.Join(err, tw.Close())
}

func safeVolumeHeader(h *tar.Header) bool {
	return h.Mode >= 0 && h.Mode <= 0777 && h.Uid >= 0 && h.Gid >= 0 && h.Uid < 1<<32-1 && h.Gid < 1<<32-1 &&
		(h.Typeflag != tar.TypeSymlink || filepath.IsLocal(h.Linkname) && !strings.Contains("/"+h.Linkname+"/", "/../"))
}

// dir is a new, private staging directory. Even a link followed by a
// second entry below it cannot write outside the staging directory.
func extractVolume(r io.Reader, dir, name string) error {
	var space syscall.Statfs_t
	root, err := os.OpenRoot(dir)
	if err == nil {
		defer root.Close()
		err = syscall.Statfs(dir, &space)
	}
	if err != nil {
		return err
	}
	free := int64(space.Bavail) * space.Bsize
	tr := tar.NewReader(r)
	h, err := tr.Next()
	if err != nil || h.Name != name || h.Typeflag != tar.TypeDir || !safeVolumeHeader(h) {
		return errVolumeArchive
	}
	directory := h
	for {
		h, err = tr.Next()
		if err == io.EOF {
			// Finish authentication, including any bytes after the tar trailer.
			var b [1]byte
			if _, err = io.ReadFull(r, b[:]); err != io.EOF {
				return errVolumeArchive
			}
			return volumeMetadata(root, ".", directory)
		}
		if err != nil {
			return err
		}
		path, ok := strings.CutPrefix(h.Name, name+"/")
		if !ok || path == "." || !fs.ValidPath(path) || !safeVolumeHeader(h) || h.Size > free {
			return errVolumeArchive
		}
		free -= h.Size
		if err := extractEntry(root, path, name, h, tr); err != nil {
			return err
		}
	}
}

func extractEntry(root *os.Root, path, name string, h *tar.Header, r io.Reader) error {
	var err error
	switch h.Typeflag {
	case tar.TypeDir:
		err = root.Mkdir(path, 0700)
	case tar.TypeReg:
		var f *os.File
		f, err = root.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err == nil {
			_, err = io.Copy(f, r)
			err = errors.Join(err, f.Close())
		}
	case tar.TypeSymlink:
		err = root.Symlink(h.Linkname, path)
	case tar.TypeLink:
		target, ok := strings.CutPrefix(h.Linkname, name+"/")
		if !ok || !fs.ValidPath(target) {
			return errVolumeArchive
		}
		return root.Link(target, path)
	default:
		return errVolumeArchive
	}
	if err != nil {
		return err
	}
	return volumeMetadata(root, path, h)
}

func volumeMetadata(root *os.Root, path string, h *tar.Header) error {
	if err := root.Lchown(path, h.Uid, h.Gid); err != nil || h.Typeflag == tar.TypeSymlink {
		return err
	}
	return errors.Join(root.Chmod(path, fs.FileMode(h.Mode)), root.Chtimes(path, h.ModTime, h.ModTime))
}
