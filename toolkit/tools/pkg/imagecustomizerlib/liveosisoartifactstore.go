// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safemount"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/sliceutils"
	"golang.org/x/sys/unix"
)

const (
	// location on output iso where some of the input mic configuration will be
	// saved for future iso-to-iso customizations.
	savedConfigsDir = "azl-image-customizer"

	// file holding the iso kernel parameters from the input mic configuration
	// to be re-appended/merged with newer configures for future iso-to-iso
	// customizations.
	savedConfigsFileName     = "saved-configs.yaml"
	savedConfigsFileNamePath = "/" + savedConfigsDir + "/" + savedConfigsFileName
)

type IsoInfoStore struct {
	seLinuxMode              imagecustomizerapi.SELinuxMode
	kdumpBootFiles           *imagecustomizerapi.KdumpBootFilesType
	dracutPackageInfo        *PackageVersionInformation
	selinuxPolicyPackageInfo *PackageVersionInformation
}

type KernelBootFiles struct {
	vmlinuzPath     string
	initrdImagePath string
	otherFiles      []string
}

type KdumpBootFiles struct {
	vmlinuzPath     string
	initrdImagePath string
}

type IsoFilesStore struct {
	artifactsDir         string
	bootEfiPath          string
	grubEfiPath          string
	isoBootImagePath     string
	isoGrubCfgPath       string
	pxeGrubCfgPath       string
	savedConfigsFilePath string
	kernelBootFiles      map[string]*KernelBootFiles // kernel-version -> KernelBootFiles
	kdumpBootFiles       map[string]*KdumpBootFiles  // kernel-version -> kdumpBootFiles
	initrdImagePath      string                      // non-kernel specific
	squashfsImagePath    string
	additionalFiles      map[string]string // local-build-path -> iso-media-path
}

// `IsoArtifacts` holds the extracted/generated artifacts necessary to build
// a LiveOS ISO image.
type IsoArtifactsStore struct {
	info  *IsoInfoStore
	files *IsoFilesStore
}

func (b *IsoArtifactsStore) cleanUp() error {
	if b.files != nil {
		err := os.RemoveAll(b.files.artifactsDir)
		if err != nil {
			return fmt.Errorf("failed to clean-up (%s):\n%w", b.files.artifactsDir, err)
		}
	}
	return nil
}

func containsGrubNoPrefix(filePaths []string, distroHandler DistroHandler) (bool, error) {
	bootFilesConfig, err := distroHandler.GetBootArchConfig()
	if err != nil {
		return false, err
	}

	// Distros without a grub-noprefix binary leave espGrubNoPrefixBinaryPath empty.
	if bootFilesConfig.espGrubNoPrefixBinaryPath == "" {
		return false, nil
	}

	for _, filePath := range filePaths {
		if filepath.Base(filePath) == filepath.Base(bootFilesConfig.espGrubNoPrefixBinaryPath) {
			return true, nil
		}
	}
	return false, nil
}

func getSELinuxMode(buildDir string, imageChroot *safechroot.Chroot, distroHandler DistroHandler) (imagecustomizerapi.SELinuxMode, error) {
	if !distroHandler.SELinuxSupported() {
		return imagecustomizerapi.SELinuxModeDisabled, nil
	}

	bootCustomizer, err := NewBootCustomizer(imageChroot, nil, buildDir, distroHandler)
	if err != nil {
		return imagecustomizerapi.SELinuxModeDefault, err
	}

	imageSELinuxMode, err := bootCustomizer.GetSELinuxMode(buildDir, imageChroot)
	if err != nil {
		return imagecustomizerapi.SELinuxModeDefault, fmt.Errorf("failed to get current SELinux mode:\n%w", err)
	}

	return imageSELinuxMode, nil
}

func getKernelVersions(filesStore *IsoFilesStore) []string {
	return slices.Collect(maps.Keys(filesStore.kernelBootFiles))
}

