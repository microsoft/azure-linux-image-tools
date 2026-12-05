// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safemount"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestResizeVfat(t *testing.T) {
	if testing.Short() {
		t.Skip("Short mode enabled")
	}
	if os.Geteuid() != 0 {
		t.Skip("Test must be run as root")
	}

	const mkfsUuid = "1234ABCD"
	const blkidUuid = "1234-ABCD"

	tests := []struct {
		name        string
		oldSize     uint64
		newPartSize uint64
		newFsSize   uint64
		label       string
	}{
		{"grow", 128 * diskutils.MiB, 512 * diskutils.MiB, 0, "ESP"},
		{"shrink", 512 * diskutils.MiB, 384 * diskutils.MiB, 384 * diskutils.MiB, "ESP"},
		{"specific-size", 32 * diskutils.MiB, 128 * diskutils.MiB, 64 * diskutils.MiB, "ESP"},
		{"no-label", 32 * diskutils.MiB, 64 * diskutils.MiB, 0, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buildDir := t.TempDir()
			diskPath := filepath.Join(buildDir, "disk.raw")
			require.NoError(t, diskutils.CreateSparseDisk(diskPath, tt.oldSize/diskutils.MiB, 0o600))

			loopback, err := safeloopback.NewLoopback(diskPath)
			require.NoError(t, err)
			defer loopback.Close()
			devicePath := loopback.DevicePath()

			args := []string{"-i", mkfsUuid}
			if tt.label != "" {
				args = append(args, "-n", tt.label)
			}
			args = append(args, devicePath, fmt.Sprintf("%d", tt.oldSize/diskutils.KiB))
			require.NoError(t, shell.NewExecBuilder("mkfs.vfat", args...).Execute())

			mountDir := filepath.Join(buildDir, "mount")
			mount, err := safemount.NewMount(devicePath, mountDir, "vfat", 0, "", true)
			require.NoError(t, err)
			defer mount.Close()

			files := map[string][]byte{
				"EFI/BOOT/BOOTX64.EFI": []byte("bootloader contents"),
				".hidden":              []byte("hidden file contents"),
				"empty":                {},
			}
			for path, contents := range files {
				fullPath := filepath.Join(mountDir, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
				require.NoError(t, os.WriteFile(fullPath, contents, 0o644))
			}
			require.NoError(t, os.MkdirAll(filepath.Join(mountDir, "empty-dir"), 0o755))
			require.NoError(t, mount.CleanClose())

			if tt.newPartSize > tt.oldSize {
				require.NoError(t, os.Truncate(diskPath, int64(tt.newPartSize)))
				require.NoError(t, loopback.RefreshDiskSize())
			}

			require.NoError(t, resizeVfat(devicePath, devicePath, tt.newFsSize, buildDir))

			if tt.newPartSize < tt.oldSize {
				require.NoError(t, os.Truncate(diskPath, int64(tt.newPartSize)))
				require.NoError(t, loopback.RefreshDiskSize())
			}

			newUuid, err := diskutils.ReadFileSystemUuid(devicePath, devicePath)
			require.NoError(t, err)
			assert.Equal(t, blkidUuid, newUuid)
			label, err := diskutils.ReadFileSystemLabel(devicePath, devicePath)
			require.NoError(t, err)
			assert.Equal(t, tt.label, label)

			expectedSize := tt.newFsSize
			if expectedSize == 0 {
				expectedSize = tt.newPartSize
			}
			size, _, err := getPartitionsFilesystemSize(buildDir, devicePath, "vfat")
			require.NoError(t, err)
			// The reported size excludes FAT metadata.
			assert.GreaterOrEqual(t, size, expectedSize*9/10)
			assert.LessOrEqual(t, size, expectedSize)

			mount, err = safemount.NewMount(devicePath, mountDir, "vfat", unix.MS_RDONLY, "", true)
			require.NoError(t, err)
			defer mount.Close()
			for path, contents := range files {
				actual, err := os.ReadFile(filepath.Join(mountDir, path))
				require.NoError(t, err)
				assert.Equal(t, contents, actual, path)
			}
			info, err := os.Stat(filepath.Join(mountDir, "empty-dir"))
			require.NoError(t, err)
			assert.True(t, info.IsDir())
			require.NoError(t, mount.CleanClose())

			assert.NoFileExists(t, filepath.Join(buildDir, "vfat.raw"))
			assert.NoDirExists(t, filepath.Join(buildDir, "vfat-old"))
			assert.NoDirExists(t, filepath.Join(buildDir, "vfat-new"))
			require.NoError(t, loopback.CleanClose())
		})
	}
}

func TestResizeVfatUnalignedSize(t *testing.T) {
	err := resizeVfat("nonexistent-disk", "nonexistent-partition", diskutils.KiB+1, t.TempDir())
	require.EqualError(t, err,
		"vfat filesystem size is not aligned to 1 KiB (path='nonexistent-partition', size='1025')")
}
