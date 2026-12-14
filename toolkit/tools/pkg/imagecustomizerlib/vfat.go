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

// Grows a vfat filesystem within a partition.
// It's not really possible to resize a vfat partition, especially if the size change necessitates a format change
// between FAT12, FAT16, and FAT32. So, this function saves off a copy of the partition, creates a new filesystem in its
// place, and then copies the files from the old one to the new one.
func growVfat(diskDevicePath string, partitionDevPath string, oldFileSystemSize uint64, newFilesystemSize uint64,
	buildDir string,
) error {
	if newFilesystemSize != 0 {
		//   mkfs.vfat uses the partition size instead of the filesystem size to determine which format (FAT12, FAT16,
		// FAT32) to use. So, creating the filesystem can fail if chosen format is inappropriate for the filesystem
		// size. So, we'd have to reimplement the logic manually so that it is based on the filesystem size instead of
		// the partition size.
		//   However, this is only needed by inline verity, which is very unlikely to be used with a vfat partition.
		// Hence, just error out.
		return fmt.Errorf("creating vfat filesystem smaller than the partition has not been implemented")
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

	err = diskutils.CopyBlockDeviceBytesToFile(partitionDevPath, oldPartitionFilePath, int64(oldFileSystemSize))
	if err != nil {
		return fmt.Errorf("failed to make backup of vfat partition:\n%w", err)
	}

	oldLoopback, err := safeloopback.NewLoopback(oldPartitionFilePath)
	if err != nil {
		return err
	}
	defer oldLoopback.Close()

	oldMountDir := filepath.Join(buildDir, "vfat-old")
	oldMount, err := safemount.NewMount(oldLoopback.DevicePath(), oldMountDir, "vfat", unix.MS_RDONLY, "utf8=1",
		true /*makeAndDeleteDir*/)
	if err != nil {
		return err
	}
	defer oldMount.Close()

	mkfsUuid := strings.ReplaceAll(uuid, "-", "")
	if mkfsUuid == "" {
		// blkid will return an empty string if the UUID is all zeros.
		// mkfs.vfat will use a new random UUID if -i is ommitted and will report an error if the value is empty.
		mkfsUuid = "00000000"
	}
	args := []string{"--timeout", "5", diskDevicePath, "mkfs.vfat", "-i", mkfsUuid}
	if label != "" {
		args = append(args, "-n", label)
	}
	args = append(args, partitionDevPath)

	err = shell.NewExecBuilder("flock", args...).Execute()
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrFailedToResizeFileSystem, partitionDevPath, err)
	}

	newMountDir := filepath.Join(buildDir, "vfat-new")
	newMount, err := safemount.NewMount(partitionDevPath, newMountDir, "vfat", 0, "utf8=1", true /*makeAndDeleteDir*/)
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
