// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/mathutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safemount"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/sliceutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/verityutils"
	"go.opentelemetry.io/otel"
	"golang.org/x/sys/unix"
)

var (
	ErrResizePartMultiSpecified               = NewImageCustomizerError("Partitions:ResizePartMultiSpecified", "partition specified multiple times for resize")
	ErrResizeLastPartition                    = NewImageCustomizerError("Partitions:ResizeLastPartition", "failed to resize last partition in disk")
	ErrDiskSizeNotMultipleOfSectorSize        = NewImageCustomizerError("Partitions:DiskSizeNotMultipleOfSectorSize", "disk file size is not a multiple of the sector size")
	ErrDiskFileResizeFailed                   = NewImageCustomizerError("Partitions:DiskFileResizeFailed", "failed to resize the disk file")
	ErrPartitionResizeFailed                  = NewImageCustomizerError("Partitions:PartitionResizeFailed", "failed to resize partition")
	ErrPartitionResizeAndMoveFailed           = NewImageCustomizerError("Partitions:PartitionResizeFailed", "failed to resize and/or move partition")
	ErrAdvancedPartitionResizeNotImplemented  = NewImageCustomizerError("Partitions:AdvancedPartitionResizeNotImplemented", "cannot yet resize partitions other than the last partition")
	ErrFileSystemResizeNotSupported           = NewImageCustomizerError("Partitions:FileSystemResizeNotSupported", "resizing filesystem is not supported")
	ErrResizeShrinkPartitionsNotSupported     = NewImageCustomizerError("Partitions:ResizeShrinkPartitionsNotSupported", "shrinking partitions during disk resize is not supported")
	ErrResizeShrinkDiskNotSupported           = NewImageCustomizerError("Partitions:ResizeShrinkDiskNotSupported", "shrinking disk during disk resize is not supported")
	ErrReadFileSystemSizeFailed               = NewImageCustomizerError("Partitions:ReadFileSystemSizeFailed", "failed to read filesystem size")
	ErrDiskResizeResolveFailed                = NewImageCustomizerError("Partitions:ResizeResolveFailed", "failed to resolve disk resize operation")
	ErrDiskResizeFindPartitionFailed          = NewImageCustomizerError("Partitions:ResizeFindPartitionFailed", "failed to find partition")
	ErrDiskResizeFindTooManyPartitions        = NewImageCustomizerError("Partitions:ResizeFindTooManyPartitions", "partition reference matches more than 1 partition")
	ErrDiskResizeFailedToCreatePartitionTable = NewImageCustomizerError("Partitions:DiskResizeFailedToCreatePartitionTable", "failed to create partition table")
	ErrDiskResizePartitionCopyFailed          = NewImageCustomizerError("Partitions:DiskResizePartitionCopyFailed", "failed to copy partition to the new disk")
	ErrDiskResizeCannotMoveBiosBootPartition  = NewImageCustomizerError("Partitions:DiskResizeCannotMoveBiosBootPartition", "cannot move bios boot partition")
	ErrCannotResizeReadonlyVerityPartition    = NewImageCustomizerError("Partitions:CannotResizeReadonlyVerityPartition", "cannot resize verity data partition without '.storage.reinitializeVerity' set to 'all'")
	ErrFileSystemSizeNotMultipleOfBlockSize   = NewImageCustomizerError("Partitions:FileSystemSizeNotMultipleOfBlockSize", "new filesystem size is not a multiple of the block size")
	ErrFailedToResizeFileSystem               = NewImageCustomizerError("Partitions:FailedToResizeFileSystem", "failed to resize filesystem")
)

func resizeDiskAndPartitions(ctx context.Context, reinitializeVerity imagecustomizerapi.ReinitializeVerityType,
	osImageConnection *osImageConnection, buildDir string, resizeConfig imagecustomizerapi.ResizeDisk,
) error {
	logger.Log.Infof("Resize disk and partitions")

	_, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "resize_disk")
	defer span.End()

	imageFile, err := os.OpenFile(osImageConnection.Loopback().DiskFilePath(), os.O_RDWR, os.ModePerm)
	if err != nil {
		return err
	}

	err = resizeDiskAndPartitionsHelper(reinitializeVerity, osImageConnection, imageFile, buildDir, resizeConfig)
	if err != nil {
		return err
	}

	err = imageFile.Close()
	if err != nil {
		return err
	}

	return nil
}

