// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/installutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/spdxmanifest"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/targetos"
	"github.com/sirupsen/logrus"
)

// ubuntuDistroHandler implements distroHandler for Ubuntu
type ubuntuDistroHandler struct {
	targetOs targetos.TargetOs
}

const (
	grubEfiPackageDebianAmd64 = "grub-efi-amd64"
	grubEfiPackageDebianArm64 = "grub-efi-arm64"

	purlNamespaceUbuntu = string(targetos.Ubuntu)

	espGrubDirUbuntu = "/EFI/ubuntu"
)

var (
	ErrUbuntuUnsupportedBootloaderHardReset   = NewImageCustomizerError("Validation:UbuntuUnsupportedBootloaderHardReset", "bootloader hard-reset API is not supported yet for Ubuntu images")
	ErrUbuntuUnsupportedDisableBaseImageRepos = NewImageCustomizerError("Validation:UbuntuUnsupportedDisableBaseImageRepos", "disabling base image package repositories is not supported yet for Ubuntu images")

	liveOSRequiredPackagesUbuntu = []string{"squashfs-tools", "tar", "dmsetup", "curl"}

	packageManagementPackagesDeb = []string{
		"apt",
		"apt-utils",
		// Ideally 'dpkg' would be included here. But there seems to be some silliness with package dependencies in
		// Ubuntu. Though, it looks like this might be fixed in Ubuntu 26.04.
	}

	packageManagementDirsDeb = []string{
		"/var/lib/apt",
		"/var/cache/apt",
		// Excluding dpkg directory removal since the package can't be removed.
		// "/var/lib/dpkg",
	}

	bootloaderFilesConfigUbuntu = map[string]BootFilesArchConfig{
		"amd64": {
			osEspPath:                 osEspDir,
			espBootBinaryPath:         espBootloaderDir + "/" + bootx64BinaryUppercase,
			espGrubBinaryPath:         espGrubDirUbuntu + "/" + grubx64Binary,
			espGrubNoPrefixBinaryPath: "",
			isoBootBinaryPath:         isoBootloaderDir + "/" + bootx64BinaryUppercase,
			isoGrubBinaryPath:         isoBootloaderDir + "/" + grubx64Binary,
			ukiEfiStubBinaryPath:      ukiEfiStubDir + "/" + ukiEfiStubx64Binary,
			ukiAddonStubBinaryPath:    ukiEfiStubDir + "/" + ukiAddonStubx64Binary,
			espExtraShimEfiPaths: []string{
				espBootloaderDir + "/" + fallbackX64Binary,
				espBootloaderDir + "/" + mockX64Binary,
				espGrubDirUbuntu + "/" + mockX64Binary,
				espGrubDirUbuntu + "/" + shimX64Binary,
			},
			espExtraBootloaderEfiPaths: []string{},
			espExtraAddonsDirs:         []string{},
		},
		"arm64": {
			osEspPath:                 osEspDir,
			espBootBinaryPath:         espBootloaderDir + "/" + bootAA64BinaryUppercase,
			espGrubBinaryPath:         espGrubDirUbuntu + "/" + grubAA64Binary,
			espGrubNoPrefixBinaryPath: "",
			isoBootBinaryPath:         isoBootloaderDir + "/" + bootAA64BinaryUppercase,
			isoGrubBinaryPath:         isoBootloaderDir + "/" + grubAA64Binary,
			ukiEfiStubBinaryPath:      ukiEfiStubDir + "/" + ukiEfiStubAA64Binary,
			ukiAddonStubBinaryPath:    ukiEfiStubDir + "/" + ukiAddonStubAA64Binary,
			espExtraShimEfiPaths: []string{
				espBootloaderDir + "/" + fallbackAA64Binary,
				espBootloaderDir + "/" + mockAA64Binary,
				espGrubDirUbuntu + "/" + mockAA64Binary,
				espGrubDirUbuntu + "/" + shimAA64Binary,
			},
			espExtraBootloaderEfiPaths: []string{},
			espExtraAddonsDirs:         []string{},
		},
	}
)

