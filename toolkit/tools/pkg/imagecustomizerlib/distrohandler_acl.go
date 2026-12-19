// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/spdxmanifest"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/targetos"
	"github.com/sirupsen/logrus"
)

const (
	osEspDirAcl = "/boot"

	espOptionalAddonsDirsAcl = "acl/uki-addons"
)

var (
	// The ACL image uses the Azure Linux 3.0 RPMs which hardcodes the ESP path to /boot/efi. However, ACL decided to
	// mount the ESP at /boot to match Flatcar. Gentoo allows ESP to be mounted either at /boot or /boot/efi, which is
	// why this is fine for Flatcar. However, the ACL build process must fix up the paths so that the image can boot,
	// which is does by copying the files to their correct location on the ESP.
	bootloaderFilesConfigACL = map[string]BootFilesArchConfig{
		"amd64": {
			osEspPath:                 osEspDirAcl,
			espBootBinaryPath:         espBootloaderDir + "/" + bootx64BinaryUppercase,
			espGrubBinaryPath:         espBootloaderDir + "/" + grubx64Binary,
			espGrubNoPrefixBinaryPath: espBootloaderDir + "/" + grubx64NoPrefixBinaryAzl3,
			isoBootBinaryPath:         isoBootloaderDir + "/" + bootx64BinaryUppercase,
			isoGrubBinaryPath:         isoBootloaderDir + "/" + grubx64Binary,
			ukiEfiStubBinaryPath:      ukiEfiStubDir + "/" + ukiEfiStubx64Binary,
			ukiAddonStubBinaryPath:    ukiEfiStubDir + "/" + ukiAddonStubx64Binary,
			espExtraShimEfiPaths: []string{
				"efi/" + espBootloaderDir + "/" + mockX64Binary,
				"efi/" + espBootloaderDir + "/" + bootx64Binary,
			},
			espExtraBootloaderEfiPaths: []string{
				"efi/" + espBootloaderDir + "/" + grubx64Binary,
			},
			espExtraAddonsDirs: []string{
				espOptionalAddonsDirsAcl,
			},
		},
		"arm64": {
			osEspPath:                 osEspDirAcl,
			espBootBinaryPath:         espBootloaderDir + "/" + bootAA64BinaryUppercase,
			espGrubBinaryPath:         espBootloaderDir + "/" + grubAA64Binary,
			espGrubNoPrefixBinaryPath: espBootloaderDir + "/" + grubAA64NoPrefixBinaryAzl3,
			isoBootBinaryPath:         isoBootloaderDir + "/" + bootAA64BinaryUppercase,
			isoGrubBinaryPath:         isoBootloaderDir + "/" + grubAA64Binary,
			ukiEfiStubBinaryPath:      ukiEfiStubDir + "/" + ukiEfiStubAA64Binary,
			ukiAddonStubBinaryPath:    ukiEfiStubDir + "/" + ukiAddonStubAA64Binary,
			espExtraShimEfiPaths: []string{
				"efi/" + espBootloaderDir + "/" + mockAA64Binary,
				"efi/" + espBootloaderDir + "/" + bootAA64Binary,
			},
			espExtraBootloaderEfiPaths: []string{
				"efi/" + espBootloaderDir + "/" + grubAA64Binary,
			},
			espExtraAddonsDirs: []string{
				espOptionalAddonsDirsAcl,
			},
		},
	}
)

// aclDistroHandler implements DistroHandler for Azure Container Linux (ACL).
// ACL uses systemd-boot + UKI (no GRUB) and has an immutable /usr with dm-verity.
type aclDistroHandler struct {
	targetOs       targetos.TargetOs
	packageManager rpmPackageManagerHandler
}

func newAclDistroHandler(targetOs targetos.TargetOs) *aclDistroHandler {
	logger.Log.Debugf("Distro handler: ACL (distro='%s', versionid='%s')", targetOs.Distro, targetOs.VersionId)

	return &aclDistroHandler{
		targetOs:       targetOs,
		packageManager: newTdnfPackageManager("3.0"),
	}
}

func (d *aclDistroHandler) GetTargetOs() targetos.TargetOs {
	return d.targetOs
}

func (d *aclDistroHandler) ValidateConfig(rc *ResolvedConfig) error {
	if !slices.Contains(rc.PreviewFeatures, imagecustomizerapi.PreviewFeatureDistroVersion) {
		return ErrPreviewDistroVersionFeatureRequired
	}

	switch d.targetOs.VersionId {
	case "3.0":
		// Supported versions

	default:
		err := handleUnsupportedDistroVersion(rc, d.targetOs)
		if err != nil {
			return err
		}
	}

	err := d.checkForUnsupportedApis(rc)
	if err != nil {
		return fmt.Errorf("%w (distro='%s', versionid='%s'):\n%w", ErrUnsupportedDistroApi, d.targetOs.Distro,
			d.targetOs.VersionId, err)
	}

	return nil
}

