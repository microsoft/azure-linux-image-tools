// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package testutils

import (
	"fmt"
	"os"
	"slices"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
)

type CosiConnection struct {
	loopbacks         []*safeloopback.Loopback
	ownedResources    []imageconnection.Close
	chroot            *safechroot.Chroot
	partStats         map[int]os.FileInfo
	zstStats          map[int]os.FileInfo
	partitionDevPaths map[int]string
}

func (c *CosiConnection) CleanClose() error {
	if c.chroot != nil {
		err := c.chroot.Close()
		if err != nil {
			return err
		}

		c.chroot = nil
	}

	for len(c.ownedResources) > 0 {
		resource := c.ownedResources[len(c.ownedResources)-1]
		err := resource.CleanClose()
		if err != nil {
			return fmt.Errorf("failed to remove image connection resource:\n%w", err)
		}

		c.ownedResources = c.ownedResources[:len(c.ownedResources)-1]
	}

	for len(c.loopbacks) > 0 {
		loopback := c.loopbacks[len(c.loopbacks)-1]
		err := loopback.CleanClose()
		if err != nil {
			return err
		}

		c.loopbacks = c.loopbacks[:len(c.loopbacks)-1]
	}

	return nil
}

func (c *CosiConnection) Close() {
	if c.chroot != nil {
		c.chroot.Close()
		c.chroot = nil
	}

	for _, resource := range slices.Backward(c.ownedResources) {
		resource.Close()
	}
	c.ownedResources = nil

	for _, loopback := range slices.Backward(c.loopbacks) {
		loopback.Close()
	}
	c.loopbacks = nil
}

func (c *CosiConnection) PartitionDevPath(partitionNum int) string {
	return c.partitionDevPaths[partitionNum]
}

func (c *CosiConnection) PartStat(partitionNum int) os.FileInfo {
	return c.partStats[partitionNum]
}

func (c *CosiConnection) ZstStat(partitionNum int) os.FileInfo {
	return c.zstStats[partitionNum]
}