func newUbuntuDistroHandler(targetOs targetos.TargetOs) *ubuntuDistroHandler {
	logger.Log.Debugf("Distro handler: Ubuntu (distro='%s', versionid='%s')", targetOs.Distro, targetOs.VersionId)

	return &ubuntuDistroHandler{
		targetOs: targetOs,
	}
}

func (d *ubuntuDistroHandler) GetTargetOs() targetos.TargetOs {
	return d.targetOs
}

func (d *ubuntuDistroHandler) ValidateConfig(rc *ResolvedConfig) error {
	if !slices.Contains(rc.PreviewFeatures, imagecustomizerapi.PreviewFeatureDistroVersion) {
		return ErrPreviewDistroVersionFeatureRequired
	}

	switch d.targetOs.VersionId {
	case "22.04", "24.04":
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

func (d *ubuntuDistroHandler) checkForUnsupportedApis(rc *ResolvedConfig) error {
	// Check if Ubuntu is being used with bootloader hard-reset.
	// Ubuntu bootloader config logic is not yet fully implemented.
	if rc.BootLoader.ResetType == imagecustomizerapi.ResetBootLoaderTypeHard {
		return ErrUbuntuUnsupportedBootloaderHardReset
	}

	if len(rc.Options.RpmsSources) > 0 {
		return ErrUnsupportedRpmSources
	}

	// UseBaseImageRpmRepos defaults to true and is only false when the user explicitly
	// passes --disable-base-image-rpm-repos. Ubuntu does not use RPM repos, so disabling
	// them is not meaningful and likely indicates a configuration mistake.
	if !rc.Options.UseBaseImageRpmRepos {
		return ErrUbuntuUnsupportedDisableBaseImageRepos
	}

	if rc.HasPackageSnapshotTime() {
		return ErrUnsupportedPackageSnapshotTime
	}

	if rc.PackageManifestMode == imagecustomizerapi.PackageManifestModeCreate {
		return ErrUnsupportedPackageManifestCreate
	}

	return nil
}

// ManagePackages handles the complete package management workflow for Ubuntu
func (d *ubuntuDistroHandler) ManagePackages(ctx context.Context, buildDir string, baseConfigPath string,
	config *imagecustomizerapi.OS, imageChroot *safechroot.Chroot, toolsChroot *safechroot.Chroot,
	rpmsSources []string, useBaseImageRpmRepos bool, snapshotTime imagecustomizerapi.PackageSnapshotTime,
) (bool, error) {
	return false, managePackagesDeb(ctx, config, imageChroot)
}

func (d *ubuntuDistroHandler) RemovePackageManagerTools(ctx context.Context, imageChroot *safechroot.Chroot,
	toolsChroot *safechroot.Chroot,
) error {
	err := debRemovePackageManagerTools(imageChroot, packageManagementPackagesDeb)
	return err
}

func (d *ubuntuDistroHandler) RemovePackageManagerFiles(ctx context.Context, imageChroot *safechroot.Chroot,
) error {
	return removePackageManagementFiles(imageChroot, packageManagementDirsDeb)
}

// IsPackageInstalled checks if a package is installed using dpkg-query.
// toolsChroot is unused: Ubuntu images ship dpkg in-image.
func (d *ubuntuDistroHandler) IsPackageInstalled(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot, packageName string,
) (bool, error) {
	return isPackageInstalledDeb(imageChroot, packageName)
}

func (d *ubuntuDistroHandler) GetPackageInformation(imageChroot *safechroot.Chroot, toolsChroot *safechroot.Chroot,
	packageName string,
) (*PackageVersionInformation, error) {
	return nil, fmt.Errorf("getting package information is not supported yet for Ubuntu images")
}

func (d *ubuntuDistroHandler) GetAllPackagesFromChroot(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) ([]cosiapi.OsPackage, error) {
	return getAllPackagesFromChrootDeb(imageChroot)
}

func (d *ubuntuDistroHandler) ListInstalledPackagesForSpdx(imageChroot safechroot.ChrootInterface,
) ([]spdxmanifest.Package, error) {
	return nil, ErrUnsupportedPackageManifestCreate
}

func (d *ubuntuDistroHandler) DetectBootloaderType(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) (cosiapi.BootloaderType, error) {
	grubEfiPackages := []string{"grub-efi"}
	switch runtime.GOARCH {
	case "amd64":
		grubEfiPackages = append(grubEfiPackages, grubEfiPackageDebianAmd64)
	default:
		grubEfiPackages = append(grubEfiPackages, grubEfiPackageDebianArm64)
	}
	return detectBootloaderType(d, imageChroot, toolsChroot, grubEfiPackages, []string{systemdBootPackage})
}

func (d *ubuntuDistroHandler) ValidateUkiDependencies(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) error {
	return validateUkiDependencies(d, imageChroot, toolsChroot, []string{systemdBootPackage})
}

func (d *ubuntuDistroHandler) GetEspDir() string {
	return "boot/efi"
}

func (d *ubuntuDistroHandler) FindBootPartitionUuidFromEsp(espMountDir string) (string, error) {
	// Reading Ubuntu's grub.cfg stub is not supported, so for now just use Azure Linux 3.0's values.
	return readBootPartitionUuidFromGrubCfg(filepath.Join(espMountDir, espGrubCfgPathAzl3), bootPartitionRegexAzl3)
}

func (d *ubuntuDistroHandler) GetSELinuxConfigFile() string {
	return selinuxConfigFileDefault
}

func (d *ubuntuDistroHandler) UpdateSELinuxConfigFile(selinuxMode imagecustomizerapi.SELinuxMode,
	imageChroot safechroot.ChrootInterface,
) error {
	return UpdateSELinuxModeInConfigFile(selinuxMode, imageChroot, selinuxConfigFileDefault)
}

func (d *ubuntuDistroHandler) SetupEtcOverlay(ctx context.Context, imageChroot *safechroot.Chroot,
	reinitializeVerity imagecustomizerapi.ReinitializeVerityType,
) (*AclEtcOverlay, error) {
	return nil, nil
}

func (d *ubuntuDistroHandler) FinalizeUkis(espDir string, addonStubPath string,
	kernelInfo map[string]UkiKernelInfo, buildDir string,
) error {
	return nil
}

func (d *ubuntuDistroHandler) CleanBootDirectory(imageChroot *safechroot.Chroot) error {
	return defaultCleanBootDirectory(imageChroot, d.GetEspDir(), false)
}

func (d *ubuntuDistroHandler) SELinuxSupported() bool {
	return false
}

func (d *ubuntuDistroHandler) GetSELinuxModeFromLinuxArgs(args []grubConfigLinuxArg,
) (imagecustomizerapi.SELinuxMode, error) {
	return getSELinuxModeFromLinuxArgs(args)
}

func (d *ubuntuDistroHandler) ReadGrub2ConfigFile(imageChroot safechroot.ChrootInterface) (string, error) {
	return readGrub2ConfigFile(imageChroot, installutils.DebianGrubCfgFile)
}

func (d *ubuntuDistroHandler) WriteGrub2ConfigFile(grub2Config string,
	imageChroot safechroot.ChrootInterface,
) error {
	return writeGrub2ConfigFile(grub2Config, imageChroot, installutils.DebianGrubCfgFile)
}

func (d *ubuntuDistroHandler) RegenerateInitramfs(ctx context.Context, imageChroot *safechroot.Chroot) error {
	logger.Log.Infof("Regenerating initramfs file")

	ctx, span := startRegenerateInitramfsSpan(ctx)
	defer span.End()

	err := shell.NewExecBuilder("update-initramfs", "-u", "-k", "all").
		LogLevel(logrus.DebugLevel, logrus.DebugLevel).
		ErrorStderrLines(1).
		Chroot(imageChroot.ChrootDir()).
		Execute()
	if err != nil {
		return fmt.Errorf("failed to rebuild initramfs:\n%w", err)
	}

	return nil
}

func (d *ubuntuDistroHandler) ConfigureDiskBootLoader(imageConnection *imageconnection.ImageConnection,
	rootMountIdType imagecustomizerapi.MountIdentifierType, bootType imagecustomizerapi.BootType,
	selinuxConfig imagecustomizerapi.SELinux,
	currentSELinuxMode imagecustomizerapi.SELinuxMode, newImage bool,
) error {
	return ErrUbuntuUnsupportedBootloaderHardReset
}

func (d *ubuntuDistroHandler) ReadGrubConfigLinuxArgs(bootDir string) (map[string][]grubConfigLinuxArg, error) {
	return readKernelCmdlinesFromGrubCfg(bootDir, installutils.DebianGrubCfgRelPath)
}

func (d *ubuntuDistroHandler) UpdateBootConfigForVerity(verityMetadata []verityDeviceMetadata,
	bootPartitionTmpDir string, bootRelativePath string, partitions []diskutils.PartitionInfo,
	buildDir string, bootUuid string,
) error {
	grubCfgFullPath := filepath.Join(bootPartitionTmpDir, bootRelativePath, installutils.DebianGrubCfgRelPath)
	return updateGrubConfigForVerity(verityMetadata, grubCfgFullPath, partitions, buildDir, bootUuid)
}

func (d *ubuntuDistroHandler) UpdateLiveOSGrubCfgForLiveOS(grubCfgContent string, bootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType, disableSELinux bool, savedConfigs *SavedConfigs,
	kernelVersions []string,
) (string, error) {
	return updateGrubCfgForLiveOS(grubCfgContent, initramfsType, disableSELinux, savedConfigs, kernelVersions)
}

func (d *ubuntuDistroHandler) UpdateLiveOSGrubCfgForIso(grubCfgContent string, bootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType,
) (string, error) {
	return updateGrubCfgForIso(grubCfgContent, initramfsType)
}

func (d *ubuntuDistroHandler) UpdateLiveOSGrubCfgForPxe(grubCfgContent string,
	initramfsType imagecustomizerapi.InitramfsImageType, bootstrapBaseUrl string, bootstrapFileUrl string,
) (string, error) {
	return updateGrubCfgForPxe(grubCfgContent, initramfsType, bootstrapBaseUrl, bootstrapFileUrl)
}

func (d *ubuntuDistroHandler) FinalizeLiveOSPxeBootConfig(pxeBootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType, bootstrapBaseUrl string, bootstrapFileUrl string,
) error {
	return nil
}

func (d *ubuntuDistroHandler) ShimPackage() string {
	return "shim"
}

func (d *ubuntuDistroHandler) GrubEfiPackage() string {
	switch runtime.GOARCH {
	case "amd64":
		return grubEfiPackageDebianAmd64
	default:
		return grubEfiPackageDebianArm64
	}
}

func (d *ubuntuDistroHandler) LiveOSRequiredPackages() []string {
	return liveOSRequiredPackagesUbuntu
}

func (d *ubuntuDistroHandler) LiveOSGrubEfiPrefixDir() string {
	return ""
}

func (d *ubuntuDistroHandler) LiveOSInitrdDracutModules() []string {
	return liveOSInitrdDracutModulesAzl3
}

func (d *ubuntuDistroHandler) RootMissingMountDirectories() bool {
	return false
}

func (d *ubuntuDistroHandler) GetBootArchConfig() (BootFilesArchConfig, error) {
	return bootArchConfigFromMap(bootloaderFilesConfigUbuntu)
}

func (d *ubuntuDistroHandler) ValidateOs(imageChroot safechroot.ChrootInterface, toolsChroot *safechroot.Chroot) error {
	return nil
}
