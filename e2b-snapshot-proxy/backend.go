package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// SnapshotBackend abstracts the underlying storage snapshot/clone engine.
// Phase 1: JuiceFSBackend (zero-copy metadata CoW via `juicefs clone`).
// Phase 2: CSIBlockBackend (K8s VolumeSnapshot / Clone for Pangu/Ceph RBD).
type SnapshotBackend interface {
	Name() string
	PVName() string
	RootDir() string
	EnsureRunDir(ctx context.Context, runID string) (subPath string, err error)
	CreateSnapshot(ctx context.Context, srcSubPath, snapID string) (snapSubPath string, err error)
	CloneFromSnapshot(ctx context.Context, snapID, dstRunID string) (dstSubPath string, err error)
	DeleteSnapshot(ctx context.Context, snapID string) error
	SnapshotExists(snapID string) bool
}

// JuiceFSBackend implements SnapshotBackend on top of a mounted JuiceFS root directory.
type JuiceFSBackend struct {
	rootDir    string // e.g. /mnt/jfs
	pvName     string // e.g. pv-sandbox-jfs
	juicefsBin string // e.g. juicefs
	cloneMode  string // "juicefs" (default, true CoW) | "auto" (fallback to cp for local tests) | "cp"
}

func NewJuiceFSBackend(rootDir, pvName, juicefsBin, cloneMode string) (*JuiceFSBackend, error) {
	if rootDir == "" {
		return nil, fmt.Errorf("rootDir is required")
	}
	if pvName == "" {
		pvName = "pv-sandbox-jfs"
	}
	if juicefsBin == "" {
		juicefsBin = "juicefs"
	}
	if cloneMode == "" {
		cloneMode = "juicefs"
	}
	for _, sub := range []string{"runs", "snapshots", ".e2b-proxy"} {
		if err := os.MkdirAll(filepath.Join(rootDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("init juicefs dir %s: %w", sub, err)
		}
	}
	return &JuiceFSBackend{
		rootDir:    rootDir,
		pvName:     pvName,
		juicefsBin: juicefsBin,
		cloneMode:  cloneMode,
	}, nil
}

func (b *JuiceFSBackend) Name() string    { return "juicefs" }
func (b *JuiceFSBackend) PVName() string  { return b.pvName }
func (b *JuiceFSBackend) RootDir() string { return b.rootDir }

func cleanRelSubPath(subPath string) (string, error) {
	p := strings.TrimSpace(subPath)
	p = strings.TrimPrefix(p, "/")
	cleaned := filepath.Clean(p)
	if cleaned == "." || cleaned == "" {
		return "", fmt.Errorf("empty subPath")
	}
	if strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("invalid subPath containing '..': %s", subPath)
	}
	return cleaned, nil
}

func (b *JuiceFSBackend) absPath(subPath string) (string, error) {
	rel, err := cleanRelSubPath(subPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(b.rootDir, rel), nil
}

func (b *JuiceFSBackend) EnsureRunDir(_ context.Context, runID string) (string, error) {
	sub := "/runs/" + runID
	abs, err := b.absPath(sub)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o777); err != nil {
		return "", fmt.Errorf("mkdir run dir %s: %w", abs, err)
	}
	return sub, nil
}

func (b *JuiceFSBackend) CreateSnapshot(ctx context.Context, srcSubPath, snapID string) (string, error) {
	srcAbs, err := b.absPath(srcSubPath)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(srcAbs); err != nil {
		return "", fmt.Errorf("source workspace %s not found: %w", srcSubPath, err)
	}
	dstSub := "/snapshots/" + snapID
	dstAbs, err := b.absPath(dstSub)
	if err != nil {
		return "", err
	}
	if err := b.cloneDir(ctx, srcAbs, dstAbs); err != nil {
		return "", err
	}
	return dstSub, nil
}

func (b *JuiceFSBackend) CloneFromSnapshot(ctx context.Context, snapID, dstRunID string) (string, error) {
	srcAbs, err := b.absPath("/snapshots/" + snapID)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(srcAbs); err != nil {
		return "", fmt.Errorf("snapshot %s data missing: %w", snapID, err)
	}
	dstSub := "/runs/" + dstRunID
	dstAbs, err := b.absPath(dstSub)
	if err != nil {
		return "", err
	}
	if err := b.cloneDir(ctx, srcAbs, dstAbs); err != nil {
		return "", err
	}
	return dstSub, nil
}

func (b *JuiceFSBackend) DeleteSnapshot(ctx context.Context, snapID string) error {
	dstAbs, err := b.absPath("/snapshots/" + snapID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dstAbs); os.IsNotExist(err) {
		return nil
	}
	if b.cloneMode == "juicefs" {
		cmd := exec.CommandContext(ctx, b.juicefsBin, "rmr", dstAbs)
		if out, err := cmd.CombinedOutput(); err == nil {
			return nil
		} else {
			// Fallback to os.RemoveAll if rmr fails for any reason
			if rerr := os.RemoveAll(dstAbs); rerr != nil {
				return fmt.Errorf("juicefs rmr failed (%s) and removeall failed: %w", strings.TrimSpace(string(out)), rerr)
			}
			return nil
		}
	}
	return os.RemoveAll(dstAbs)
}

func (b *JuiceFSBackend) SnapshotExists(snapID string) bool {
	abs, err := b.absPath("/snapshots/" + snapID)
	if err != nil {
		return false
	}
	st, err := os.Stat(abs)
	return err == nil && st.IsDir()
}

func (b *JuiceFSBackend) cloneDir(ctx context.Context, srcAbs, dstAbs string) error {
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o755); err != nil {
		return err
	}
	useJuiceFS := b.cloneMode == "juicefs"
	if b.cloneMode == "auto" {
		if _, err := exec.LookPath(b.juicefsBin); err == nil {
			useJuiceFS = true
		}
	}
	if useJuiceFS {
		// `juicefs clone -p <src> <dst>` performs an atomic metadata-only CoW clone in milliseconds.
		cmd := exec.CommandContext(ctx, b.juicefsBin, "clone", "-p", srcAbs, dstAbs)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("juicefs clone failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	// Fallback directory copy for local unit/E2E testing without JuiceFS mount
	return copyDirRecursive(srcAbs, dstAbs)
}

func copyDirRecursive(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}