func collectKernelVersions(filepaths []string) []string {
	result := []string(nil)

	for _, path := range filepaths {
		filename := filepath.Base(path)

		version, hasPrefix := strings.CutPrefix(filename, vmLinuzPrefix)
		if hasPrefix {
			result = append(result, version)
		}
	}

	return result
}

func storeIfKernelSpecificFile(filesStore *IsoFilesStore, targetPath string, kernelVersions []string) bool {
	scheduleAdditionalFile := true

	baseFileName := filepath.Base(targetPath)

	kernelVersion, hasKernelVersion := sliceutils.FindValueFunc(kernelVersions, func(kernelVersion string) bool {
		return strings.Contains(baseFileName, kernelVersion)
	})

	if !hasKernelVersion {
		return scheduleAdditionalFile
	}

	// Only files that live directly under boot/ are treated as kernel-specific. A file in a subdirectory of boot/
	// (e.g. a Boot Loader Specification entry under boot/loader/entries) merely happens to contain the kernel version
	// in its name. Leave it to be staged as an additional file so its subpath is preserved rather than flattened into
	// boot/.
	if filepath.Dir(targetPath) != filepath.Join(filesStore.artifactsDir, "boot") {
		return scheduleAdditionalFile
	}

	if strings.Contains(baseFileName, "kdump.img") {
		// Ensure we have an entry in the map for it
		kdumpBootFiles, exists := filesStore.kdumpBootFiles[kernelVersion]
		if !exists {
			kdumpBootFiles = &KdumpBootFiles{}
			filesStore.kdumpBootFiles[kernelVersion] = kdumpBootFiles
		}

		if strings.HasPrefix(baseFileName, initramfsPrefix) || strings.HasPrefix(baseFileName, initrdPrefix) {
			kdumpBootFiles.initrdImagePath = targetPath
			scheduleAdditionalFile = false
		}
	} else {
		// Ensure we have an entry in the map for it
		kernelBootFiles, exists := filesStore.kernelBootFiles[kernelVersion]
		if !exists {
			kernelBootFiles = &KernelBootFiles{}
			filesStore.kernelBootFiles[kernelVersion] = kernelBootFiles
		}

		if strings.HasPrefix(baseFileName, vmLinuzPrefix) {
			kernelBootFiles.vmlinuzPath = targetPath
			scheduleAdditionalFile = false
		} else if strings.HasPrefix(baseFileName, initramfsPrefix) || strings.HasPrefix(baseFileName, initrdPrefix) {
			kernelBootFiles.initrdImagePath = targetPath
			scheduleAdditionalFile = false
		} else {
			kernelBootFiles.otherFiles = append(kernelBootFiles.otherFiles, targetPath)
			scheduleAdditionalFile = false
		}
	}

	return scheduleAdditionalFile
}