func resizeDiskAndPartitionsHelper(reinitializeVerity imagecustomizerapi.ReinitializeVerityType,
	osImageConnection *osImageConnection, imageFile *os.File, buildDir string,
	resizeConfig imagecustomizerapi.ResizeDisk,
) error {
	loopback := osImageConnection.Loopback()

	imageFileInfo, err := imageFile.Stat()
	if err != nil {
		return err
	}

	diskSize := imageFileInfo.Size()

	partitionTablePtr, err := diskutils.ReadDiskPartitionTable(loopback.DevicePath())
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrGptExtractReadTable, loopback.DevicePath(), err)
	}

	if partitionTablePtr == nil {
		return fmt.Errorf("%w (file='%s')", ErrGptExtractNoTable, loopback.DiskFilePath())
	}

	partitionTable := *partitionTablePtr

	gptHeaderSize, err := readGptHeaderSize(loopback.DevicePath(), partitionTable.SectorSize)
	if err != nil {
		return err
	}

	// Subtract the MBR header sector.
	gptFooterSize := gptHeaderSize - uint64(partitionTable.SectorSize)

	if diskSize%int64(partitionTable.SectorSize) != 0 {
		return fmt.Errorf("%w (file='%s', diskSize=%d, sectorSize=%d)", ErrDiskSizeNotMultipleOfSectorSize,
			loopback.DiskFilePath(), diskSize, partitionTable.SectorSize)
	}

	lastPartIndex, _, err := findLastPartition(partitionTable)
	if err != nil {
		return err
	}

	// Calculate the resize operation.
	var newPartSizes map[int]uint64

	switch {
	case len(resizeConfig.Partitions) > 0:
		newPartSizes, err = resolveResizeWithPartitions(resizeConfig, partitionTable, lastPartIndex,
			osImageConnection.verityMetadata, buildDir)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrDiskResizeResolveFailed, err)
		}

	case resizeConfig.DiskSize != nil:
		newPartSizes, err = resolveResizeWithDiskSize(uint64(*resizeConfig.DiskSize), partitionTable, lastPartIndex,
			diskSize, gptFooterSize)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrDiskResizeResolveFailed, err)
		}

	default:
		// Not possible, since it should be pre-checked by ResizeConfig.IsValid().
		return fmt.Errorf("empty diskResize config")
	}

	if len(newPartSizes) == 0 {
		// Nothing to do.
		logger.Log.Infof("No disk/partitions resize needed")
		return nil
	}

	// Validate resize.
	newVerityMetadata, newFilesystemSizes, err := resolveResizeVerityPartitions(reinitializeVerity,
		osImageConnection.verityMetadata, partitionTable, newPartSizes)
	if err != nil {
		return err
	}

	// Do the resize operation.
	if len(newPartSizes) == 1 {
		newPartSize, isLastPart := newPartSizes[lastPartIndex]
		if isLastPart {
			// Note: The default value of 0 is interpreted as the filesytem filling the entire partition. So, it is fine
			// if 'index' is not in 'newFilesystemSizes'.
			newFilesystemSize := newFilesystemSizes[lastPartIndex]

			// Expand the disk and the last partition.
			err := resizeDiskLastPartition(loopback, imageFile, diskSize, newPartSize,
				newFilesystemSize, lastPartIndex, partitionTable, gptFooterSize, buildDir)
			if err != nil {
				return fmt.Errorf("%w:\n%w", ErrResizeLastPartition, err)
			}

			osImageConnection.verityMetadata = newVerityMetadata
			return nil
		}
	}

	err = doDiskAndPartitionsResize(loopback, imageFile, partitionTable, diskSize, newPartSizes,
		newFilesystemSizes, gptHeaderSize, gptFooterSize, buildDir)
	if err != nil {
		return err
	}

	osImageConnection.verityMetadata = newVerityMetadata
	return nil
}

// Calculate the disk resize that expands expands the last partition and the disk size to contain the last partition.
func resolveResizeWithPartitions(resizeConfig imagecustomizerapi.ResizeDisk, partitionTable diskutils.PartitionTable,
	lastPartIndex int, verityMetadata []verityDeviceMetadata, buildDir string,
) (map[int]uint64, error) {
	newPartSizes := make(map[int]uint64)

	for _, resizePartConfig := range resizeConfig.Partitions {
		partIndex, err := resolvePartitionForResizeOp(resizePartConfig, partitionTable, lastPartIndex)
		if err != nil {
			return nil, err
		}

		_, alreadySeen := newPartSizes[partIndex]
		if alreadySeen {
			return nil, fmt.Errorf("%w (ref=%s')", ErrResizePartMultiSpecified, resizePartConfig.Ref)
		}

		update, newPartSize, err := calcNewPartitionSize(resizePartConfig, partitionTable.Partitions[partIndex],
			partitionTable.SectorSize, verityMetadata, buildDir)
		if err != nil {
			return nil, err
		}

		if !update {
			// Nothing to do.
			continue
		}

		newPartSizes[partIndex] = newPartSize
	}

	return newPartSizes, nil
}

