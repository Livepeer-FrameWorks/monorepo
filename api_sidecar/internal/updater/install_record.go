package updater

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"golang.org/x/sys/unix"
)

// CompleteInstallRecord writes the record that the install of component leaves
// beside its files, when that package is the installed one and its record is
// missing or different. It reports whether it wrote one. No installed file
// changes, and nothing restarts or reloads.
func CompleteInstallRecord(ctx context.Context, component *ipcpb.DesiredComponent) (bool, error) {
	componentInstallMu.Lock()
	defer componentInstallMu.Unlock()
	switch strings.TrimSpace(component.GetComponent()) {
	case "mist":
		return completeMistManifest(ctx, component)
	case "helmsman":
		return completeBinaryReceipt(ctx, component)
	}
	return false, nil
}

// completeMistManifest needs componentInstallMu.
func completeMistManifest(ctx context.Context, component *ipcpb.DesiredComponent) (bool, error) {
	root := mistInstallRoot()
	if !onlyInstallMarker(root, component) {
		return false, nil
	}
	unlock, err := lockInstallDir(ctx, root)
	if err != nil {
		return false, err
	}
	defer unlock()
	// Another installer may have held the lock.
	if !onlyInstallMarker(root, component) {
		return false, nil
	}
	want, err := mistManifest(root, component)
	if err != nil {
		return false, err
	}
	have, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err == nil && bytes.Equal(have, want) {
		return false, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, writeRecord(filepath.Join(root, "manifest.json"), want)
}

func completeBinaryReceipt(ctx context.Context, component *ipcpb.DesiredComponent) (bool, error) {
	exe, err := helmsmanExecutable()
	if err != nil {
		return false, err
	}
	dir := filepath.Dir(exe)
	if !onlyInstallMarker(dir, component) {
		return false, nil
	}
	unlock, err := lockInstallDir(ctx, dir)
	if err != nil {
		return false, err
	}
	defer unlock()
	if !onlyInstallMarker(dir, component) {
		return false, nil
	}
	want, err := binaryReceipt(exe)
	if err != nil {
		return false, err
	}
	have, err := os.ReadFile(filepath.Join(dir, binaryReceiptFile))
	if err == nil && bytes.Equal(have, want) {
		return false, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	// A program that changed after its install is not the package's, and the
	// Ansible role has to see that.
	unchanged, err := unchangedSinceMarker(exe, componentInstallSentinelPath(dir, installIdentity(component)))
	if err != nil || !unchanged {
		return false, err
	}
	return true, writeRecord(filepath.Join(dir, binaryReceiptFile), want)
}

// unchangedSinceMarker reports whether nothing changed file after marker was
// written, which every install does last. The status change time counts, which
// a copy that keeps the modification time also moves.
func unchangedSinceMarker(file, marker string) (bool, error) {
	var fileStat, markerStat unix.Stat_t
	if err := unix.Stat(file, &fileStat); err != nil {
		return false, err
	}
	if err := unix.Stat(marker, &markerStat); err != nil {
		return false, err
	}
	return unix.TimespecToNsec(fileStat.Ctim) <= unix.TimespecToNsec(markerStat.Mtim), nil
}