func createIsoFilesStoreFromMountedImage(inputArtifactsStore *IsoArtifactsStore, imageRootDir string, storeDir string,
	distroHandler DistroHandler,
) (filesStore *IsoFilesStore, err error) {
	artifactsDir := filepath.Join(storeDir, "artifacts")

	filesStore = &IsoFilesStore{
		artifactsDir:         artifactsDir,
		savedConfigsFilePath: filepath.Join(artifactsDir, savedConfigsDir, savedConfigsFileName),
		additionalFiles:      make(map[string]string),
		kernelBootFiles:      make(map[string]*KernelBootFiles),
		kdumpBootFiles:       make(map[string]*KdumpBootFiles),
	}

	// the following files will be re-created - no need to copy them only to
	// have them overwritten.
	var exclusions []*regexp.Regexp
	//
	// On full disk images (generated by Mariner toolkit), there are two
	// grub.cfg files:
	// - <boot partition>/boot/grub2/grub.cfg:
	//   - mounted at /boot/efi/boot/grub2/grub.cfg.
	//   - empty except for redirection to the other grub.cfg.
	// - <rootfs partition>/boot/grub2/grub.cfg:
	//   - mounted at /boot/grub2/grub.cfg
	//   - has the actual grub configuration.
	//
	// When creating an iso image out of a full disk image, we do not need the
	// redirection mechanism, and hence we can do with only the full grub.cfg.
	//
	// To avoid confusion, we do not copy the redirection grub.cfg to the iso
	// media.
	//
	exclusions = append(exclusions, regexp.MustCompile(`/boot/efi/boot/grub2/grub\.cfg`))

	bootFolderFilePaths, err := file.EnumerateDirFiles(filepath.Join(imageRootDir, "/boot"))
	if err != nil {
		return nil, fmt.Errorf("failed to scan /boot folder:\n%w", err)
	}

	usingGrubNoPrefix, err := containsGrubNoPrefix(bootFolderFilePaths, distroHandler)
	if err != nil {
		return nil, err
	}

	kernelVersions := collectKernelVersions(bootFolderFilePaths)

	bootFilesConfig, err := distroHandler.GetBootArchConfig()
	if err != nil {
		return nil, err
	}

	osEspBootBinaryPath := filepath.Join(bootFilesConfig.osEspPath, bootFilesConfig.espBootBinaryPath)
	osEspGrubBinaryPath := filepath.Join(bootFilesConfig.osEspPath, bootFilesConfig.espGrubBinaryPath)
	osEspGrubNoPrefixBinaryPath := ""
	if bootFilesConfig.espGrubNoPrefixBinaryPath != "" {
		osEspGrubNoPrefixBinaryPath = filepath.Join(bootFilesConfig.osEspPath, bootFilesConfig.espGrubNoPrefixBinaryPath)
	}

	for _, sourcePath := range bootFolderFilePaths {

		excluded := false
		for _, exclusion := range exclusions {
			match := exclusion.FindStringIndex(sourcePath)
			if match != nil {
				excluded = true
				break
			}
		}
		if excluded {
			logger.Log.Debugf("Not copying %s. File is either unnecessary or will be re-generated.", sourcePath)
			continue
		}

		relativeFilePath := strings.TrimPrefix(sourcePath, imageRootDir)
		targetPath := strings.Replace(sourcePath, imageRootDir, filesStore.artifactsDir, -1)

		// `scheduleAdditionalFile` indicates whether the file being processed
		// now should be captured in the general 'additional' files collection
		// or it has been captured in a data structure specific field
		// (like filesStore.isoGrubCfgPath) and it will be handled from there.
		// 'additional files' is a collection of all the files that need to be
		// included in the final output, but we do not have particular interest
		// in them (i.e. user files that we do not manipulate - but copy as-is).
		scheduleAdditionalFile := true

		switch {
		case relativeFilePath == osEspBootBinaryPath:
			filesStore.bootEfiPath = targetPath
			scheduleAdditionalFile = false // No additional file scheduling

		case relativeFilePath == osEspGrubBinaryPath,
			osEspGrubNoPrefixBinaryPath != "" && relativeFilePath == osEspGrubNoPrefixBinaryPath:
			filesStore.grubEfiPath = targetPath
			scheduleAdditionalFile = false // No additional file scheduling

		case relativeFilePath == isoGrubCfgPath:
			if usingGrubNoPrefix {
				// When using the grubx64-noprefix.efi, the 'prefix' grub
				// variable is set to an empty string. When 'prefix' is an
				// empty string, and grubx64-noprefix.efi is run from an iso
				// media, the bootloader defaults to looking for grub.cfg at
				// <boot-media>/EFI/BOOT/grub.cfg.
				// So, below, we ensure that grub.cfg file will be placed where
				// grubx64-noprefix.efi will be looking for it.
				//
				// Note that this grub.cfg is the only file that needs to be
				// copied to that EFI/BOOT location. The rest of the files (like
				// grubenv, etc) can be left under /boot as usual. This is
				// because grub.cfg still defines 'bootprefix' to be /boot.
				// So, once grubx64.efi loads EFI/BOOT/grub.cfg, it will set
				// bootprefix to the usual location boot/grub2 and will proceed
				// as usual from there.
				targetPath = filepath.Join(filesStore.artifactsDir, "EFI/BOOT", isoGrubCfg)
			}
			filesStore.isoGrubCfgPath = targetPath
			// We will place the pxe grub config next to the iso grub config.
			filesStore.pxeGrubCfgPath = filepath.Join(filepath.Dir(filesStore.isoGrubCfgPath), pxeGrubCfg)
			scheduleAdditionalFile = false
		case relativeFilePath == isoInitrdPath:
			filesStore.initrdImagePath = targetPath
			scheduleAdditionalFile = false
		default:
			scheduleAdditionalFile = storeIfKernelSpecificFile(filesStore, targetPath, kernelVersions)
		}

		err = file.NewFileCopyBuilder(sourcePath, targetPath).
			SetNoDereference().
			Run()
		if err != nil {
			return nil, fmt.Errorf("failed to extract files from under the boot folder:\n%w", err)
		}

		if scheduleAdditionalFile {
			filesStore.additionalFiles[targetPath] = strings.TrimPrefix(targetPath, filesStore.artifactsDir)
		}
	}

	// Find the kdump kernel files matching the initramfs files found earlier.
	for kernelVersion, kdumpBootFiles := range filesStore.kdumpBootFiles {
		kernelBootFiles, exists := filesStore.kernelBootFiles[kernelVersion]
		if exists {
			kdumpBootFiles.vmlinuzPath = kernelBootFiles.vmlinuzPath
		}
	}

	if inputArtifactsStore != nil && inputArtifactsStore.files != nil {

		// Copy the saved config files from the input iso store
		inputSavedConfigsFilePath := inputArtifactsStore.files.savedConfigsFilePath
		exists, err := file.PathExists(inputSavedConfigsFilePath)
		if err != nil {
			return nil, fmt.Errorf("failed to check if the saved config file (%s) exists in the input iso.\n%w", inputSavedConfigsFilePath, err)
		}
		if exists {
			err = file.Copy(inputSavedConfigsFilePath, filesStore.savedConfigsFilePath)
			if err != nil {
				return nil, fmt.Errorf("failed to copy save configuration file from (%s) to (%s):\n%w",
					inputSavedConfigsFilePath, filesStore.savedConfigsFilePath, err)
			}
		}

		// If we started from an input iso (not an input vhd(x)/qcow), then there
		// might be additional files that are not defined in the current user
		// configuration. Below, we loop through the files we have captured so far
		// and append any file that was in the input iso and is not included
		// already. This also ensures that no file from the input iso overwrites
		// a newer version that has just been created.

		// Copy the additional files from the input iso store
		for inputSourceFile, inputTargetFile := range inputArtifactsStore.files.additionalFiles {
			found := false
			for _, targetFile := range filesStore.additionalFiles {
				if inputTargetFile == targetFile {
					found = true
					break
				}
			}

			if !found {
				// Copy the file from the 'input' store to the 'current' store.
				relativeFilePath := strings.TrimPrefix(inputSourceFile, inputArtifactsStore.files.artifactsDir)
				currentSourceFile := filepath.Join(filesStore.artifactsDir, relativeFilePath)
				err = file.Copy(inputSourceFile, currentSourceFile)
				if err != nil {
					return nil, fmt.Errorf("failed to copy (%s) to (%s):\n%w", inputSourceFile, currentSourceFile, err)
				}

				// Update map
				filesStore.additionalFiles[currentSourceFile] = inputTargetFile
			}
		}
	}

	if filesStore.bootEfiPath == "" {
		return nil, fmt.Errorf("failed to find the boot efi file (%s):\n"+
			"this file is provided by the %s package",
			filepath.Base(bootFilesConfig.espBootBinaryPath), distroHandler.ShimPackage())
	}

	if filesStore.grubEfiPath == "" {
		grubBinaryNames := filepath.Base(bootFilesConfig.espGrubBinaryPath)
		if bootFilesConfig.espGrubNoPrefixBinaryPath != "" {
			grubBinaryNames = fmt.Sprintf("%s or %s", filepath.Base(bootFilesConfig.espGrubBinaryPath),
				filepath.Base(bootFilesConfig.espGrubNoPrefixBinaryPath))
		}
		return nil, fmt.Errorf("failed to find the grub efi file (%s):\n"+
			"this file is provided by the %s package",
			grubBinaryNames,
			distroHandler.GrubEfiPackage())
	}

	return filesStore, nil
}