// Calculate the disk resize that expands the size of the disk and the last partition to fill the disk size.
func resolveResizeWithDiskSize(newDiskSize uint64, partitionTable diskutils.PartitionTable,
	lastPartIndex int, diskSize int64, gptFooterSize uint64,
) (map[int]uint64, error) {
	newPartSizes := make(map[int]uint64)

	if newDiskSize < uint64(diskSize) {
		return nil, fmt.Errorf("%w (currSize=%s, newSize=%s)", ErrResizeShrinkDiskNotSupported,
			diskutils.HumanReadable(diskSize), diskutils.HumanReadable(newDiskSize))
	}
	if newDiskSize == uint64(diskSize) {
		// Nothing to do.
		return newPartSizes, nil
	}

	lastPartInfo := partitionTable.Partitions[lastPartIndex]
	lastPartSize := uint64(lastPartInfo.Size) * uint64(partitionTable.SectorSize)
	lastPartStart := uint64(lastPartInfo.Start) * uint64(partitionTable.SectorSize)

	newLastPartSize := newDiskSize - uint64(gptFooterSize) - lastPartStart
	newLastPartSize = mathutils.RoundDown(newLastPartSize, imagecustomizerapi.DefaultPartitionAlignment)

	if newLastPartSize < lastPartSize {
		return nil, fmt.Errorf("%w (currSize=%s, newSize=%s)", ErrResizeShrinkPartitionsNotSupported,
			diskutils.HumanReadable(lastPartSize), diskutils.HumanReadable(newLastPartSize))
	}

	if newLastPartSize == lastPartSize {
		// Nothing to do.
		return newPartSizes, nil
	}

	newPartSizes[lastPartIndex] = newLastPartSize
	return newPartSizes, nil
}

// Checks if any of the resized partitions are a verity partition. If any are, ensure reinitializeVerity is enabled.
// Also, if inline verity is being used, calculate the new size of the data filesystem.
func resolveResizeVerityPartitions(reinitializeVerity imagecustomizerapi.ReinitializeVerityType,
	verityMetadata []verityDeviceMetadata, partitionTable diskutils.PartitionTable, newPartSizes map[int]uint64,
) ([]verityDeviceMetadata, map[int]uint64, error) {
	partUuidsToIndex := map[string]int{}
	for i, partInfo := range partitionTable.Partitions {
		partUuidsToIndex[strings.ToLower(partInfo.PartUuid)] = i
	}

	newFilesystemSizes := map[int]uint64{}
	newVerityMetadata := []verityDeviceMetadata(nil)
	for i := range verityMetadata {
		verityInfo := verityMetadata[i]

		partIndex, foundPartIndex := partUuidsToIndex[verityInfo.dataPartUuid]
		if !foundPartIndex {
			// Shouldn't happen this this is checked during partition layout discovery.
			return nil, nil, fmt.Errorf("verity data partition not found in partition table (partuuid='%s')",
				verityInfo.dataPartUuid)
		}

		newDataPartSize, dataPartResized := newPartSizes[partIndex]
		if !dataPartResized {
			// Data partition is not resized. So, no special handling is needed.
			// Note: We don't need to check if a hash partition is resized since they are allowed to be larger than the
			// hash tree they contain. So, it shouldn't invalidate the hash tree to expand the partition.
			newVerityMetadata = append(newVerityMetadata, verityInfo)
			continue
		}

		// Ensure reinitializeVerity is enabled.
		if reinitializeVerity != imagecustomizerapi.ReinitializeVerityTypeAll {
			return nil, nil, fmt.Errorf("%w (name=%s)", ErrCannotResizeReadonlyVerityPartition, verityInfo.name)
		}

		newVerityInfo := verityInfo
		if verityInfo.formatSettings.IsInlineVerity() {
			// Calculate the new size of the data filesystem.
			newDataSize, err := imagecustomizerapi.CalculateInlineVerityDataSize(newDataPartSize,
				verityInfo.formatSettings.dataBlockSizeBytes, verityInfo.formatSettings.hashBlockSizeBytes,
				verityInfo.formatSettings.hashAlgorithm)
			if err != nil {
				return nil, nil, err
			}

			if newDataSize < verityInfo.formatSettings.dataSizeBytes {
				// Safety check in case the size alignment rounding math does something funky.
				// This can only theoretically trigger if the base image has unaligned partitions and the partition size
				// increase is very small.
				err = fmt.Errorf("new inline verity partition data size is smaller than existing data size (existingSize=%s, newSize=%s, name=%s)",
					diskutils.HumanReadable(verityInfo.formatSettings.dataSizeBytes),
					diskutils.HumanReadable(newDataSize),
					verityInfo.name)
				return nil, nil, err
			}

			newVerityInfo.formatSettings.dataSizeBytes = newDataSize
			newVerityInfo.formatSettings.hashOffsetBytes = newDataSize

			newFilesystemSizes[partIndex] = newDataSize
		} else {
			// Verity is not inline.
			// Ensure the hash tree covers the partition's new size.
			newVerityInfo.formatSettings.dataSizeBytes = 0
		}

		newVerityMetadata = append(newVerityMetadata, newVerityInfo)
	}

	return newVerityMetadata, newFilesystemSizes, nil
}

