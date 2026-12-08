// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"fmt"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/sliceutils"
	"go.opentelemetry.io/otel"
)

var (
	// Bootloader-related errors
	ErrBootloaderHardReset              = NewImageCustomizerError("Bootloader:HardReset", "failed to hard reset bootloader")
	ErrBootloaderUpdateKernelCmdline    = NewImageCustomizerError("Bootloader:UpdateKernelCmdline", "failed to update kernel command line")
	ErrBootloaderKernelCmdlineAdd       = NewImageCustomizerError("Bootloader:KernelCmdlineAdd", "failed to add kernel command line args")
	ErrBootloaderKernelCmdlineReplace   = NewImageCustomizerError("Bootloader:KernelCmdlineReplace", "failed to replace kernel command line args")
	ErrBootloaderSelinuxModeGet         = NewImageCustomizerError("Bootloader:SelinuxModeGet", "failed to get existing SELinux mode")
	ErrBootloaderRootFilesystemFind     = NewImageCustomizerError("Bootloader:RootFilesystemFind", "failed to find root filesystem (i.e. mount equal to '/')")
	ErrBootloaderRootMountIdTypeGet     = NewImageCustomizerError("Bootloader:RootMountIdTypeGet", "failed to get image's root mount ID type")
	ErrBootloaderImageBootTypeGet       = NewImageCustomizerError("Bootloader:ImageBootTypeGet", "failed to get image's boot type")
	ErrBootloaderDiskConfigure          = NewImageCustomizerError("Bootloader:DiskConfigure", "failed to configure bootloader")
	ErrBootloaderRootMountFind          = NewImageCustomizerError("Bootloader:RootMountFind", "failed to find root mount (/)")
	ErrBootloaderRootMountSourceParse   = NewImageCustomizerError("Bootloader:RootMountSourceParse", "failed to parse root (/) mount source")
	ErrBootloaderUnsupportedRootMountId = NewImageCustomizerError("Bootloader:UnsupportedRootMountId", "unsupported root mount identifier")
)

func handleBootLoader(ctx context.Context, rc *ResolvedConfig, imageConnection *imageconnection.ImageConnection,
	partitionsLayout []fstabEntryPartNum, newImage bool, distroHandler DistroHandler,
) error {
	if rc.BootLoader.ResetType == imagecustomizerapi.ResetBootLoaderTypeHard || newImage {
		err := hardResetBootLoader(ctx, rc, imageConnection, partitionsLayout, newImage, distroHandler)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrBootloaderHardReset, err)
		}
	}

	// Append the kernel command-line args to the image's existing boot config: the grub
	// config for grub-based images, or the UKI cmdline (uki-kernel-info.json) for UKI
	// images in create mode.
	err := handleKernelCommandLine(ctx, rc, imageConnection.Chroot(), distroHandler)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrBootloaderUpdateKernelCmdline, err)
	}

	return nil
}

func hardResetBootLoader(ctx context.Context, rc *ResolvedConfig, imageConnection *imageconnection.ImageConnection,
	partitionsLayout []fstabEntryPartNum, newImage bool, distroHandler DistroHandler,
) error {
	var err error
	logger.Log.Infof("Hard reset bootloader config")

	_, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "hard_reset_bootloader")
	defer span.End()

	// If the image is being created using the create subcommand, we don't need to check the SELinux mode.
	currentSelinuxMode := imagecustomizerapi.SELinuxModeDisabled

	if !newImage {
		bootCustomizer, err := NewBootCustomizer(imageConnection.Chroot(), nil, rc.BuildDirAbs, distroHandler)
		if err != nil {
			return err
		}

		currentSelinuxMode, err = bootCustomizer.GetSELinuxMode(rc.BuildDirAbs, imageConnection.Chroot())
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrBootloaderSelinuxModeGet, err)
		}
	}

	var rootMountIdType imagecustomizerapi.MountIdentifierType
	var bootType imagecustomizerapi.BootType
	if rc.Storage.CustomizePartitions() {
		rootMountPoint := findRootMountPoint(rc.Storage.FileSystems)
		if rootMountPoint == nil {
			return ErrBootloaderRootFilesystemFind
		}

		rootMountIdType = rootMountPoint.IdType
		bootType = rc.Storage.BootType
	} else {
		rootMountIdType, err = findRootMountIdType(partitionsLayout)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrBootloaderRootMountIdTypeGet, err)
		}

		bootType, err = getImageBootType(imageConnection)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrBootloaderImageBootTypeGet, err)
		}
	}

	// Hard-reset the grub config.
	err = distroHandler.ConfigureDiskBootLoader(imageConnection, rootMountIdType, bootType, rc.SELinux,
		currentSelinuxMode, newImage)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrBootloaderDiskConfigure, err)
	}

	return nil
}