func createIsoInfoStoreFromMountedImage(buildDir string, imageRootDir string, distroHandler DistroHandler,
	toolsChroot *safechroot.Chroot,
) (infoStore *IsoInfoStore, err error) {
	infoStore = &IsoInfoStore{}

	var bindMount *safemount.Mount
	chrootDir := imageRootDir
	if toolsChroot != nil {
		chrootDir = filepath.Join(toolsChroot.RootDir(), toolsRootImageDir)

		bindMount, err = safemount.NewMount(imageRootDir, chrootDir, "", unix.MS_BIND, "", true)
		if err != nil {
			return nil, fmt.Errorf("failed to create image bind mount in tools dir:\n%w", err)
		}
		defer bindMount.Close()
	}

	chroot := safechroot.NewChroot(chrootDir, true /*isExistingDir*/)
	if chroot == nil {
		return nil, fmt.Errorf("failed to create a new chroot object for (%s)", chrootDir)
	}
	defer chroot.Close()

	err = chroot.Initialize("", nil, nil, true /*includeDefaultMounts*/)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize chroot object for (%s):\n%w", chrootDir, err)
	}

	imageSELinuxMode, err := getSELinuxMode(buildDir, chroot, distroHandler)
	if err != nil {
		return nil, fmt.Errorf("failed to determine SELinux mode for (%s):\n%w", chrootDir, err)
	}
	infoStore.seLinuxMode = imageSELinuxMode

	infoStore.dracutPackageInfo, err = distroHandler.GetPackageInformation(chroot, toolsChroot, "dracut")
	if err != nil {
		return nil, fmt.Errorf("failed to determine package information for dracut under (%s):\n%w", chrootDir, err)
	}

	// Note the MIC allows the user to install other selinux policy packages.
	// So, the absence of selinux-policy does not mean that there are no selinux
	// policy packages.
	selinuxPolicyInstalled, err := distroHandler.IsPackageInstalled(chroot, toolsChroot, "selinux-policy")
	if err != nil {
		return nil, fmt.Errorf("failed to check if selinux-policy is installed under (%s):\n%w", chrootDir, err)
	}
	if selinuxPolicyInstalled {
		infoStore.selinuxPolicyPackageInfo, err = distroHandler.GetPackageInformation(chroot, toolsChroot, "selinux-policy")
		if err != nil {
			return nil, fmt.Errorf("failed to determine package information for selinux-policy under (%s):\n%w", chrootDir, err)
		}
	}

	err = chroot.Close()
	if err != nil {
		return nil, err
	}

	if bindMount != nil {
		err := bindMount.CleanClose()
		if err != nil {
			return nil, err
		}
	}

	return infoStore, nil
}