// Perform a disk resize the expands the size of the disk and the last partition.
// This is a special case since it can be performed without moving data.
func resizeDiskLastPartition(loopback *safeloopback.Loopback, imageFile *os.File, diskSize int64,
	newLastPartSize uint64, newFilesystemSize uint64, lastPartIndex int, partitionTable diskutils.PartitionTable,
	gptFooterSize uint64, buildDir string,
) error {
	lastPartInfo := partitionTable.Partitions[lastPartIndex]

	newLastPartSizeInSectors := newLastPartSize / uint64(partitionTable.SectorSize)
	if newLastPartSize%uint64(partitionTable.SectorSize) != 0 {
		// Shouldn't happen, since the size should be rounded up to DefaultPartitionAlignment, which should be a
		// multiple of the sector size.
		return fmt.Errorf("new partition size is not a multiple of the sector size (partSize=%d, sectorSize=%d)",
			newLastPartSize, partitionTable.SectorSize)
	}

	oldLastPartSize := lastPartInfo.Size * int64(partitionTable.SectorSize)
	newLastPartEnd := (uint64(lastPartInfo.Start) + newLastPartSizeInSectors) * uint64(partitionTable.SectorSize)

	newDiskSize := newLastPartEnd + gptFooterSize
	newDiskSize = mathutils.RoundUp(newDiskSize, imagecustomizerapi.DefaultPartitionAlignment)
	// Don't let the disk shrink, since it would complicate the implementation.
	newDiskSize = max(uint64(diskSize), newDiskSize)

	logger.Log.Infof("Disk size: %s", diskSizeCompareStr(diskSize, int64(newDiskSize)))
	logger.Log.Infof("Last partition: Size: %s",
		diskSizeCompareStr(oldLastPartSize, int64(newLastPartSize)))

	err := resizeDisk(loopback, imageFile, newDiskSize)
	if err != nil {
		return err
	}

	// Resize the last partition.
	err = growPartitionSize(loopback.DevicePath(), lastPartInfo.Path, newLastPartSizeInSectors, uint64(oldLastPartSize),
		newFilesystemSize, lastPartInfo.FileSystemType, buildDir)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrPartitionResizeFailed, err)
	}

	return nil
}

func resizeDisk(loopback *safeloopback.Loopback, imageFile *os.File, newDiskSize uint64) error {
	// Resize the disk.
	err := imageFile.Truncate(int64(newDiskSize))
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrDiskFileResizeFailed, err)
	}

	// Update the size of the loopback block device to match the new file size.
	err = loopback.RefreshDiskSize()
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrDiskFileResizeFailed, err)
	}

	return nil
}

// Resize the disk and partitions, where any partition can be resized so partitions may need to be moved around.
func doDiskAndPartitionsResize(loopback *safeloopback.Loopback, imageFile *os.File, partitionTable diskutils.PartitionTable,
	diskSize int64, newPartSizes map[int]uint64, newFilesystemSizes map[int]uint64,
	gptHeaderSize uint64, gptFooterSize uint64, buildDir string,
) error {
	sortedPartitionIndexes := getSortedPartitionIndexes(partitionTable)

	newPartitionTable, newDiskSize, err := resolveResizeDiskAdvanced(partitionTable, newPartSizes, diskSize,
		gptHeaderSize, gptFooterSize, sortedPartitionIndexes)
	if err != nil {
		return err
	}

	sectorSize := int64(partitionTable.SectorSize)

	logger.Log.Infof("Disk size: %s", diskSizeCompareStr(diskSize, int64(newDiskSize)))
	for i := range partitionTable.Partitions {
		oldPart := partitionTable.Partitions[i]
		newPart := newPartitionTable.Partitions[i]

		logger.Log.Infof("Partition (%s): Start: %s, Size: %s", newPart.Path,
			diskSizeCompareStr(oldPart.Start*sectorSize, newPart.Start*sectorSize),
			diskSizeCompareStr(oldPart.Size*sectorSize, newPart.Size*sectorSize))
	}

	err = resizeDisk(loopback, imageFile, newDiskSize)
	if err != nil {
		return err
	}

	err = moveAndGrowPartitions(loopback.DevicePath(), partitionTable, newPartitionTable, newFilesystemSizes,
		sortedPartitionIndexes, buildDir)
	if err != nil {
		return err
	}

	return nil
}

func diskSizeCompareStr(oldSize, newSize int64) string {
	if oldSize == newSize {
		return diskutils.HumanReadable(oldSize)
	} else {
		return fmt.Sprintf("%s -> %s", diskutils.HumanReadable(oldSize), diskutils.HumanReadable(newSize))
	}
}

