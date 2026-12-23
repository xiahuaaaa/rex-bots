package worktree

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// CopyDirCloneOrFallback copies directory src to non-existent destination dst.
// On macOS it first attempts zero-space APFS copy-on-write cloning (`cp -cR`).
// If cloning is unsupported (non-APFS, cross-volume, or non-macOS), it cleans
// up any partial destination and falls back to a safe recursive copy that
// preserves symlinks without traversing outside src.
func CopyDirCloneOrFallback(ctx context.Context, src, dst string) (usedAPFSClone bool, err error) {
	src = filepath.Clean(src)
	dst = filepath.Clean(dst)

	info, err := os.Lstat(src)
	if err != nil {
		return false, fmt.Errorf("worktree: stat copy source %s: %w", src, err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%w: copy source %s is not a directory", ErrInvalidSpec, src)
	}
	if _, statErr := os.Lstat(dst); statErr == nil {
		return false, fmt.Errorf("%w: copy destination already exists: %s", ErrInvalidSpec, dst)
	}

	if runtime.GOOS == "darwin" {
		if err := tryAPFSClone(ctx, src, dst); err == nil {
			return true, nil
		}
		// Clean up any partial copy left by a failed cp -cR before falling back.
		_ = os.RemoveAll(dst)
	}

	if err := copyDirFallback(ctx, src, dst); err != nil {
		_ = os.RemoveAll(dst)
		return false, err
	}
	return false, nil
}

func tryAPFSClone(ctx context.Context, src, dst string) error {
	cmd := exec.CommandContext(ctx, "cp", "-cR", src, dst)
	return cmd.Run()
}

func copyDirFallback(ctx context.Context, src, dst string) error {
	type dirPerm struct {
		path string
		perm os.FileMode
	}
	var dirsToChmod []dirPerm

	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}

		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := dst
		if rel != "." {
			target = filepath.Join(dst, rel)
		}

		linfo, err := os.Lstat(path)
		if err != nil {
			return err
		}
		mode := linfo.Mode()

		switch {
		case mode&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		case mode.IsDir():
			// Create writable during population; restore exact permissions bottom-up afterwards
			// so read-only subdirectories (e.g. 0555 module caches) copy cleanly.
			if err := os.MkdirAll(target, mode.Perm()|0o700); err != nil {
				return err
			}
			dirsToChmod = append(dirsToChmod, dirPerm{path: target, perm: mode.Perm()})
			return nil
		case mode.IsRegular():
			return copyRegularFile(path, target, mode.Perm())
		default:
			// Skip special files (sockets, FIFOs, device nodes) safely.
			return nil
		}
	})
	if err != nil {
		return err
	}

	for i := len(dirsToChmod) - 1; i >= 0; i-- {
		if err := os.Chmod(dirsToChmod[i].path, dirsToChmod[i].perm); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return os.Chmod(dst, perm)
}