func createIsoFilesStoreFromIsoImage(isoImageFile, storeDir string,
) (filesStore *IsoFilesStore, distroHandler DistroHandler, err error) {
	artifactsDir := filepath.Join(storeDir, "artifacts")

	filesStore = &IsoFilesStore{
		artifactsDir:         artifactsDir,
		savedConfigsFilePath: filepath.Join(artifactsDir, savedConfigsDir, savedConfigsFileName),
	}

	err = extractIsoImageContents(storeDir, isoImageFile, filesStore.artifactsDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to extract iso contents from input iso file (%s):\n%w", isoImageFile, err)
	}

	isoFiles, err := file.EnumerateDirFiles(artifactsDir)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to enumerate expanded iso files under %s:\n%w", artifactsDir, err)
	}

	filesStore.additionalFiles = make(map[string]string)
	filesStore.kernelBootFiles = make(map[string]*KernelBootFiles)
	filesStore.kdumpBootFiles = make(map[string]*KdumpBootFiles)

	// Resolve the distro from the ISO's initrd. Which initrd to read depends on the ISO's initramfsType.
	squashfsPath := filepath.Join(artifactsDir, liveOSImagePath)
	squashfsExists, err := file.PathExists(squashfsPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to check for squashfs at (%s):\n%w", squashfsPath, err)
	}

	// A bootstrap ISO carries a squashfs root plus per-kernel dracut initrds, while a full-OS ISO has no squashfs and
	// instead packs the rootfs into a single initrd. Use the squashfs presence to pick which initrd to read for distro
	// detection.
	var initrdPath string
	if squashfsExists {
		filesStore.squashfsImagePath = squashfsPath

		// Any of the per-kernel dracut initrds is fine for distro detection since they're all from the same OS.
		for _, f := range isoFiles {
			base := filepath.Base(f)
			isInitrd := strings.HasPrefix(base, initramfsPrefix) || strings.HasPrefix(base, initrdPrefix)
			if isInitrd {
				initrdPath = f
				break
			}
		}
		if initrdPath == "" {
			return nil, nil, fmt.Errorf("bootstrap ISO has no per-kernel initrd")
		}
	} else {
		initrdPath = filepath.Join(artifactsDir, isoInitrdPath)
		initrdExists, err := file.PathExists(initrdPath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to check for initrd at (%s):\n%w", initrdPath, err)
		}
		if !initrdExists {
			return nil, nil, fmt.Errorf("full OS ISO has no initrd at expected path (%s)", initrdPath)
		}
	}

	distroHandler, err = NewDistroHandlerFromInitrd(initrdPath)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to detect distro from initrd (%s):\n%w", initrdPath, err)
	}
	bootFilesConfig, err := distroHandler.GetBootArchConfig()
	if err != nil {
		return nil, nil, err
	}
	isoBootBinaryPath := bootFilesConfig.isoBootBinaryPath
	isoGrubBinaryPath := bootFilesConfig.isoGrubBinaryPath

	kernelVersions := collectKernelVersions(isoFiles)

	for _, isoFile := range isoFiles {
		relativeFilePath := strings.TrimPrefix(isoFile, artifactsDir)

		scheduleAdditionalFile := true

		switch relativeFilePath {
		case isoBootBinaryPath:
			filesStore.bootEfiPath = isoFile
			scheduleAdditionalFile = false
		case isoGrubBinaryPath:
			// Note that grubx64NoPrefixBinary is not expected to be present on
			// an existing iso - and hence we do not look for it here.
			// grubx64NoPrefixBinary may exist only on a vhdx/qcow when the
			// grub-noprefix package is installed. When such images are
			// converted to an iso, we rename the grub binary to its regular
			// name (grubx64.efi).
			filesStore.grubEfiPath = isoFile
			scheduleAdditionalFile = false
		case isoGrubCfgPath:
			filesStore.isoGrubCfgPath = isoFile
			// We will place the pxe grub config next to the iso grub config.
			filesStore.pxeGrubCfgPath = filepath.Join(filepath.Dir(filesStore.isoGrubCfgPath), pxeGrubCfg)
			scheduleAdditionalFile = false
		case liveOSImagePath:
			filesStore.squashfsImagePath = isoFile
			// the squashfs image file is added to the additional file list
			// by a different part of the code
			scheduleAdditionalFile = false
		case isoInitrdPath:
			filesStore.initrdImagePath = isoFile
			scheduleAdditionalFile = false
		case savedConfigsFileNamePath:
			filesStore.savedConfigsFilePath = isoFile
			scheduleAdditionalFile = false
		case isoBootImagePath:
			filesStore.isoBootImagePath = isoFile
			scheduleAdditionalFile = false
		default:
			scheduleAdditionalFile = storeIfKernelSpecificFile(filesStore, isoFile, kernelVersions)
		}

		if scheduleAdditionalFile {
			filesStore.additionalFiles[isoFile] = strings.TrimPrefix(isoFile, artifactsDir)
		}
	}

	return filesStore, distroHandler, nil
}