// Get the list of partition indexes in the order of the physical disk layout.
// Some distros (e.g. Ubuntu) have a physical disk order that is different from the table order.
func getSortedPartitionIndexes(partitionTable diskutils.PartitionTable) []int {
	indexes := []int(nil)
	for i := range partitionTable.Partitions {
		indexes = append(indexes, i)
	}

	sortedPartitionIndexes := slices.SortedFunc(slices.Values(indexes),
		func(a, b int) int {
			return cmp.Compare(partitionTable.Partitions[a].Start, partitionTable.Partitions[b].Start)
		})

	return sortedPartitionIndexes
}

// Calculate the new partition layout.
func resolveResizeDiskAdvanced(partitionTable diskutils.PartitionTable, newPartSizes map[int]uint64,
	diskSize int64, gptHeaderSize uint64, gptFooterSize uint64, sortedPartitionIndexes []int,
) (diskutils.PartitionTable, uint64, error) {
	alignmentSize := int64(imagecustomizerapi.DefaultPartitionAlignment)
	sectorSize := int64(partitionTable.SectorSize)
	alignmentSectors := alignmentSize / sectorSize
	if alignmentSize%sectorSize != 0 {
		// Shouldn't happen since alignment size is 1 MiB and sector size is either 512 or 4 KiB.
		err := fmt.Errorf("default partition alignment size is not a multiple of the sector size (alignment=%d, sector=%d)",
			alignmentSize, sectorSize)
		return diskutils.PartitionTable{}, 0, err
	}

	// GPT header.
	if partitionTable.FirstLba < int64(gptHeaderSize)/sectorSize {
		err := fmt.Errorf("invalid disk: FirstUsableLba smaller than GPT header size")
		return diskutils.PartitionTable{}, 0, err
	}

	nextSector := partitionTable.FirstLba

	// Assign partition sectors.
	newPartitions := make([]diskutils.PartitionTablePartition, len(partitionTable.Partitions))
	for _, index := range sortedPartitionIndexes {
		partition := partitionTable.Partitions[index]
		newPartition := partition

		if partition.Start < nextSector {
			// We can't give the partition its original location.
			// So, we need to move it.

			if partition.PartTypeUuid == imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeBiosGrub] {
				// This is a BIOS boot partition. It's location is hardcoded inside the MBR boot code.
				// So, it can't be moved.
				err := fmt.Errorf("%w (oldStart=%s, newStart=%s)", ErrDiskResizeCannotMoveBiosBootPartition,
					diskutils.HumanReadable(partition.Start*sectorSize),
					diskutils.HumanReadable(nextSector*sectorSize))
				return diskutils.PartitionTable{}, 0, err
			}

			newPartition.Start = mathutils.RoundUp(nextSector, alignmentSectors)
		}

		// Check if this partition has been given a new size.
		if newSize, hasNewSize := newPartSizes[index]; hasNewSize {
			newPartSizeInSectors := newSize / uint64(sectorSize)
			if newSize%uint64(sectorSize) != 0 {
				// Shouldn't happen, since the size should be rounded up to DefaultPartitionAlignment, which should be a
				// multiple of the sector size.
				err := fmt.Errorf("new partition size is not a multiple of the sector size (partSize=%d, sectorSize=%d)",
					newSize, sectorSize)
				return diskutils.PartitionTable{}, 0, err
			}

			newPartition.Size = int64(newPartSizeInSectors)
		}

		nextSector = newPartition.Start + newPartition.Size
		newPartitions[index] = newPartition
	}

	// GPT footer.
	nextSector += mathutils.DivRoundUp(int64(gptFooterSize), sectorSize)
	newDiskSize := mathutils.RoundUp(nextSector*sectorSize, alignmentSize)

	// Don't let the disk shrink, since it would complicate the implementation.
	newDiskSize = max(diskSize, newDiskSize)

	// Create new partition table.
	newPartitionTable := partitionTable
	newPartitionTable.Partitions = newPartitions

	return newPartitionTable, uint64(newDiskSize), nil
}

func moveAndGrowPartitions(devicePath string, oldPartitionTable, newPartitionTable diskutils.PartitionTable,
	newFilesystemSizes map[int]uint64, sortedPartitionIndexes []int, buildDir string,
) error {
	// Process the partitions backwards, so that the later partitions move out of the way of earlier partitions.
	for _, index := range slices.Backward(sortedPartitionIndexes) {
		oldPartInfo := oldPartitionTable.Partitions[index]
		newPartInfo := newPartitionTable.Partitions[index]

		// Note: The default value of 0 is interpreted as the filesytem filling the entire partition. So, it is fine if
		// 'index' is not in 'newFilesystemSizes'.
		newFilesystemSize := newFilesystemSizes[index]
		oldFileSystemSize := uint64(oldPartInfo.Size) * uint64(oldPartitionTable.SectorSize)

		err := moveAndGrowPartition(devicePath, oldPartInfo, newPartInfo, oldFileSystemSize, newFilesystemSize,
			buildDir)
		if err != nil {
			return fmt.Errorf("%w (partition='%s'):\n%w", ErrPartitionResizeAndMoveFailed, newPartInfo.Path, err)
		}
	}

	return nil
}

