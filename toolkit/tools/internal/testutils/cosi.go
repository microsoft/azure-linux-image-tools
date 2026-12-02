// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package testutils

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
)

func ConnectToCosi(rootMountPoint string, cosiExtractDir string, includeDefaultMounts bool, mounts []MountPoint,
) (*CosiConnection, error) {
	ok := false
	connection := &CosiConnection{
		partStats:         map[int]os.FileInfo{},
		zstStats:          map[int]os.FileInfo{},
		partitionDevPaths: map[int]string{},
	}
	defer func() {
		if !ok {
			connection.Close()
		}
	}()

	mountPoints := []*safechroot.MountPoint(nil)
	for _, mount := range mounts {
		devPath, err := openCosiPartitionLoopback(cosiExtractDir, mount.PartitionNum, connection)
		if err != nil {
			return nil, err
		}

		hashDevPath := ""
		if mount.Verity != nil {
			hashDevPath = devPath
			if mount.Verity.HashPartitionNum != mount.PartitionNum {
				hashDevPath, err = openCosiPartitionLoopback(cosiExtractDir, mount.Verity.HashPartitionNum, connection)
				if err != nil {
					return nil, err
				}
			}
		}

		mountPoint, verityDevice, err := createChrootMountPoint(mount, devPath, hashDevPath)
		if err != nil {
			return nil, err
		}

		if verityDevice != nil {
			connection.ownedResources = append(connection.ownedResources, verityDevice)
		}
		mountPoints = append(mountPoints, mountPoint)
	}

	chroot := safechroot.NewChroot(rootMountPoint, false /*isExistingDir*/)
	err := chroot.Initialize("", nil, mountPoints, includeDefaultMounts)
	if err != nil {
		return nil, err
	}
	connection.chroot = chroot

	ok = true
	return connection, nil
}

func openCosiPartitionLoopback(cosiExtractDir string, partitionNum int, connection *CosiConnection,
) (string, error) {
	partZstFilePath := filepath.Join(cosiExtractDir, fmt.Sprintf("image_%d.raw.zst", partitionNum))
	partFilePath := filepath.Join(cosiExtractDir, fmt.Sprintf("image_%d.raw", partitionNum))

	zstStat, err := os.Stat(partZstFilePath)
	if err != nil {
		return "", err
	}
	connection.zstStats[partitionNum] = zstStat

	partStat, err := os.Stat(partFilePath)
	if err != nil {
		return "", err
	}
	connection.partStats[partitionNum] = partStat

	loopback, err := safeloopback.NewLoopback(partFilePath)
	if err != nil {
		return "", err
	}
	connection.loopbacks = append(connection.loopbacks, loopback)
	connection.partitionDevPaths[partitionNum] = loopback.DevicePath()

	return loopback.DevicePath(), nil
}
