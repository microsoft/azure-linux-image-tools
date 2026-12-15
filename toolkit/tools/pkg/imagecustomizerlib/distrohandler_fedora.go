// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/installutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/resources"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/spdxmanifest"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/targetos"
	"github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel"
)

// fedoraDistroHandler implements distroHandler for Fedora
type fedoraDistroHandler struct {
	targetOs       targetos.TargetOs
	packageManager rpmPackageManagerHandler
}

const (
	grubEfiPackageFedoraAmd64 = "grub2-efi-x64"
	grubEfiPackageFedoraArm64 = "grub2-efi-aa64"
	shimPackageFedoraAmd64    = "shim-x64"
	shimPackageFedoraArm64    = "shim-aa64"

	bootx64BinaryFedora  = "BOOTX64.EFI"
	bootAA64BinaryFedora = "BOOTAA64.EFI"

	grubToolsPackageFedora     = "grub2-tools"
	grubPcModulesPackageFedora = "grub2-pc-modules"

	osEspGrubDirFedora = osEspDir + "/EFI/fedora"

	purlNamespaceFedora   = string(targetos.Fedora)
	rpmDatabasePathFedora = "/usr/lib/sysimage/rpm/rpmdb.sqlite"
)

var (
	// bootloaderFilesConfigFedora is the boot-files map for Fedora.
	//
	// It matches the Azure Linux 3.0 config (bootloaderFilesConfigAzl3) except that
	//
	// 1. grubNoPrefixBinary and osEspGrubNoPrefixBinaryPath are left empty. This is because Fedora does not ship a
	// grub-noprefix binary.
	//
	// 2. osEspGrubBinaryPath is configured under Fedora's grub EFI vendor directory. The grub package installs its
	// (package-owned) grub EFI binary here, while the /EFI/BOOT copy is an unowned removable-media fallback duplicate.
	// LiveOS grub detection keys off the vendor copy so that a removed grub package is correctly reported as a missing
	// grub binary.
	bootloaderFilesConfigFedora = map[string]BootFilesArchConfig{
		"amd64": {
			bootBinary:                  bootx64BinaryFedora,
			grubBinary:                  grubx64Binary,
			grubNoPrefixBinary:          "",
			espBootBinaryPath:           espBootloaderDir + "/" + bootx64BinaryFedora,
			espGrubBinaryPath:           espBootloaderDir + "/" + grubx64Binary,
			osEspBootBinaryPath:         osEspBootloaderDir + "/" + bootx64BinaryFedora,
			osEspGrubBinaryPath:         osEspGrubDirFedora + "/" + grubx64Binary,
			osEspGrubNoPrefixBinaryPath: "",
			isoBootBinaryPath:           isoBootloaderDir + "/" + bootx64BinaryFedora,
			isoGrubBinaryPath:           isoBootloaderDir + "/" + grubx64Binary,
			ukiEfiStubBinary:            ukiEfiStubx64Binary,
			ukiEfiStubBinaryPath:        ukiEfiStubDir + "/" + ukiEfiStubx64Binary,
			ukiAddonStubBinary:          ukiAddonStubx64Binary,
			ukiAddonStubBinaryPath:      ukiEfiStubDir + "/" + ukiAddonStubx64Binary,
		},
		"arm64": {
			bootBinary:                  bootAA64BinaryFedora,
			grubBinary:                  grubAA64Binary,
			grubNoPrefixBinary:          "",
			espBootBinaryPath:           espBootloaderDir + "/" + bootAA64BinaryFedora,
			espGrubBinaryPath:           espBootloaderDir + "/" + grubAA64Binary,
			osEspBootBinaryPath:         osEspBootloaderDir + "/" + bootAA64BinaryFedora,
			osEspGrubBinaryPath:         osEspGrubDirFedora + "/" + grubAA64Binary,
			osEspGrubNoPrefixBinaryPath: "",
			isoBootBinaryPath:           isoBootloaderDir + "/" + bootAA64BinaryFedora,
			isoGrubBinaryPath:           isoBootloaderDir + "/" + grubAA64Binary,
			ukiEfiStubBinary:            ukiEfiStubAA64Binary,
			ukiEfiStubBinaryPath:        ukiEfiStubDir + "/" + ukiEfiStubAA64Binary,
			ukiAddonStubBinary:          ukiAddonStubAA64Binary,
			ukiAddonStubBinaryPath:      ukiEfiStubDir + "/" + ukiAddonStubAA64Binary,
		},
	}

	// liveOSRequiredPackagesFedora lists the packages needed to build a LiveOS bootstrap initrd on Fedora-style distros
	// Unlike Azure Linux 3.0, these ship the dmsquash-live/livenet dracut modules in a separate dracut-live package.
	liveOSRequiredPackagesFedora = []string{"squashfs-tools", "tar", "device-mapper", "curl", "dracut-live"}

	// liveOSInitrdDracutModulesFedora lists the dracut modules added to the LiveOS bootstrap initrd on Fedora-style
	// distros. Unlike Azure Linux 3.0, the "selinux" module is omitted, since Fedora-style distros load SELinux policy
	// after switch_root, as indicated by their base dracut's 98selinux check() returning 255, opting it out of normal
	// initramfs builds. Loading it from the initramfs instead would deny execute on the initramfs binaries under
	// enforcing policy.
	liveOSInitrdDracutModulesFedora = []string{"dmsquash-live", "livenet"}

	packageManagementPackagesFedora = []string{"dnf5", "rpm"}
	packageManagementDirsFedora     = []string{
		"/var/lib/rpm",
		"/var/lib/dnf",
		"/usr/lib/sysimage/libdnf5",
		"/usr/lib/sysimage/rpm",
		"/var/cache/dnf",
		"/var/cache/libdnf5",
		"/var/cache/dnf5daemon-server",
	}
)