func moveAndGrowPartition(devicePath string, oldPartInfo, newPartInfo diskutils.PartitionTablePartition,
	oldFileSystemSize uint64, newFilesystemSize uint64, buildDir string,
) error {
	if oldPartInfo.Size == newPartInfo.Size && oldPartInfo.Start == newPartInfo.Start {
		// Nothing to do.
		return nil
	}

	// Note: sfdisk will also fix the GPT footer's location (if needed) at the same time.
	if oldPartInfo.Start != newPartInfo.Start {
		// Resize and move the partition.
		err := diskutils.ResizeAndMovePartition(newPartInfo.Path, devicePath, uint64(newPartInfo.Start),
			uint64(newPartInfo.Size))
		if err != nil {
			return err
		}
	} else {
		// Resize the partition.
		err := diskutils.ResizePartition(newPartInfo.Path, devicePath, uint64(newPartInfo.Size))
		if err != nil {
			return err
		}
	}

	if oldPartInfo.Size != newPartInfo.Size {
		// Resize the filesystem.
		err := growFileSystem(devicePath, newPartInfo.Path, newPartInfo.FileSystemType, oldFileSystemSize,
			newFilesystemSize, buildDir)
		if err != nil {
			return err
		}
	}

	return nil
}

// Grow the size of a partition and the filesystem on that partition.
func growPartitionSize(devicePath string, partPath string, newPartSizeInSectors uint64, oldFileSystemSize uint64,
	newFilesystemSize uint64, partFileSystemType string, buildDir string,
) error {
	// Resize the partition.
	// Note: sfdisk will also fix the GPT footer's location at the same time.
	err := diskutils.ResizePartition(partPath, devicePath, newPartSizeInSectors)
	if err != nil {
		return err
	}

	// Resize the filesystem.
	err = growFileSystem(devicePath, partPath, partFileSystemType, oldFileSystemSize, newFilesystemSize, buildDir)
	if err != nil {
		return err
	}

	return nil
}

// Grow a filesystem.
func growFileSystem(diskDevicePath string, partitionPath string, fileSystemType string, oldFileSystemSize uint64,
	newFilesystemSize uint64, buildDir string,
) error {
	// Note: For inline verity, the existing verity hash tree does not need to be moved since it will be invalidated
	// anyway and therefore needs to be completely rewritten.

	switch fileSystemType {
	case "ext4":
		return growExt4(diskDevicePath, partitionPath, newFilesystemSize)

	case "xfs":
		return growXfs(diskDevicePath, partitionPath, newFilesystemSize, buildDir)

	case "btrfs":
		return growBtrfs(diskDevicePath, partitionPath, newFilesystemSize, buildDir)

	case "vfat":
		return growVfat(diskDevicePath, partitionPath, oldFileSystemSize, newFilesystemSize, buildDir)

	case "DM_verity_hash":
		// Nothing to do.
		// If the verity data partition is not being resized, then expanding the partition will not invalidate the tree.
		// If the verity data partition is being resized, then the verity hash tree will be completely rewritten later
		// on.
		return nil

	default:
		return fmt.Errorf("%w (type='%s')", ErrFileSystemResizeNotSupported, fileSystemType)
	}
}

// Grow an ext4 filesystem.
func growExt4(diskDevicePath string, partitionPath string, newFilesystemSize uint64) error {
	// resize2fs requires e2fsck to be called before resize2fs is called.
	err := shell.NewExecBuilder("e2fsck", "-fy", partitionPath).
		Execute()
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrFilesystemE2fsckResize, partitionPath, err)
	}

	args := []string{"--timeout", "5", diskDevicePath, "resize2fs", partitionPath}
	if newFilesystemSize != 0 {
		newFilesystemSizeInMiB := newFilesystemSize / diskutils.MiB
		if newFilesystemSize%diskutils.MiB != 0 {
			// Shouldn't happen since the size should be aligned to 1 MiB.
			return fmt.Errorf("partition filesystem size is not aligned to 1 MiB (path='%s', size='%d')",
				partitionPath, newFilesystemSize)
		}

		args = append(args, fmt.Sprintf("%dm", newFilesystemSizeInMiB))
	}

	err = shell.NewExecBuilder("flock", args...).
		Execute()
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrFailedToResizeFileSystem, partitionPath, err)
	}

	return nil
}