// handleKernelCommandLine handles the kernel command-line updates requested by the user.
func handleKernelCommandLine(ctx context.Context, rc *ResolvedConfig,
	imageChroot safechroot.ChrootInterface, distroHandler DistroHandler,
) error {
	configHasUpdates := sliceutils.ContainsFunc(rc.ConfigChain, func(config *ConfigWithBasePath) bool {
		cmdlineConfig := config.Config.OS.KernelCommandLine
		return len(cmdlineConfig.ExtraCommandLine) > 0 || len(cmdlineConfig.Replace) > 0
	})
	if !configHasUpdates {
		// Nothing to do.
		return nil
	}

	logger.Log.Infof("Update kernel command line")

	_, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "update_kernel_command_line")
	defer span.End()

	bootCustomizer, err := NewBootCustomizer(imageChroot, rc.Uki, rc.BuildDirAbs, distroHandler)
	if err != nil {
		return err
	}

	for _, config := range rc.ConfigChain {
		cmdlineConfig := config.Config.OS.KernelCommandLine

		for _, replaceInfo := range cmdlineConfig.Replace {
			err = bootCustomizer.UpdateKernelCommandLineArgs(replaceInfo.Remove, replaceInfo.Add)
			if err != nil {
				return fmt.Errorf("%w:\n%w", ErrBootloaderKernelCmdlineReplace, err)
			}
		}

		err = bootCustomizer.AddKernelCommandLine(cmdlineConfig.ExtraCommandLine)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrBootloaderKernelCmdlineAdd, err)
		}
	}

	err = bootCustomizer.WriteToFile(imageChroot)
	if err != nil {
		return err
	}

	return nil
}

func findRootMountIdType(partitionsLayout []fstabEntryPartNum,
) (imagecustomizerapi.MountIdentifierType, error) {
	rootFound := false
	rootFstabEntry := diskutils.FstabEntry{}
	for _, entry := range partitionsLayout {
		fstabEntry := entry.FstabEntry
		if fstabEntry.Target == "/" {
			rootFound = true
			rootFstabEntry = fstabEntry
			break
		}
	}

	if !rootFound {
		return "", ErrBootloaderRootMountFind
	}

	mountIdType, mountId, err := parseExtendedSourcePartition(rootFstabEntry.Source)
	if err != nil {
		return "", fmt.Errorf("%w:\n%w", ErrBootloaderRootMountSourceParse, err)
	}

	rootMountIdType := imagecustomizerapi.MountIdentifierTypeDefault
	switch mountIdType {
	case imagecustomizerapi.MountIdentifierTypeUuid:
		rootMountIdType = imagecustomizerapi.MountIdentifierTypeUuid

	case imagecustomizerapi.MountIdentifierTypePartUuid:
		rootMountIdType = imagecustomizerapi.MountIdentifierTypePartUuid

	case imagecustomizerapi.MountIdentifierTypePartLabel:
		rootMountIdType = imagecustomizerapi.MountIdentifierTypePartLabel

	case MountIdentifierTypeDev:
		switch mountId {
		case imagecustomizerapi.VerityRootDevicePath:
			// The root partition is a verity partition.
			// The verity settings will override this value when verity is applied. So, just use the default value.
			rootMountIdType = imagecustomizerapi.MountIdentifierTypeDefault

		default:
			return "", fmt.Errorf("%w (identifier='%s')", ErrBootloaderUnsupportedRootMountId, rootFstabEntry.Source)
		}

	default:
		return "", fmt.Errorf("%w (identifier='%s')", ErrBootloaderUnsupportedRootMountId, rootFstabEntry.Source)
	}

	return rootMountIdType, nil
}

// findRootMountPoint searches for the root mount point ("/") in filesystems.
// It checks both direct filesystem mount points and btrfs subvolume mount points.
func findRootMountPoint(fileSystems []imagecustomizerapi.FileSystem) *imagecustomizerapi.MountPoint {
	for _, fs := range fileSystems {
		// Check direct filesystem mount point.
		if fs.MountPoint != nil && fs.MountPoint.Path == "/" {
			return fs.MountPoint
		}

		// Check btrfs subvolume mount points.
		if fs.Btrfs != nil {
			for i := range fs.Btrfs.Subvolumes {
				subvol := &fs.Btrfs.Subvolumes[i]
				if subvol.MountPoint != nil && subvol.MountPoint.Path == "/" {
					return subvol.MountPoint
				}
			}
		}
	}
	return nil
}