func (d *aclDistroHandler) checkForUnsupportedApis(rc *ResolvedConfig) error {
	if rc.Storage.CustomizePartitions() {
		return fmt.Errorf("storage repartitioning is not yet supported for ACL")
	}

	if rc.BootLoader.ResetType == imagecustomizerapi.ResetBootLoaderTypeHard {
		return fmt.Errorf("bootloader hard-reset is not supported on ACL (ACL uses systemd-boot, not GRUB)")
	}

	for _, configWithBase := range rc.ConfigChain {
		os := configWithBase.Config.OS
		if os == nil {
			continue
		}

		if os.Overlays != nil {
			return fmt.Errorf("overlays are not yet supported for ACL")
		}
	}

	// No up-front --tools-dir gate: ACL-T images ship an in-image tdnf + populated rpmdb, so package ops,
	// UKI 'create' (which validates systemd-boot), and verity (which validates device-mapper) can run
	// against the image chroot directly. Stock ACL images lack these tools; without --tools-dir they get
	// a downstream error from tdnf/rpm instead of a validation-time block.

	return nil
}

func (d *aclDistroHandler) ManagePackages(ctx context.Context, buildDir string, baseConfigPath string,
	config *imagecustomizerapi.OS, imageChroot *safechroot.Chroot, toolsChroot *safechroot.Chroot,
	rpmsSources []string, useBaseImageRpmRepos bool, snapshotTime imagecustomizerapi.PackageSnapshotTime,
) (bool, error) {
	err := managePackagesRpm(
		ctx, buildDir, baseConfigPath, config, imageChroot, toolsChroot, rpmsSources, useBaseImageRpmRepos,
		snapshotTime, d.packageManager)
	if err != nil {
		return false, err
	}

	initramfsInvalidated, err := hasKernelMissingInitramfs(imageChroot.RootDir())
	if err != nil {
		return false, err
	}

	return initramfsInvalidated, nil
}

func hasKernelMissingInitramfs(rootDir string) (bool, error) {
	bootDir := filepath.Join(rootDir, "boot")
	entries, err := os.ReadDir(bootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to read boot directory (%s):\n%w", bootDir, err)
	}

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), vmLinuzPrefix) {
			continue
		}

		kernelVersion, err := getKernelVersion(entry.Name())
		if err != nil {
			return false, err
		}

		initramfsPath := filepath.Join(bootDir, fmt.Sprintf("initramfs-%s.img", kernelVersion))
		exists, err := file.PathExists(initramfsPath)
		if err != nil {
			return false, fmt.Errorf("failed to check initramfs existence (%s):\n%w", initramfsPath, err)
		}

		if !exists {
			return true, nil
		}
	}
	return false, nil
}

func (d *aclDistroHandler) RemovePackageManagerTools(ctx context.Context, imageChroot *safechroot.Chroot,
	toolsChroot *safechroot.Chroot,
) error {
	return rpmRemovePackageManagerTools(imageChroot, d.packageManager, toolsChroot, packageManagementPackagesAzl3)
}

func (d *aclDistroHandler) RemovePackageManagerFiles(ctx context.Context, imageChroot *safechroot.Chroot,
) error {
	return removePackageManagementFiles(imageChroot, packageManagementDirsAzl3)
}

// IsPackageInstalled queries the image's rpm database via tdnf. When toolsChroot is provided, tdnf runs
// inside toolsChroot against the image bind-mounted at /_imageroot (required for stock ACL, which has no
// in-image tdnf). When toolsChroot is nil, tdnf runs directly inside the image chroot (works on ACL-T).
func (d *aclDistroHandler) IsPackageInstalled(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot, packageName string,
) (bool, error) {
	return d.packageManager.isPackageInstalled(imageChroot, toolsChroot, packageName)
}

func (d *aclDistroHandler) GetPackageInformation(imageChroot *safechroot.Chroot, toolsChroot *safechroot.Chroot,
	packageName string,
) (*PackageVersionInformation, error) {
	return d.packageManager.getPackageInformation(imageChroot, toolsChroot, packageName)
}

func (d *aclDistroHandler) ListInstalledPackagesForSpdx(imageChroot safechroot.ChrootInterface,
) ([]spdxmanifest.Package, error) {
	return listInstalledPackagesRpm(imageChroot, rpmDatabasePathAzl3, purlNamespaceAzureLinux)
}