// Grow a xfs filesystem.
func growXfs(diskDevicePath string, partitionPath string, newFilesystemSize uint64, buildDir string) error {
	mountPath := filepath.Join(buildDir, "resizefs")

	// xfs_growfs requires the filesystem to be mounted.
	mount, err := safemount.NewMount(partitionPath, mountPath, "xfs", 0, "", true /*makeAndDeleteDir*/)
	if err != nil {
		return err
	}
	defer mount.Close()

	args := []string{"--timeout", "5", diskDevicePath, "xfs_growfs"}
	if newFilesystemSize != 0 {
		blockSize, err := diskutils.GetXfsDataBlockSize(partitionPath)
		if err != nil {
			return err
		}

		newFilesystemSizeInBlocks := newFilesystemSize / blockSize
		if newFilesystemSize%blockSize != 0 {
			return fmt.Errorf("%w (size='%d', blockSize='%d')", ErrFileSystemSizeNotMultipleOfBlockSize,
				newFilesystemSize, blockSize)
		}

		args = append(args, "-D", fmt.Sprintf("%d", newFilesystemSizeInBlocks))
	}

	args = append(args, mount.Target())

	err = shell.NewExecBuilder("flock", args...).
		Execute()
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrFailedToResizeFileSystem, partitionPath, err)
	}

	err = mount.CleanClose()
	if err != nil {
		return err
	}

	return nil
}

// Grow a btrfs filesystem.
func growBtrfs(diskDevicePath string, partitionPath string, newFilesystemSize uint64, buildDir string) error {
	mountPath := filepath.Join(buildDir, "resizefs")

	// 'btrfs filesystem resize' requires the filesystem to be mounted.
	// Use "subvolid=5" to mount the top-level subvolume instead of the default subvolume.
	mount, err := safemount.NewMount(partitionPath, mountPath, "btrfs", 0, "subvolid=5", true /*makeAndDeleteDir*/)
	if err != nil {
		return err
	}
	defer mount.Close()

	size := "max"
	if newFilesystemSize != 0 {
		size = fmt.Sprintf("%d", newFilesystemSize)
	}

	err = shell.NewExecBuilder("flock", "--timeout", "5", diskDevicePath,
		"btrfs", "filesystem", "resize", size, mount.Target()).
		Execute()
	if err != nil {
		return fmt.Errorf("%w (device='%s'):\n%w", ErrFailedToResizeFileSystem, partitionPath, err)
	}

	err = mount.CleanClose()
	if err != nil {
		return err
	}

	return nil
}

// Find the partition for a given partition reference.
func resolvePartitionForResizeOp(resizePartConfig imagecustomizerapi.ResizePartition,
	partitionTable diskutils.PartitionTable, lastPartIndex int,
) (int, error) {
	switch resizePartConfig.Ref.IdType {
	case imagecustomizerapi.ResizePartitionRefTypeLast:
		return lastPartIndex, nil

	case imagecustomizerapi.ResizePartitionRefTypePartLabel, imagecustomizerapi.ResizePartitionRefTypeLabel,
		imagecustomizerapi.ResizePartitionRefTypePartUuid:

		matches := []int(nil)
		for i, partInfo := range partitionTable.Partitions {
			match := false
			switch resizePartConfig.Ref.IdType {
			case imagecustomizerapi.ResizePartitionRefTypePartLabel:
				match = partInfo.PartLabel == resizePartConfig.Ref.Id

			case imagecustomizerapi.ResizePartitionRefTypeLabel:
				match = partInfo.FileSystemLabel == resizePartConfig.Ref.Id

			case imagecustomizerapi.ResizePartitionRefTypePartUuid:
				match = strings.EqualFold(partInfo.PartUuid, resizePartConfig.Ref.Id)
			}

			if match {
				matches = append(matches, i)
			}
		}

		if len(matches) <= 0 {
			return 0, fmt.Errorf("%w (idType='%s', id='%s')", ErrDiskResizeFindPartitionFailed,
				resizePartConfig.Ref.IdType, resizePartConfig.Ref.Id)
		}

		if len(matches) > 1 {
			return 0, fmt.Errorf("%w (idType='%s', id='%s')", ErrDiskResizeFindTooManyPartitions,
				resizePartConfig.Ref.IdType, resizePartConfig.Ref.Id)
		}

		return matches[0], nil

	default:
		// This should be prevented by ResizePartition.IsValid().
		err := fmt.Errorf("no reference provided for partition resize")
		return 0, err
	}
}

// Finds the last partition on the disk.
// Note: Some distros (e.g. Ubuntu) don't have the partition table in the same order as the physical layout on disk.
func findLastPartition(partitionTable diskutils.PartitionTable) (int, diskutils.PartitionTablePartition, error) {
	if len(partitionTable.Partitions) <= 0 {
		err := fmt.Errorf("disk has no partitions")
		return 0, diskutils.PartitionTablePartition{}, err
	}

	lastPartitionIndex := 0
	lastPartition := partitionTable.Partitions[0]
	for i := 1; i < len(partitionTable.Partitions); i++ {
		if partitionTable.Partitions[i].Start > lastPartition.Start {
			lastPartitionIndex = i
			lastPartition = partitionTable.Partitions[i]
		}
	}

	return lastPartitionIndex, lastPartition, nil
}

