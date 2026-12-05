// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safemount"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"golang.org/x/sys/unix"
)

// Resizes a vfat partition.
// It's not really possible to resize a vfat partition, especially if the size change necessitates a format change
// between FAT12, FAT16, and FAT32. So, this function saves off a copy of the partition, creates a new filesystem in its
// place, and then copies the files from the old one to the new one.
func resizeVfat(diskDevicePath string, partitionDevPath string, newFilesystemSize uint64, buildDir string) error {
	// TODO: This doesn't handle the shrink case correctly because mkfs.vfat uses the partition size to pick the FAT format.
	// :-(

	newFilesystemSizeKiB := newFilesystemSize / diskutils.KiB
	if newFilesystemSize%diskutils.KiB != 0 {
		return fmt.Errorf("vfat filesystem size is not aligned to 1 KiB (path='%s', size='%d')",
			partitionDevPath, newFilesystemSize)
	}

	uuid, err := diskutils.ReadFileSystemUuid(diskDevicePath, partitionDevPath)
	if err != nil {
		return err
	}

	label, err := diskutils.ReadFileSystemLabel(diskDevicePath, partitionDevPath)
	if err != nil {
		return err
	}

	oldPartitionFilePath := filepath.Join(buildDir, "vfat.raw")
	defer os.Remove(oldPartitionFilePath)

	err = copyBlockDeviceToFile(partitionDevPath, oldPartitionFilePath)
	if err != nil {
		return fmt.Errorf("failed to make backup of vfat partition:\n%w", err)
	}

	oldLoopback, err := safeloopback.NewLoopback(oldPartitionFilePath)
	if err != nil {
		return err
	}
	defer oldLoopback.Close()

	oldMountDir := filepath.Join(buildDir, "vfat-old")
	oldMount, err := safemount.NewMount(oldLoopback.DevicePath(), oldMountDir, "vfat", unix.MS_RDONLY, "",
		true /*makeAndDeleteDir*/)
	if err != nil {
		return err
	}
	defer oldMount.Close()

	args := []string{"--timeout", "5", diskDevicePath, "mkfs.vfat", "-i", strings.ReplaceAll(uuid, "-", "")}
	if label != "" {
		args = append(args, "-n", label)
	}
	args = append(args, partitionDevPath)
	if newFilesystemSize != 0 {
		args = append(args, fmt.Sprintf("%d", newFilesystemSizeKiB))
	}

	err = shell.NewExecBuilder("flock", args...).Execute()
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrFailedToResizeFileSystem, partitionDevPath, err)
	}

	newMountDir := filepath.Join(buildDir, "vfat-new")
	newMount, err := safemount.NewMount(partitionDevPath, newMountDir, "vfat", 0, "", true /*makeAndDeleteDir*/)
	if err != nil {
		return err
	}
	defer newMount.Close()

	err = copyPartitionFiles(oldMount.Target()+"/.", newMount.Target())
	if err != nil {
		return err
	}

	err = newMount.CleanClose()
	if err != nil {
		return err
	}

	err = oldMount.CleanClose()
	if err != nil {
		return err
	}

	err = oldLoopback.CleanClose()
	if err != nil {
		return err
	}

	return nil
}