func createIsoInfoStoreFromIsoImage(savedConfigFile string) (infoStore *IsoInfoStore, err error) {
	savedConfigs, err := loadSavedConfigs(savedConfigFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load saved configurations (%s):\n%w", savedConfigFile, err)
	}

	infoStore = &IsoInfoStore{}

	// Need to populate the dracut package information from the saved copy
	// since we will not expand the rootfs and inspect its contents to get
	// such information.
	infoStore = &IsoInfoStore{
		kdumpBootFiles:           savedConfigs.LiveOS.KdumpBootFiles,
		dracutPackageInfo:        savedConfigs.OS.DracutPackageInfo,
		selinuxPolicyPackageInfo: savedConfigs.OS.SELinuxPolicyPackageInfo,
	}

	return infoStore, nil
}

func createIsoArtifactStoreFromMountedImage(inputArtifactsStore *IsoArtifactsStore, imageRootDir string,
	storeDir string, distroHandler DistroHandler, toolsChroot *safechroot.Chroot,
) (artifactStore *IsoArtifactsStore, err error) {
	err = os.MkdirAll(storeDir, os.ModePerm)
	if err != nil {
		return nil, fmt.Errorf("failed to create folder %s:\n%w", storeDir, err)
	}

	artifactStore = &IsoArtifactsStore{}

	filesStore, err := createIsoFilesStoreFromMountedImage(inputArtifactsStore, imageRootDir, storeDir, distroHandler)
	if err != nil {
		return nil, err
	}
	artifactStore.files = filesStore

	infoStore, err := createIsoInfoStoreFromMountedImage(storeDir, imageRootDir, distroHandler, toolsChroot)
	if err != nil {
		return nil, err
	}
	artifactStore.info = infoStore

	return artifactStore, nil
}