// Calculate the new size of a partition based on the provided resize configuration.
func calcNewPartitionSize(resizePartConfig imagecustomizerapi.ResizePartition,
	partInfo diskutils.PartitionTablePartition, sectorSize int, verityMetadata []verityDeviceMetadata, buildDir string,
) (bool, uint64, error) {
	partSize := uint64(partInfo.Size) * uint64(sectorSize)

	switch {
	case resizePartConfig.FreeSpace != nil:
		return calcNewPartitionSizeWithFreeSpace(uint64(*resizePartConfig.FreeSpace), partSize, partInfo.Path,
			partInfo.FileSystemType, partInfo.PartUuid, verityMetadata, buildDir)

	case resizePartConfig.Size != nil:
		return calcNewPartitionSizeWithSize(uint64(*resizePartConfig.Size), partSize)

	default:
		// This should be prevented by ResizePartition.IsValid().
		return false, 0, fmt.Errorf("no size specified for partition resize operation")
	}
}

// Calculate the new size of a partition so that it has the specified amount of free space (or more).
func calcNewPartitionSizeWithFreeSpace(requiredFreeSpace uint64, partSize uint64, partPath string, partFsType string,
	partUuid string, verityMetadata []verityDeviceMetadata, buildDir string,
) (bool, uint64, error) {
	_, freeSpace, err := getPartitionsFilesystemSize(buildDir, partPath, partFsType)
	if err != nil {
		return false, 0, fmt.Errorf("%w:\n%w", ErrReadFileSystemSizeFailed, err)
	}

	logger.Log.Debugf("Partition free space resize: free=%s, freeRequired=%s",
		diskutils.HumanReadable(freeSpace),
		diskutils.HumanReadable(requiredFreeSpace))

	if freeSpace >= uint64(requiredFreeSpace) {
		// Nothing to do.
		return false, partSize, nil
	}

	missingFreeSpace := requiredFreeSpace - freeSpace
	newFileSystemSize := partSize + missingFreeSpace
	newFileSystemSize = mathutils.RoundUp(newFileSystemSize, imagecustomizerapi.DefaultPartitionAlignment)

	newPartitionSize := newFileSystemSize

	// Handle if this is an inline verity partition.
	verityInfo, hasVerityInfo := sliceutils.FindValueFunc(verityMetadata, func(verityInfo verityDeviceMetadata) bool {
		return strings.EqualFold(partUuid, verityInfo.dataPartUuid)
	})
	if hasVerityInfo && verityInfo.formatSettings.IsInlineVerity() {
		// Add the size of the verity hash tree to the size of the partition.
		verityFormat := verityInfo.formatSettings
		dataBlocks := mathutils.DivRoundUp(newFileSystemSize, uint64(verityFormat.dataBlockSizeBytes))

		verityTreeSize, err := verityutils.CalculateHashSizeInBytes(dataBlocks, verityFormat.hashBlockSizeBytes,
			verityFormat.hashAlgorithm)
		if err != nil {
			return false, 0, err
		}

		newPartitionSize += verityTreeSize
		newPartitionSize = mathutils.RoundUp(newPartitionSize, imagecustomizerapi.DefaultPartitionAlignment)
	}

	logger.Log.Debugf("Partition free space resize: newFileSystemSize=%s, newPartitionSize=%s",
		diskutils.HumanReadable(newFileSystemSize),
		diskutils.HumanReadable(newPartitionSize))

	return true, newPartitionSize, nil
}

// Get the size of a partition's filesystem and its free space.
func getPartitionsFilesystemSize(buildDir string, partPath string, partFsType string) (uint64, uint64, error) {
	mountDir := filepath.Join(buildDir, "tmp-last-partition")

	mount, err := safemount.NewMount(partPath, mountDir, partFsType, unix.MS_RDONLY, "", true)
	if err != nil {
		return 0, 0, err
	}
	defer mount.Close()

	var stat unix.Statfs_t
	err = unix.Statfs(mountDir, &stat)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to read filesystem stats:\n%w", err)
	}

	totalBytes := uint64(stat.Frsize) * stat.Blocks
	freeBytes := uint64(stat.Frsize) * stat.Bfree

	err = mount.CleanClose()
	if err != nil {
		return 0, 0, err
	}

	return totalBytes, freeBytes, nil
}

// Calculate the new size of a partition so that it has the specified amount of free space (or more).
func calcNewPartitionSizeWithSize(newSize uint64, partSize uint64) (bool, uint64, error) {
	if newSize < partSize {
		return false, 0, fmt.Errorf("%w (currSize=%s, newSize=%s)", ErrResizeShrinkPartitionsNotSupported,
			diskutils.HumanReadable(partSize), diskutils.HumanReadable(newSize))
	}

	if newSize == partSize {
		return false, newSize, nil
	}

	return true, newSize, nil
}
