package main

import (
	"archive/tar"
	"errors"
	"fmt"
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
			return fmt.Errorf("%w: %q", errVolumeArchive, path)
		}
		stat := info.Sys().(*syscall.Stat_t)
		h := &tar.Header{Name: filepath.Join(name, path), Uid: int(stat.Uid), Gid: int(stat.Gid), Mode: int64(stat.Mode & 07777), ModTime: info.ModTime(), Format: tar.FormatPAX}
		switch info.Mode().Type() {
		case fs.ModeDir:
			h.Typeflag = tar.TypeDir
		case fs.ModeSymlink:
			h.Typeflag = tar.TypeSymlink
			h.Linkname, err = root.Readlink(path)
			if err == nil && !safeVolumeLink(root, path, h.Linkname) {
				err = errVolumeArchive
			}
		case 0:
			h.Typeflag, h.Size = tar.TypeReg, info.Size()
			if stat.Nlink > 1 {
				if prev := links[stat.Ino]; prev != "" {
					h.Typeflag, h.Linkname, h.Size = tar.TypeLink, prev, 0
				}
				links[stat.Ino] = h.Name
			}
		default:
			return fmt.Errorf("%w: %q", errVolumeArchive, path)
		}
		if err != nil || !safeVolumeHeader(h) {
			return fmt.Errorf("%w: %q", errVolumeArchive, path)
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
	mode := int64(0777)
	if h.Typeflag == tar.TypeDir {
		mode |= 03000 // sticky and setgid directories
	}
	return h.Mode&^mode == 0 && h.Uid >= 0 && h.Gid >= 0 && h.Uid < 1<<32-1 && h.Gid < 1<<32-1
}

func safeVolumeLink(root *os.Root, path, target string) bool {
	parent := filepath.Dir(path)
	if target == "" || filepath.IsAbs(target) || !filepath.IsLocal(filepath.Join(parent, target)) {
		return false
	}
	// Resolve through the last parent component without cleaning the path:
	// a preceding symlink can change which directory ".." refers to.
	// The remaining suffix may name a file that does not exist yet.
	unclean := parent + "/" + target + "/"
	if i := strings.LastIndex(unclean, "/../"); i >= 0 {
		_, err := root.Stat(unclean[:i+3])
		return err == nil
	}
	return true
}

// dir is a new, private staging directory. Even a link followed by a
// second entry below it cannot write outside the staging directory.
// An empty name verifies the archive using only a temporary tree of
// directories, links and empty files. No Docker access or root required.
func extractVolume(r io.Reader, dir, name string) error {
	verify := name == ""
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
	if err != nil || h.Typeflag != tar.TypeDir || !safeVolumeHeader(h) {
		return errVolumeArchive
	}
	if verify {
		project, volume, _ := strings.Cut(h.Name, "_")
		id, prefix := strings.CutPrefix(project, "arx-s")
		if _, valid := volumeID(id, volume); !prefix || !valid {
			return errVolumeArchive
		}
		name = h.Name
	}
	if h.Name != name {
		return errVolumeArchive
	}
	directory := h
	directories := map[string]bool{".": true}
	links := map[string]string{}
	for {
		h, err = tr.Next()
		if err == io.EOF {
			// Finish authentication, including any bytes after the tar trailer.
			var b [1]byte
			if _, err = io.ReadFull(r, b[:]); err != io.EOF {
				return errVolumeArchive
			}
			// A link may refer to another link that appears later in the tar.
			for path, target := range links {
				if !safeVolumeLink(root, path, target) {
					return fmt.Errorf("%w: %q", errVolumeArchive, path)
				}
			}
			if verify {
				return nil
			}
			return volumeMetadata(root, ".", directory)
		}
		if err != nil {
			return err
		}
		path, ok := strings.CutPrefix(h.Name, name+"/")
		if !ok || path == "." || !fs.ValidPath(path) || !safeVolumeHeader(h) || !directories[filepath.Dir(path)] || !verify && h.Size > free {
			return fmt.Errorf("%w: %q", errVolumeArchive, h.Name)
		}
		if !verify {
			free -= h.Size
		}
		if err := extractEntry(root, path, name, h, tr, verify); err != nil {
			return fmt.Errorf("%q: %w", path, err)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			directories[path] = true
		case tar.TypeSymlink:
			links[path] = h.Linkname
		}
	}
}

func extractEntry(root *os.Root, path, name string, h *tar.Header, r io.Reader, verify bool) error {
	var err error
	switch h.Typeflag {
	case tar.TypeDir:
		err = root.Mkdir(path, 0700)
	case tar.TypeReg:
		var f *os.File
		f, err = root.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err == nil {
			if !verify {
				_, err = io.Copy(f, r)
			}
			err = errors.Join(err, f.Close())
		}
	case tar.TypeSymlink:
		err = root.Symlink(h.Linkname, path)
	case tar.TypeLink:
		target, ok := strings.CutPrefix(h.Linkname, name+"/")
		if !ok || !fs.ValidPath(target) {
			return errVolumeArchive
		}
		// A hard link to a symlink could move the same relative target to a
		// shallower directory and make it point outside the volume.
		info, err := root.Lstat(target)
		if err != nil || !info.Mode().IsRegular() {
			return errVolumeArchive
		}
		return root.Link(target, path)
	default:
		return errVolumeArchive
	}
	if err != nil || verify {
		return err
	}
	return volumeMetadata(root, path, h)
}

func volumeMetadata(root *os.Root, path string, h *tar.Header) error {
	if err := root.Lchown(path, h.Uid, h.Gid); err != nil || h.Typeflag == tar.TypeSymlink {
		return err
	}
	return errors.Join(root.Chmod(path, h.FileInfo().Mode()), root.Chtimes(path, h.ModTime, h.ModTime))
}