func createIsoArtifactStoreFromIsoImage(isoImageFile, storeDir string,
) (artifactStore *IsoArtifactsStore, distroHandler DistroHandler, err error) {
	logger.Log.Debugf("Creating ISO store (%s) from (%s)", storeDir, isoImageFile)

	err = os.MkdirAll(storeDir, os.ModePerm)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create folder %s:\n%w", storeDir, err)
	}

	artifactStore = &IsoArtifactsStore{}

	filesStore, distroHandler, err := createIsoFilesStoreFromIsoImage(isoImageFile, storeDir)
	if err != nil {
		return nil, nil, err
	}
	artifactStore.files = filesStore

	infoStore, err := createIsoInfoStoreFromIsoImage(filesStore.savedConfigsFilePath)
	if err != nil {
		return nil, nil, err
	}
	artifactStore.info = infoStore

	return artifactStore, distroHandler, nil
}

func fileExistsToString(filePath string) string {
	exists, err := file.PathExists(filePath)
	if err != nil {
		return fmt.Sprintf("%s (failed to check file):%s", filePath, err.Error())
	}
	if exists {
		return " e " + filePath
	}
	return "!e " + filePath
}

func dumpKernelBootFiles(kernelBootFiles *KernelBootFiles) {
	if kernelBootFiles == nil {
		logger.Log.Debugf("-- -- not defined")
		return
	}

	logger.Log.Debugf("-- -- vmlinuzPath           = %s", fileExistsToString(kernelBootFiles.vmlinuzPath))
	logger.Log.Debugf("-- -- initrdImagePath       = %s", fileExistsToString(kernelBootFiles.initrdImagePath))
	for _, otherFile := range kernelBootFiles.otherFiles {
		logger.Log.Debugf("-- -- otherFile             = %s", fileExistsToString(otherFile))
	}
}

