// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
)

const (
	buildTimeFormatUtc = "2006-01-02T15:04:05Z"
)

var (
	ErrUkiKernelModified = NewImageCustomizerError("UKI:KernelModified",
		"kernel binaries detected in /boot after package operations. "+
			"'passthrough' mode preserves the existing kernel and initramfs. "+
			"Use 'mode: create' to regenerate UKIs with updated kernels")
	ErrFailedToCleanBootArtifacts = NewImageCustomizerError("Customizer:FailedToCleanBootArtifacts", "failed to clean the boot artifacts")
)

func doOsCustomizations(ctx context.Context, rc *ResolvedConfig, osImageConnection *osImageConnection,
	partitionsCustomized bool, partitionsLayout []fstabEntryPartNum, distroHandler DistroHandler,
	toolsChroot *safechroot.Chroot,
) error {
	var err error

	imageChroot := osImageConnection.Chroot()

	buildTime := time.Now()

	// Assemble the distro's /etc overlay if the distro has one, so that customization operates on
	// the same merged /etc the booted OS sees.
	etcOverlay, err := distroHandler.SetupEtcOverlay(ctx, imageChroot, rc.Storage.ReinitializeVerity)
	if err != nil {
		return err
	}
	if etcOverlay != nil {
		defer etcOverlay.Close()
	}

	// The toolsChroot (when present) has its own resolv.conf overridden at chroot
	// initialization time; here we override the imageChroot's so that user scripts
	// (e.g. postCustomization) have network access.
	resolvConf, err := overrideResolvConf(imageChroot)
	if err != nil {
		return err
	}

	// If UKI mode is 'create' and the base image has UKIs, prepare for re-customization:
	// extract the kernel and initramfs from the existing UKIs, and save their base kernel
	// command-line so that os.kernelCommandLine changes can be applied to the regenerated
	// UKIs. 'passthrough' mode skips this to preserve the existing UKIs.
	if rc.Uki != nil && rc.Uki.Mode == imagecustomizerapi.UkiModeCreate {
		// Check if base image has UKIs to determine if extraction is needed
		hasUkis, err := baseImageHasUkis(imageChroot, distroHandler)
		if err != nil {
			return err
		}

		if hasUkis {
			// Base image has UKIs and mode is create. So, extract the kernel and initramfs files so that the UKIs can
			// be recreated at the end of customization.
			//
			// Note: These extracted kernel and initramfs files may be deleted or overridden by a number of things,
			// including:
			// - Installing/updating/removing a kernel version.
			// - A package install/update affecting the dracut config and then triggering a regeneration of the
			//   initramfs files.
			// - Partition customization requiring a rebuild of the initramfs files to ensure the new partition layout
			//   is accounted for in the initramfs file.
			err = extractKernelAndInitramfsFromUkis(ctx, imageChroot, rc.BuildDirAbs, distroHandler)
			if err != nil {
				return err
			}

			// Save the base kernel command-line now so that we can apply those changes later via uki-kernel-info.json.
			// Skip this when the bootloader is being hard-reset. Pre-seeding here would carry the old UKI cmdline
			// to the new UKI, defeating the reset.
			if rc.BootLoader.ResetType != imagecustomizerapi.ResetBootLoaderTypeHard {
				ukiBuildDir := filepath.Join(rc.BuildDirAbs, UkiBuildDir)
				err = os.MkdirAll(ukiBuildDir, os.ModePerm)
				if err != nil {
					return fmt.Errorf("failed to create UKI build directory:\n%w", err)
				}

				err = saveUkiBaseCmdlineForCreate(rc.BuildDirAbs, imageChroot, distroHandler)
				if err != nil {
					return err
				}
			}
		}
	}

	if partitionsCustomized {
		err = distroHandler.CleanBootArtifacts(ctx, imageChroot)
		if err != nil {
			return fmt.Errorf("%w:\n%w", ErrFailedToCleanBootArtifacts, err)
		}
	}

	packagesInvalidatedInitramfs := false
	for _, configWithBase := range rc.ConfigChain {
		snapshotTime := configWithBase.Config.OS.Packages.SnapshotTime
		if rc.Options.PackageSnapshotTime != "" {
			snapshotTime = rc.Options.PackageSnapshotTime
		}

		invalidatedInitramfs, err := addRemoveAndUpdatePackages(ctx, rc.BuildDirAbs, configWithBase.BaseConfigPath, configWithBase.Config.OS,
			imageChroot, toolsChroot, rc.Options.RpmsSources, rc.Options.UseBaseImageRpmRepos, distroHandler,
			snapshotTime)
		if err != nil {
			return err
		}

		packagesInvalidatedInitramfs = packagesInvalidatedInitramfs || invalidatedInitramfs
	}

	// Passthrough mode preserves the entire UKI, including the kernel and initramfs.
	if rc.Uki != nil && rc.Uki.Mode == imagecustomizerapi.UkiModePassthrough {
		hasKernels, err := hasKernelBinariesInBoot(imageChroot.RootDir())
		if err != nil {
			return err
		}
		if hasKernels {
			return ErrUkiKernelModified
		}
	}

	err = UpdateHostname(ctx, rc.Hostname, imageChroot)
	if err != nil {
		return err
	}

	for _, configWithBase := range rc.ConfigChain {
		err = AddOrUpdateGroups(ctx, configWithBase.Config.OS.Groups, imageChroot)
		if err != nil {
			return err
		}

		err = AddOrUpdateUsers(ctx, configWithBase.Config.OS.Users, configWithBase.BaseConfigPath, imageChroot)
		if err != nil {
			return err
		}
	}

	for _, configWithBase := range rc.ConfigChain {
		err = copyAdditionalDirs(ctx, configWithBase.BaseConfigPath, configWithBase.Config.OS.AdditionalDirs, imageChroot)
		if err != nil {
			return err
		}
	}

	for _, configWithBase := range rc.ConfigChain {
		err = copyAdditionalFiles(ctx, configWithBase.BaseConfigPath, configWithBase.Config.OS.AdditionalFiles,
			imageChroot)
		if err != nil {
			return err
		}
	}

	for _, configWithBase := range rc.ConfigChain {
		err = EnableOrDisableServices(ctx, configWithBase.Config.OS.Services, imageChroot)
		if err != nil {
			return err
		}
	}

	for _, configWithBase := range rc.ConfigChain {
		err = LoadOrDisableModules(ctx, configWithBase.Config.OS.Modules, imageChroot.RootDir())
		if err != nil {
			return err
		}
	}

	err = addCustomizerRelease(ctx, imageChroot.RootDir(), ToolVersion, buildTime, rc.ImageUuidStr)
	if err != nil {
		return err
	}

	if rc.ImageHistory != imagecustomizerapi.ImageHistoryNone {
		err = addImageHistory(ctx, imageChroot, rc.ImageUuidStr, ToolVersion, buildTime, rc)
		if err != nil {
			return err
		}
	}

	err = handleBootLoader(ctx, rc, osImageConnection.imageConnection, partitionsLayout, false, distroHandler)
	if err != nil {
		return err
	}

	selinuxMode, err := handleSELinux(ctx, rc.BuildDirAbs, rc.SELinux.Mode, rc.BootLoader.ResetType,
		imageChroot, rc.Uki, distroHandler)
	if err != nil {
		return err
	}

	var overlayUpdated bool
	for _, configWithBase := range rc.ConfigChain {
		updated, err := enableOverlays(ctx, configWithBase.Config.OS.Overlays, selinuxMode, imageChroot)
		if err != nil {
			return err
		}
		overlayUpdated = overlayUpdated || updated
	}

	verityUpdated, err := enableVerityPartition(ctx, rc.BuildDirAbs, rc.Storage.Verity, imageChroot, toolsChroot,
		distroHandler, rc.Uki)
	if err != nil {
		return err
	}

	if partitionsCustomized {
		err = distroHandler.RegenerateBootArtifacts(ctx, imageChroot)
		if err != nil {
			return err
		}
	} else if overlayUpdated || verityUpdated || packagesInvalidatedInitramfs {
		err = distroHandler.RegenerateInitramfs(ctx, imageChroot)
		if err != nil {
			return err
		}
	}

	for _, configWithBase := range rc.ConfigChain {
		err = runUserScripts(ctx, configWithBase.BaseConfigPath, configWithBase.Config.Scripts.PostCustomization,
			"postCustomization", imageChroot)
		if err != nil {
			return err
		}
	}

	err = prepareUki(ctx, rc.BuildDirAbs, rc.Uki, imageChroot, toolsChroot, distroHandler)
	if err != nil {
		return err
	}

	err = finalizePackageManagement(ctx, distroHandler, imageChroot, toolsChroot, buildTime,
		rc.PackageManifestMode, rc.RemovePackageManager)
	if err != nil {
		return err
	}

	err = restoreResolvConf(ctx, resolvConf, imageChroot)
	if err != nil {
		return err
	}

	err = selinuxSetFiles(ctx, selinuxMode, imageChroot, distroHandler.GetSELinuxConfigFile(),
		rc.Options.SetFilesContext)
	if err != nil {
		return err
	}

	// Finalize the /etc overlay before the finalizeCustomization scripts run, so that those
	// scripts can modify the /etc baseline's contents if they need to.
	if etcOverlay != nil {
		err = etcOverlay.Finalize(ctx)
		if err != nil {
			return err
		}
	}

	for _, configWithBase := range rc.ConfigChain {
		err = runUserScripts(ctx, configWithBase.BaseConfigPath, configWithBase.Config.Scripts.FinalizeCustomization,
			"finalizeCustomization", imageChroot)
		if err != nil {
			return err
		}
	}

	err = checkForInstalledKernel(ctx, imageChroot)
	if err != nil {
		return err
	}

	err = distroHandler.ValidateOs(imageChroot, toolsChroot)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrOsValidationFailed, err)
	}

	return nil
}

func hasKernelBinariesInBoot(rootDir string) (bool, error) {
	bootDir := filepath.Join(rootDir, "boot")
	entries, err := os.ReadDir(bootDir)
	if err != nil {
		if os.IsNotExist(err) {
			// /boot doesn't exist, no kernels
			return false, nil
		}
		return false, fmt.Errorf("failed to read /boot directory:\n%w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// Check for kernel binaries: vmlinuz-* (e.g., vmlinuz-6.6.104.2-4.azl3)
		if strings.HasPrefix(entry.Name(), vmLinuzPrefix) {
			return true, nil
		}
		// Check for initramfs files: initramfs-*.img (e.g., initramfs-6.6.104.2-4.azl3.img)
		if strings.HasPrefix(entry.Name(), initramfsPrefix) {
			return true, nil
		}
	}

	return false, nil
}