func newFedoraDistroHandler(targetOs targetos.TargetOs) *fedoraDistroHandler {
	logger.Log.Debugf("Distro handler: Fedora (distro='%s', versionid='%s')", targetOs.Distro, targetOs.VersionId)

	return &fedoraDistroHandler{
		targetOs:       targetOs,
		packageManager: newDnfPackageManager(targetOs.VersionId),
	}
}

func (d *fedoraDistroHandler) GetTargetOs() targetos.TargetOs {
	return d.targetOs
}

func (d *fedoraDistroHandler) ValidateConfig(rc *ResolvedConfig) error {
	if !slices.Contains(rc.PreviewFeatures, imagecustomizerapi.PreviewFeatureDistroVersion) {
		return ErrPreviewDistroVersionFeatureRequired
	}

	switch d.targetOs.VersionId {
	case "42":
		// Supported versions.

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

func (d *fedoraDistroHandler) checkForUnsupportedApis(rc *ResolvedConfig) error {
	if rc.HasPackageSnapshotTime() {
		return ErrUnsupportedPackageSnapshotTime
	}

	return nil
}

// ManagePackages handles the complete package management workflow for Fedora
func (d *fedoraDistroHandler) ManagePackages(ctx context.Context, buildDir string, baseConfigPath string,
	config *imagecustomizerapi.OS, imageChroot *safechroot.Chroot, toolsChroot *safechroot.Chroot,
	rpmsSources []string, useBaseImageRpmRepos bool, snapshotTime imagecustomizerapi.PackageSnapshotTime,
) (bool, error) {
	return false, managePackagesRpm(
		ctx, buildDir, baseConfigPath, config, imageChroot, toolsChroot, rpmsSources, useBaseImageRpmRepos,
		snapshotTime, d.packageManager,
	)
}

func (d *fedoraDistroHandler) RemovePackageManagerTools(ctx context.Context, imageChroot *safechroot.Chroot,
	toolsChroot *safechroot.Chroot,
) error {
	return rpmRemovePackageManagerTools(imageChroot, d.packageManager, toolsChroot, packageManagementPackagesFedora)
}

func (d *fedoraDistroHandler) RemovePackageManagerFiles(ctx context.Context, imageChroot *safechroot.Chroot,
) error {
	return removePackageManagementFiles(imageChroot, packageManagementDirsFedora)
}

func (d *fedoraDistroHandler) IsPackageInstalled(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot, packageName string,
) (bool, error) {
	return d.packageManager.isPackageInstalled(imageChroot, toolsChroot, packageName)
}

func (d *fedoraDistroHandler) GetPackageInformation(imageChroot *safechroot.Chroot, toolsChroot *safechroot.Chroot,
	packageName string,
) (*PackageVersionInformation, error) {
	return d.packageManager.getPackageInformation(imageChroot, toolsChroot, packageName)
}

func (d *fedoraDistroHandler) GetAllPackagesFromChroot(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) ([]cosiapi.OsPackage, error) {
	return getAllPackagesFromChrootRpm(imageChroot, rpmDatabasePathFedora)
}

func (d *fedoraDistroHandler) ListInstalledPackagesForSpdx(imageChroot safechroot.ChrootInterface,
) ([]spdxmanifest.Package, error) {
	return listInstalledPackagesRpm(imageChroot, rpmDatabasePathFedora, purlNamespaceFedora)
}

func (d *fedoraDistroHandler) DetectBootloaderType(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) (cosiapi.BootloaderType, error) {
	var grubEfiPackage string
	switch runtime.GOARCH {
	case "amd64":
		grubEfiPackage = grubEfiPackageFedoraAmd64
	default:
		grubEfiPackage = grubEfiPackageFedoraArm64
	}
	return detectBootloaderType(d, imageChroot, toolsChroot, []string{grubEfiPackage}, []string{systemdBootPackage})
}

func (d *fedoraDistroHandler) ValidateUkiDependencies(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) error {
	return validateUkiDependencies(d, imageChroot, toolsChroot, []string{systemdBootPackage})
}

func (d *fedoraDistroHandler) GetEspDir() string {
	return "boot/efi"
}

func (d *fedoraDistroHandler) FindBootPartitionUuidFromEsp(espMountDir string) (string, error) {
	// Reading Fedora's grub.cfg stub is not supported, so for now just use Azure Linux 3.0's values.
	return readBootPartitionUuidFromGrubCfg(filepath.Join(espMountDir, espGrubCfgPathAzl3), bootPartitionRegexAzl3)
}

func (d *fedoraDistroHandler) GetSELinuxConfigFile() string {
	return selinuxConfigFileDefault
}

func (d *fedoraDistroHandler) UpdateSELinuxConfigFile(selinuxMode imagecustomizerapi.SELinuxMode,
	imageChroot safechroot.ChrootInterface,
) error {
	return UpdateSELinuxModeInConfigFile(selinuxMode, imageChroot, selinuxConfigFileDefault)
}

func (d *fedoraDistroHandler) SetupEtcOverlay(ctx context.Context, imageChroot *safechroot.Chroot,
	reinitializeVerity imagecustomizerapi.ReinitializeVerityType,
) (*AclEtcOverlay, error) {
	return nil, nil
}

func (d *fedoraDistroHandler) FinalizeUkis(espDir string, addonStubPath string,
	kernelInfo map[string]UkiKernelInfo, buildDir string,
) error {
	return nil
}

func (d *fedoraDistroHandler) CleanBootDirectory(imageChroot *safechroot.Chroot) error {
	return defaultCleanBootDirectory(imageChroot, d.GetEspDir(), false)
}

func (d *fedoraDistroHandler) SELinuxSupported() bool {
	return true
}

func (d *fedoraDistroHandler) GetSELinuxModeFromLinuxArgs(args []grubConfigLinuxArg,
) (imagecustomizerapi.SELinuxMode, error) {
	return getSELinuxModeFromLinuxArgsDeferIfMissing(args)
}

func (d *fedoraDistroHandler) ReadGrub2ConfigFile(imageChroot safechroot.ChrootInterface) (string, error) {
	return readGrub2ConfigFile(imageChroot, installutils.FedoraGrubCfgFile)
}

func (d *fedoraDistroHandler) WriteGrub2ConfigFile(grub2Config string,
	imageChroot safechroot.ChrootInterface,
) error {
	return writeGrub2ConfigFile(grub2Config, imageChroot, installutils.FedoraGrubCfgFile)
}

func (d *fedoraDistroHandler) CleanBootArtifacts(ctx context.Context, imageChroot *safechroot.Chroot) error {
	return fedoraCleanBootDirectory(ctx, imageChroot)
}

func (d *fedoraDistroHandler) RegenerateBootArtifacts(ctx context.Context, imageChroot *safechroot.Chroot) error {
	return fedoraRegenerateBoot(ctx, imageChroot)
}

func fedoraRegenerateBoot(ctx context.Context, imageChroot *safechroot.Chroot) error {
	logger.Log.Infof("Regenerating boot artifacts")

	ctx, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "regen_boot_artifacts")
	defer span.End()

	// Installs all the kernels in the /usr/lib/modules directory into the /boot partition.
	// Note: kernel-install is called as a post installation script of the kernel RPM package.
	// Note: kernel-install calls dracut as part of the installation of a kernel.
	err := shell.NewExecBuilder("kernel-install", "--verbose", "add-all").
		LogLevel(logrus.DebugLevel, logrus.DebugLevel).
		ErrorStderrLines(1).
		Chroot(imageChroot.ChrootDir()).
		Execute()
	if err != nil {
		return fmt.Errorf("failed to reinstall all the kernels:\n%w", err)
	}

	return nil
}

// Removes all the files from /boot that are created by the 'kernel-install' command.
// When partitions are customized, the contents of these files need to be reset, particularly if the /boot partition was
// added or removed since that affects if the files live in the root of the partition or under a /boot directory on the
// rootfs partition. For example, the BLS config files need to the linux and initrd paths prefixed with "/boot" when the
// files live on the rootfs partition.
func fedoraCleanBootDirectory(ctx context.Context, imageChroot *safechroot.Chroot) error {
	logger.Log.Infof("Cleaning boot artifacts")

	ctx, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "clean_boot_artifacts")
	defer span.End()

	bootDirectoryRemoveGlobs := []string{"/boot/vmlinuz-*", "/boot/System.map-*", "/boot/config-*",
		"/boot/zImage.stub-*", "/boot/dtb-*", "/boot/symvers-*.*", "/boot/initramfs-*.img", "/boot/.vmlinuz-*.hmac",
		"/boot/loader/entries/*.conf"}

	if strings.ContainsAny(imageChroot.RootDir(), "*?[\\") {
		return fmt.Errorf("chroot path contains glob characters (%s)", imageChroot.RootDir())
	}

	for _, pattern := range bootDirectoryRemoveGlobs {
		matches, err := filepath.Glob(filepath.Join(imageChroot.RootDir(), pattern))
		if err != nil {
			return err
		}

		for _, match := range matches {
			logger.Log.Debugf("Removing file: %s", strings.TrimPrefix(match, imageChroot.RootDir()))
			err = os.RemoveAll(match)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func (d *fedoraDistroHandler) RegenerateInitramfs(ctx context.Context, imageChroot *safechroot.Chroot) error {
	logger.Log.Infof("Regenerating initramfs file")

	ctx, span := startRegenerateInitramfsSpan(ctx)
	defer span.End()

	err := shell.NewExecBuilder("dracut", "--force", "--regenerate-all").
		LogLevel(logrus.DebugLevel, logrus.DebugLevel).
		ErrorStderrLines(1).
		Chroot(imageChroot.ChrootDir()).
		Execute()
	if err != nil {
		return fmt.Errorf("failed to rebuild initramfs:\n%w", err)
	}

	return nil
}

func (d *fedoraDistroHandler) ConfigureDiskBootLoader(imageConnection *imageconnection.ImageConnection,
	rootMountIdType imagecustomizerapi.MountIdentifierType, bootType imagecustomizerapi.BootType,
	selinuxConfig imagecustomizerapi.SELinux,
	currentSELinuxMode imagecustomizerapi.SELinuxMode, newImage bool,
) error {
	return configureDiskBootLoader(imageConnection, rootMountIdType, bootType, selinuxConfig,
		currentSELinuxMode, true /* forceGrubMkconfig */, d, resources.AssetsGrubDefFileAzl4,
		installutils.FedoraGrubEnvRelPath, resources.AssetsGrubStubFileAzl4, installutils.GrubStubDirsFedora,
		false /* allowHostGrubInstallFallback */, grubToolsPackageFedora, grubPcModulesPackageFedora)
}

func (d *fedoraDistroHandler) ReadGrubConfigLinuxArgs(bootDir string) (map[string][]grubConfigLinuxArg, error) {
	return readBLSOrGrubCfgKernelopts(bootDir)
}

func (d *fedoraDistroHandler) UpdateBootConfigForVerity(verityMetadata []verityDeviceMetadata,
	bootPartitionTmpDir string, bootRelativePath string, partitions []diskutils.PartitionInfo,
	buildDir string, bootUuid string,
) error {
	bootDir := filepath.Join(bootPartitionTmpDir, bootRelativePath)
	return updateBLSEntriesForVerity(verityMetadata, bootDir, partitions, buildDir, bootUuid)
}

func (d *fedoraDistroHandler) UpdateLiveOSGrubCfgForLiveOS(grubCfgContent string, bootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType, disableSELinux bool, savedConfigs *SavedConfigs,
	kernelVersions []string,
) (string, error) {
	return updateLiveOSGrubCfgBLSForLiveOS(grubCfgContent, bootDir, initramfsType, disableSELinux, savedConfigs)
}

func (d *fedoraDistroHandler) UpdateLiveOSGrubCfgForIso(grubCfgContent string, bootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType,
) (string, error) {
	return updateLiveOSGrubCfgBLSForIso(grubCfgContent, bootDir, initramfsType)
}

func (d *fedoraDistroHandler) UpdateLiveOSGrubCfgForPxe(grubCfgContent string,
	initramfsType imagecustomizerapi.InitramfsImageType, bootstrapBaseUrl string, bootstrapFileUrl string,
) (string, error) {
	return updateLiveOSGrubCfgBLSForPxe(grubCfgContent)
}

func (d *fedoraDistroHandler) FinalizeLiveOSPxeBootConfig(pxeBootDir string,
	initramfsType imagecustomizerapi.InitramfsImageType, bootstrapBaseUrl string, bootstrapFileUrl string,
) error {
	return finalizeLiveOSPxeBLSEntries(pxeBootDir, initramfsType, bootstrapBaseUrl, bootstrapFileUrl)
}

func (d *fedoraDistroHandler) ShimPackage() string {
	switch runtime.GOARCH {
	case "amd64":
		return shimPackageFedoraAmd64
	default:
		return shimPackageFedoraArm64
	}
}

func (d *fedoraDistroHandler) GrubEfiPackage() string {
	switch runtime.GOARCH {
	case "amd64":
		return grubEfiPackageFedoraAmd64
	default:
		return grubEfiPackageFedoraArm64
	}
}

func (d *fedoraDistroHandler) LiveOSRequiredPackages() []string {
	return liveOSRequiredPackagesFedora
}

func (d *fedoraDistroHandler) LiveOSGrubEfiPrefixDir() string {
	return "EFI/fedora"
}

func (d *fedoraDistroHandler) LiveOSInitrdDracutModules() []string {
	return liveOSInitrdDracutModulesFedora
}

func (d *fedoraDistroHandler) RootMissingMountDirectories() bool {
	return false
}

func (d *fedoraDistroHandler) GetBootArchConfig() (BootFilesArchConfig, error) {
	return bootArchConfigFromMap(bootloaderFilesConfigFedora)
}

func (d *fedoraDistroHandler) ValidateOs(imageChroot safechroot.ChrootInterface, toolsChroot *safechroot.Chroot) error {
	return nil
}