func dumpKdumpBootFiles(kdumpBootFiles *KdumpBootFiles) {
	if kdumpBootFiles == nil {
		logger.Log.Debugf("-- -- not defined")
		return
	}

	logger.Log.Debugf("-- -- vmlinuzPath           = %s", fileExistsToString(kdumpBootFiles.vmlinuzPath))
	logger.Log.Debugf("-- -- initrdImagePath       = %s", fileExistsToString(kdumpBootFiles.initrdImagePath))
}

func dumpFilesStore(filesStore *IsoFilesStore) {
	logger.Log.Debugf("Files Store")
	if filesStore == nil {
		logger.Log.Debugf("-- not defined")
		return
	}
	logger.Log.Debugf("-- artifactsDir             = %s", fileExistsToString(filesStore.artifactsDir))
	logger.Log.Debugf("-- bootEfiPath              = %s", fileExistsToString(filesStore.bootEfiPath))
	logger.Log.Debugf("-- grubEfiPath              = %s", fileExistsToString(filesStore.grubEfiPath))
	logger.Log.Debugf("-- isoBootImagePath         = %s", fileExistsToString(filesStore.isoBootImagePath))
	logger.Log.Debugf("-- isoGrubCfgPath           = %s", fileExistsToString(filesStore.isoGrubCfgPath))
	logger.Log.Debugf("-- pxeGrubCfgPath           = %s", fileExistsToString(filesStore.pxeGrubCfgPath))
	logger.Log.Debugf("-- savedConfigsFilePath     = %s", fileExistsToString(filesStore.savedConfigsFilePath))
	logger.Log.Debugf("-- kernel file groups")
	for key, value := range filesStore.kernelBootFiles {
		logger.Log.Debugf("-- - version               = %s", key)
		dumpKernelBootFiles(value)
	}
	logger.Log.Debugf("-- kdump file groups")
	for key, value := range filesStore.kdumpBootFiles {
		logger.Log.Debugf("-- - version               = %s", key)
		dumpKdumpBootFiles(value)
	}
	logger.Log.Debugf("-- initrdImagePath          = %s", fileExistsToString(filesStore.initrdImagePath))
	logger.Log.Debugf("-- squashfsImagePath        = %s", fileExistsToString(filesStore.squashfsImagePath))
	logger.Log.Debugf("-- additionalFiles          =")
	for key, value := range filesStore.additionalFiles {
		logger.Log.Debugf("-- -- localPath: %s, isoPath: %s\n", fileExistsToString(key), value)
	}
}

func dumpInfoStore(infoStore *IsoInfoStore) {
	logger.Log.Debugf("Info Store")
	if infoStore == nil {
		logger.Log.Debugf("-- not defined")
		return
	}
	if infoStore.kdumpBootFiles != nil {
		logger.Log.Debugf("-- kdumpBootFiles       = %s", *infoStore.kdumpBootFiles)
	} else {
		logger.Log.Debugf("-- kdumpBootFiles       = not defined")
	}
	logger.Log.Debugf("-- seLinuxMode          = %s", infoStore.seLinuxMode)
	if infoStore.dracutPackageInfo != nil {
		logger.Log.Debugf("-- dracut package info  = %s", infoStore.dracutPackageInfo.getFullVersionString())
	} else {
		logger.Log.Debugf("-- dracut package info  = unavailable")
	}
	if infoStore.selinuxPolicyPackageInfo != nil {
		logger.Log.Debugf("-- selinux package info = %s", infoStore.selinuxPolicyPackageInfo.getFullVersionString())
	} else {
		logger.Log.Debugf("-- selinux package info = unavailable")
	}
}

func dumpArtifactsStore(artifactStore *IsoArtifactsStore, title string) {
	logger.Log.Debugf("Artifacts Store - %s", title)
	if artifactStore == nil {
		logger.Log.Debugf("-- not defined")
		return
	}
	dumpFilesStore(artifactStore.files)
	dumpInfoStore(artifactStore.info)
}