func (d *aclDistroHandler) GetAllPackagesFromChroot(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) ([]cosiapi.OsPackage, error) {
	// This function is only used for metadata within a COSI file.
	// So, it doesn't matter too much if the package list can't be provided.

	// Check if the rpm database is available.
	exists, err := d.isPackageDatabaseAvailable(imageChroot)
	if err != nil {
		return nil, err
	}

	if !exists {
		// RPM database doesn't exist. Return an empty list so the COSI
		// metadata's osPackages field is populated (as []) rather than null.
		return []cosiapi.OsPackage{}, nil
	}

	return getAllPackagesFromChrootRpm(imageChroot, rpmDatabasePathAzl3)
}

func (d *aclDistroHandler) isPackageDatabaseAvailable(imageChroot safechroot.ChrootInterface) (bool, error) {
	exists, err := file.PathExists(filepath.Join(imageChroot.RootDir(), rpmDatabasePathAzl3))
	if err != nil {
		// RPM database is not found.
		return false, fmt.Errorf("failed to check if rpm db exists:\n%w", err)
	}

	return exists, nil
}

func (d *aclDistroHandler) DetectBootloaderType(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) (cosiapi.BootloaderType, error) {
	dbExists, err := d.isPackageDatabaseAvailable(imageChroot)
	if err != nil {
		return "", err
	}

	if !dbExists {
		// Stock ACL can omit package metadata; preserve its existing systemd-boot classification.
		return cosiapi.BootloaderTypeSystemdBoot, nil
	}

	return aclDetectBootloaderType(d, imageChroot, toolsChroot)
}

func (d *aclDistroHandler) ValidateUkiDependencies(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) error {
	return validateUkiDependencies(d, imageChroot, toolsChroot, []string{systemdBootPackage})
}

func (d *aclDistroHandler) GetEspDir() string {
	return "boot"
}

func (d *aclDistroHandler) FindBootPartitionUuidFromEsp(espMountDir string) (string, error) {
	// ACL does not use GRUB and the EFI System Partition IS the boot partition.
	// Return an empty UUID to signal that the ESP itself is the boot partition.
	// See comment in ReadGrub2ConfigFile.
	return "", fs.ErrNotExist
}

func (d *aclDistroHandler) GetSELinuxConfigFile() string {
	// ACL uses overlayfs for /etc. At runtime, /etc is composed from the
	// immutable lowerdir and a writable upperdir on the ROOT ext4 partition.
	// When IC mounts the partitions individually (no overlay), /etc/selinux/
	// does not exist on the bare rootfs — the actual SELinux config lives in
	// the overlay lowerdir.
	return "usr/share/distro/etc/selinux/config"
}

func (d *aclDistroHandler) UpdateSELinuxConfigFile(selinuxMode imagecustomizerapi.SELinuxMode,
	imageChroot safechroot.ChrootInterface,
) error {
	// ACL's /usr is a btrfs+dm-verity volume and is always mounted read-only.
	// The SELinux mode is applied solely via the kernel command line; skip the file update.
	logger.Log.Debugf("Skipping SELinux config file update: /usr is read-only on ACL")
	return nil
}

// SetupEtcOverlay assembles ACL's /etc overlay for the duration of
// customization. At runtime, ACL composes /etc from an overlay: the read-only
// baseline under /usr below the writable physical /etc on the root partition.
func (d *aclDistroHandler) SetupEtcOverlay(ctx context.Context, imageChroot *safechroot.Chroot,
	reinitializeVerity imagecustomizerapi.ReinitializeVerityType,
) (*AclEtcOverlay, error) {
	return newAclEtcOverlay(ctx, imageChroot.RootDir(), reinitializeVerity)
}

// FinalizeUkis updates the root hash in ACL's A/B slot addon templates.
func (d *aclDistroHandler) FinalizeUkis(espDir string, addonStubPath string, kernelInfo map[string]UkiKernelInfo,
	buildDir string,
) error {
	return aclUpdateSlotAddonTemplates(espDir, addonStubPath, kernelInfo)
}

func (d *aclDistroHandler) CleanBootDirectory(imageChroot *safechroot.Chroot) error {
	// ACL mounts the ESP directly at /boot, so /boot IS the ESP.
	// Only remove kernel/initramfs file patterns; preserve all directories and other files.
	return defaultCleanBootDirectory(imageChroot, d.GetEspDir(), true)
}

func (d *aclDistroHandler) SELinuxSupported() bool {
	return true
}

func (d *aclDistroHandler) GetSELinuxModeFromLinuxArgs(args []grubConfigLinuxArg,
) (imagecustomizerapi.SELinuxMode, error) {
	return getSELinuxModeFromLinuxArgs(args)
}

func (d *aclDistroHandler) ReadGrub2ConfigFile(imageChroot safechroot.ChrootInterface) (string, error) {
	// ACL does not use GRUB. Return empty string with ErrNotExist so callers
	// that tolerate a missing grub.cfg can proceed without error.
	return "", fs.ErrNotExist
}

func (d *aclDistroHandler) WriteGrub2ConfigFile(grub2Config string, imageChroot safechroot.ChrootInterface) error {
	// See comment in ReadGrub2ConfigFile.
	return fs.ErrNotExist
}

func (d *aclDistroHandler) RegenerateInitramfs(ctx context.Context, imageChroot *safechroot.Chroot) error {
	logger.Log.Infof("Regenerating initramfs for ACL")

	ctx, span := startRegenerateInitramfsSpan(ctx)
	defer span.End()

	err := shell.NewExecBuilder("dracut", "--force", "--regenerate-all").
		LogLevel(logrus.DebugLevel, logrus.DebugLevel).
		ErrorStderrLines(1).
		Chroot(imageChroot.ChrootDir()).
		Execute()
	if err != nil {
		return fmt.Errorf("failed to rebuild initramfs for ACL:\n%w", err)
	}

	return nil
}

func (d *aclDistroHandler) ConfigureDiskBootLoader(imageConnection *imageconnection.ImageConnection,
	rootMountIdType imagecustomizerapi.MountIdentifierType, bootType imagecustomizerapi.BootType,
	selinuxConfig imagecustomizerapi.SELinux,
	currentSELinuxMode imagecustomizerapi.SELinuxMode, newImage bool,
) error {
	return fmt.Errorf("bootloader configuration is not supported on ACL (systemd-boot auto-discovers UKIs)")
}

func (d *aclDistroHandler) ReadGrubConfigLinuxArgs(bootDir string) (map[string][]grubConfigLinuxArg, error) {
	// See comment in ReadGrub2ConfigFile.
	return nil, fs.ErrNotExist
}

func (d *aclDistroHandler) UpdateBootConfigForVerity(verityMetadata []verityDeviceMetadata,
	bootPartitionTmpDir string, bootRelativePath string, partitions []diskutils.PartitionInfo,
	buildDir string, bootUuid string,
) error {
	// See comment in ReadGrub2ConfigFile.
	return fs.ErrNotExist
}

func (d *aclDistroHandler) UpdateLiveOSGrubCfgForLiveOS(grubCfgContent string, bootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType, disableSELinux bool, savedConfigs *SavedConfigs,
	kernelVersions []string,
) (string, error) {
	return updateGrubCfgForLiveOS(grubCfgContent, initramfsType, disableSELinux, savedConfigs, kernelVersions)
}

func (d *aclDistroHandler) UpdateLiveOSGrubCfgForIso(grubCfgContent string, bootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType,
) (string, error) {
	return updateGrubCfgForIso(grubCfgContent, initramfsType)
}

func (d *aclDistroHandler) UpdateLiveOSGrubCfgForPxe(grubCfgContent string,
	initramfsType imagecustomizerapi.InitramfsImageType, bootstrapBaseUrl string, bootstrapFileUrl string,
) (string, error) {
	return updateGrubCfgForPxe(grubCfgContent, initramfsType, bootstrapBaseUrl, bootstrapFileUrl)
}

func (d *aclDistroHandler) FinalizeLiveOSPxeBootConfig(pxeBootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType, bootstrapBaseUrl string, bootstrapFileUrl string,
) error {
	return nil
}

func (d *aclDistroHandler) ShimPackage() string {
	// ACL uses systemd-boot + UKI (no shim/grub from a package).
	return ""
}

func (d *aclDistroHandler) GrubEfiPackage() string {
	// ACL does not use grub.
	return ""
}

func (d *aclDistroHandler) LiveOSRequiredPackages() []string {
	return liveOSRequiredPackagesAzl3
}

func (d *aclDistroHandler) LiveOSGrubEfiPrefixDir() string {
	return ""
}

func (d *aclDistroHandler) LiveOSInitrdDracutModules() []string {
	return liveOSInitrdDracutModulesAzl3
}

func (d *aclDistroHandler) RootMissingMountDirectories() bool {
	return true
}

func (d *aclDistroHandler) GetBootArchConfig() (BootFilesArchConfig, error) {
	return bootArchConfigFromMap(bootloaderFilesConfigACL)
}

func (d *aclDistroHandler) ValidateOs(imageChroot safechroot.ChrootInterface, toolsChroot *safechroot.Chroot) error {
	return nil
}
