// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/initrdutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/isogenerator"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safemount"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/targetos"
	"github.com/sirupsen/logrus"
	"golang.org/x/sys/unix"
)

const (
	bootDirPermissions = 0o700

	initKernelInitrdPath = "/init"
	initBinaryInitrdPath = "/lib/systemd/systemd"

	dracutConfigTemplate = `add_dracutmodules+=" %s "
add_drivers+=" overlay "
hostonly="no"
`

	// the total size of a collection of files is multiplied by the
	// expansionSafetyFactor to estimate a disk size sufficient to hold those
	// files.
	expansionSafetyFactor = 2.0

	// This folder is necessary to include in the initrd image so that the
	// emergency shell can work correctly with the keyboard.
	usrLibLocaleDir = "/usr/lib/locale"
)

type StageFile struct {
	sourcePath    string
	targetRelPath string
	targetName    string
}

// Cleans /boot, preserving entries that match saveGlobPatterns and the contents of matching directories.
// Patterns are relative to /boot and start with "/", for example "/loader/entries/*.conf".
func cleanBootDirectory(bootFolder string, saveGlobPatterns []string) error {
	logger.Log.Infof("Cleaning /boot")

	for _, pattern := range saveGlobPatterns {
		if _, err := filepath.Match(pattern, ""); err != nil {
			return fmt.Errorf("invalid /boot save pattern (%q):\n%w", pattern, err)
		}
	}

	info, err := os.Lstat(bootFolder)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to inspect (%s):\n%w", bootFolder, err)
	}

	var clean func(path, bootPath string, isDir bool) (bool, error)
	clean = func(path, bootPath string, isDir bool) (bool, error) {
		for _, pattern := range saveGlobPatterns {
			matched, err := filepath.Match(pattern, bootPath)
			if err != nil {
				return false, fmt.Errorf("invalid /boot save pattern (%q):\n%w", pattern, err)
			}
			if matched {
				return true, nil
			}
		}

		if isDir {
			entries, err := os.ReadDir(path)
			if err != nil {
				return false, fmt.Errorf("failed to read directory (%s):\n%w", path, err)
			}

			keep := false
			for _, entry := range entries {
				name := entry.Name()
				childKept, err := clean(filepath.Join(path, name), filepath.Join(bootPath, name), entry.IsDir())
				if err != nil {
					return false, err
				}
				keep = keep || childKept
			}
			if keep {
				return true, nil
			}
		}

		if err := os.Remove(path); err != nil {
			return false, fmt.Errorf("failed to remove (%s):\n%w", path, err)
		}
		return false, nil
	}

	_, err = clean(bootFolder, "/", info.IsDir())
	return err
}

func cleanFullOSFolderForLiveOS(fullOSDir string, kdumpBootFiles *imagecustomizerapi.KdumpBootFilesType,
	kdumpBootFilesMap map[string]*KdumpBootFiles, saveBootGlobs []string,
) error {
	fstabFile := filepath.Join(fullOSDir, "/etc/fstab")
	logger.Log.Debugf("Deleting fstab from %s", fstabFile)

	err := os.Remove(fstabFile)
	if err != nil {
		return fmt.Errorf("failed to delete fstab:\n%w", err)
	}

	bootFolder := filepath.Join(fullOSDir, "boot")
	err = cleanBootDirectory(bootFolder, saveBootGlobs)
	if err != nil {
		return fmt.Errorf("failed to remove the /boot folder from the source image:\n%w", err)
	}

	keepKdumpBootFiles := false
	if kdumpBootFiles != nil && *kdumpBootFiles == imagecustomizerapi.KdumpBootFilesTypeKeep {
		keepKdumpBootFiles = true
	}

	// Restore kdump files if desired and they exist
	if keepKdumpBootFiles && kdumpBootFilesMap != nil && len(kdumpBootFilesMap) > 0 {
		err := os.MkdirAll(bootFolder, bootDirPermissions)
		if err != nil {
			return fmt.Errorf("failed to re-create directory (%s):\n%w", bootFolder, err)
		}

		for _, kdumpBootFiles := range kdumpBootFilesMap {
			// Note that kdump boot files pair is created if the initramfs*kdump.img
			// file is found. There is a possibility that the initramfs*kdump.img is
			// found, but the corresponding kernel file is not. So, we need to check
			// if it has really been found, before copying it.
			if kdumpBootFiles.vmlinuzPath != "" {
				logger.Log.Infof("Restoring %s", kdumpBootFiles.vmlinuzPath)
				restoredFilePath := filepath.Join(bootFolder, filepath.Base(kdumpBootFiles.vmlinuzPath))
				err := file.Copy(kdumpBootFiles.vmlinuzPath, restoredFilePath)
				if err != nil {
					return fmt.Errorf("failed to copy (%s) to (%s):\n%w", kdumpBootFiles.vmlinuzPath, restoredFilePath, err)
				}
			}
			logger.Log.Infof("Restoring %s", kdumpBootFiles.initrdImagePath)
			restoredFilePath := filepath.Join(bootFolder, filepath.Base(kdumpBootFiles.initrdImagePath))
			err = file.Copy(kdumpBootFiles.initrdImagePath, restoredFilePath)
			if err != nil {
				return fmt.Errorf("failed to copy (%s) to (%s):\n%w", kdumpBootFiles.initrdImagePath, restoredFilePath, err)
			}
		}
	}

	return nil
}

func createFullOSInitrdImage(writeableRootfsDir string, kernelKdumpFiles *imagecustomizerapi.KdumpBootFilesType,
	kdumpBootFilesMap map[string]*KdumpBootFiles, outputInitrdPath string, saveBootGlobs []string,
) error {
	logger.Log.Infof("Creating full OS initrd")

	err := cleanFullOSFolderForLiveOS(writeableRootfsDir, kernelKdumpFiles, kdumpBootFilesMap, saveBootGlobs)
	if err != nil {
		return fmt.Errorf("failed to clean root filesystem directory (%s):\n%w", writeableRootfsDir, err)
	}

	initKernelLocalPath := filepath.Join(writeableRootfsDir, initKernelInitrdPath)

	exists, err := file.PathExists(initKernelLocalPath)
	if err != nil {
		return fmt.Errorf("failed to check if (%s) exists:\n%w", initKernelLocalPath, err)
	}
	if !exists {
		err = os.Symlink(initBinaryInitrdPath, initKernelLocalPath)
		if err != nil {
			return fmt.Errorf("failed to create symlink (%s):\n%w", initKernelLocalPath, err)
		}
	}

	err = initrdutils.CreateInitrdImageFromFolder(writeableRootfsDir, outputInitrdPath)
	if err != nil {
		return fmt.Errorf("failed to create the initrd image:\n%w", err)
	}

	return nil
}

func createBootstrapInitrdImage(writeableRootfsDir, kernelVersion, outputInitrdPath string,
	distroHandler DistroHandler, toolsChroot *safechroot.Chroot,
) error {
	logger.Log.Infof("Creating bootstrap initrd for %s", kernelVersion)

	dracutModules := distroHandler.LiveOSInitrdDracutModules()
	dracutConfig := fmt.Sprintf(dracutConfigTemplate, strings.Join(dracutModules, " "))
	dracutConfigFile := filepath.Join(writeableRootfsDir, "/etc/dracut.conf.d/20-live-cd.conf")
	err := file.Write(dracutConfig, dracutConfigFile)
	if err != nil {
		return fmt.Errorf("failed to create %s:\n%w", dracutConfigFile, err)
	}
	defer os.Remove(dracutConfigFile)

	var bindMount *safemount.Mount
	chrootDir := writeableRootfsDir
	if toolsChroot != nil {
		chrootDir = filepath.Join(toolsChroot.RootDir(), toolsRootImageDir)

		bindMount, err = safemount.NewMount(writeableRootfsDir, chrootDir, "", unix.MS_BIND, "", true)
		if err != nil {
			return fmt.Errorf("failed to create image bind mount in tools dir:\n%w", err)
		}
		defer bindMount.Close()
	}

	chroot := safechroot.NewChroot(chrootDir, true /*isExistingDir*/)
	if chroot == nil {
		return fmt.Errorf("failed to create a new chroot object for (%s)", chrootDir)
	}
	defer chroot.Close()

	err = chroot.Initialize("", nil, nil, true /*includeDefaultMounts*/)
	if err != nil {
		return fmt.Errorf("failed to initialize chroot object for %s:\n%w", chrootDir, err)
	}

	requiredPackages := distroHandler.LiveOSRequiredPackages()
	for _, requiredPackage := range requiredPackages {
		logger.Log.Debugf("Checking if (%s) is installed", requiredPackage)
		installed, err := distroHandler.IsPackageInstalled(chroot, toolsChroot, requiredPackage)
		if err != nil {
			return fmt.Errorf("failed to check if package (%s) is installed:\n%w", requiredPackage, err)
		}
		if !installed {
			return fmt.Errorf("package (%s) is not installed:\nthe following packages must be installed to generate an iso: %v", requiredPackage, requiredPackages)
		}
	}

	initrdPathInChroot := "/initrd.img"
	dracutParams := []string{
		initrdPathInChroot,
		"--kver", kernelVersion,
		"--filesystems", "squashfs",
		"--include", usrLibLocaleDir, usrLibLocaleDir,
	}

	err = shell.NewExecBuilder("dracut", dracutParams...).
		LogLevel(logrus.DebugLevel, logrus.DebugLevel).
		Chroot(chroot.ChrootDir()).
		Execute()
	if err != nil {
		return fmt.Errorf("failed to run dracut:\n%w", err)
	}

	err = chroot.Close()
	if err != nil {
		return err
	}

	if bindMount != nil {
		err := bindMount.CleanClose()
		if err != nil {
			return err
		}
	}

	generatedInitrdPath := filepath.Join(writeableRootfsDir, initrdPathInChroot)
	err = file.Move(generatedInitrdPath, outputInitrdPath)
	if err != nil {
		return fmt.Errorf("failed to copy generated initrd:\n%w", err)
	}

	return nil
}

func createSquashfsImage(writeableRootfsDir string, kdumpBootFiles *imagecustomizerapi.KdumpBootFilesType,
	kdumpBootFilesMap map[string]*KdumpBootFiles, outputSquashfsPath string, saveBootGlobs []string,
) error {
	logger.Log.Infof("Creating squashfs")

	err := cleanFullOSFolderForLiveOS(writeableRootfsDir, kdumpBootFiles, kdumpBootFilesMap, saveBootGlobs)
	if err != nil {
		return fmt.Errorf("failed to clean root filesystem directory (%s):\n%w", writeableRootfsDir, err)
	}

	exists, err := file.PathExists(outputSquashfsPath)
	if err == nil && exists {
		err = os.Remove(outputSquashfsPath)
		if err != nil {
			return fmt.Errorf("failed to delete existing squashfs image (%s):\n%w", outputSquashfsPath, err)
		}
	}

	// '-xattrs' allows SELinux labeling to be retained within the squashfs.
	mksquashfsParams := []string{writeableRootfsDir, outputSquashfsPath, "-xattrs"}
	err = shell.ExecuteLive(true, "mksquashfs", mksquashfsParams...)
	if err != nil {
		return fmt.Errorf("failed to create squashfs:\n%w", err)
	}

	return nil
}

func stageLiveOSFile(stageDirPath string, stageFile StageFile) error {
	targetPath := ""
	if stageFile.targetName == "" {
		targetPath = filepath.Join(stageDirPath, stageFile.targetRelPath, filepath.Base(stageFile.sourcePath))
	} else {
		targetPath = filepath.Join(stageDirPath, stageFile.targetRelPath, stageFile.targetName)
	}
	targetDir := filepath.Dir(targetPath)
	err := os.MkdirAll(targetDir, os.ModePerm)
	if err != nil {
		return fmt.Errorf("failed to create destination directory (%s):\n%w", targetDir, err)
	}

	// Skip dangling symlinks. Some kernel boot files (e.g. Azure Linux 4.0's symvers-<ver>.xz, a symlink into
	// /lib/modules/<ver>/) dangle in the flattened artifacts directory. They are kernel module-build artifacts that
	// are not needed to boot, and a dangling symlink on the boot media serves no purpose while potentially breaking
	// consumers that extract the artifacts onto a real filesystem.
	if info, lerr := os.Lstat(stageFile.sourcePath); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		if _, serr := os.Stat(stageFile.sourcePath); serr != nil {
			if !os.IsNotExist(serr) {
				return fmt.Errorf("failed to stat symlink target while staging Live OS file (%s):\n%w", stageFile.sourcePath, serr)
			}
			logger.Log.Debugf("Skipping dangling symlink while staging Live OS file (%s)", stageFile.sourcePath)
			return nil
		}
	}

	// Preserve symlinks rather than dereferencing them. The artifacts were copied in with --no-dereference, so stage
	// them the same way; mkisofs records the symlinks via Rock Ridge. Regular files fall through to a normal copy.
	err = file.NewFileCopyBuilder(stageFile.sourcePath, targetPath).
		SetNoDereference().
		Run()
	if err != nil {
		return fmt.Errorf("failed to stage file from (%s) to (%s):\n%w", stageFile.sourcePath, targetPath, err)
	}

	return nil
}

func stageLiveOSFiles(initramfsType imagecustomizerapi.InitramfsImageType, outputFormat imagecustomizerapi.ImageFormatType,
	filesStore *IsoFilesStore, kdumpBootFiles *imagecustomizerapi.KdumpBootFilesType,
	additionalIsoFiles imagecustomizerapi.AdditionalFileList, stagingDir string,
) error {
	err := os.RemoveAll(stagingDir)
	if err != nil {
		return err
	}

	err = os.MkdirAll(stagingDir, os.ModePerm)
	if err != nil {
		return err
	}

	artifactsToLiveOSMap := []StageFile{}

	for _, kernelFiles := range filesStore.kernelBootFiles {
		artifactsToLiveOSMap = append(artifactsToLiveOSMap,
			StageFile{
				sourcePath:    kernelFiles.vmlinuzPath,
				targetRelPath: "boot",
			})

		for _, otherKernelFile := range kernelFiles.otherFiles {
			artifactsToLiveOSMap = append(artifactsToLiveOSMap,
				StageFile{
					sourcePath:    otherKernelFile,
					targetRelPath: "boot",
				})
		}
	}

	// If kdump boot files are not kept under the /boot folder in the full OS
	// image, we need to include them directly on the Live OS media or else we
	// lose them completely.
	if kdumpBootFiles != nil && *kdumpBootFiles == imagecustomizerapi.KdumpBootFilesTypeNone {
		for _, kernelFiles := range filesStore.kdumpBootFiles {
			artifactsToLiveOSMap = append(artifactsToLiveOSMap,
				StageFile{
					sourcePath:    kernelFiles.vmlinuzPath,
					targetRelPath: "boot",
				})
			artifactsToLiveOSMap = append(artifactsToLiveOSMap,
				StageFile{
					sourcePath:    kernelFiles.initrdImagePath,
					targetRelPath: "boot",
				})
		}
	}

	switch initramfsType {
	case imagecustomizerapi.InitramfsImageTypeFullOS:
		artifactsToLiveOSMap = append(artifactsToLiveOSMap,
			StageFile{
				sourcePath:    filesStore.initrdImagePath,
				targetRelPath: "boot",
			})
	case imagecustomizerapi.InitramfsImageTypeBootstrap:
		for _, kernelBootFiles := range filesStore.kernelBootFiles {
			artifactsToLiveOSMap = append(artifactsToLiveOSMap,
				StageFile{
					sourcePath:    kernelBootFiles.initrdImagePath,
					targetRelPath: "boot",
				})
		}
	}

	switch outputFormat {
	case imagecustomizerapi.ImageFormatTypeIso:
		artifactsToLiveOSMap = append(artifactsToLiveOSMap,
			StageFile{
				sourcePath:    filesStore.isoBootImagePath,
				targetRelPath: "boot/grub2",
			})
		artifactsToLiveOSMap = append(artifactsToLiveOSMap,
			StageFile{
				sourcePath:    filesStore.isoGrubCfgPath,
				targetRelPath: "boot/grub2",
				targetName:    "grub.cfg",
			})
	case imagecustomizerapi.ImageFormatTypePxeDir, imagecustomizerapi.ImageFormatTypePxeTar:
		artifactsToLiveOSMap = append(artifactsToLiveOSMap,
			StageFile{
				sourcePath:    filesStore.pxeGrubCfgPath,
				targetRelPath: "boot/grub2",
				targetName:    "grub.cfg",
			})
	default:
		return fmt.Errorf("unsupported output format while staging file for Live OS output:\n%v", outputFormat)
	}

	// Add optional squashfs file if it exists.
	if filesStore.squashfsImagePath != "" {
		exists, err := file.PathExists(filesStore.squashfsImagePath)
		if err != nil {
			return fmt.Errorf("failed to check if (%s) exists:\n%w", filesStore.squashfsImagePath, err)
		}
		if exists {
			artifactsToLiveOSMap = append(artifactsToLiveOSMap,
				StageFile{
					sourcePath:    filesStore.squashfsImagePath,
					targetRelPath: liveOSDir,
				})
		}
	}

	// Add optional saved config file if it exists.
	if filesStore.savedConfigsFilePath != "" {
		exists, err := file.PathExists(filesStore.savedConfigsFilePath)
		if err != nil {
			return fmt.Errorf("failed to check if (%s) exists:\n%w", filesStore.savedConfigsFilePath, err)
		}
		if exists {
			artifactsToLiveOSMap = append(artifactsToLiveOSMap,
				StageFile{
					sourcePath:    filesStore.savedConfigsFilePath,
					targetRelPath: savedConfigsDir,
				})
		}
	}

	// Add additional files
	// - This is typically populated if a previous run added additional files.
	for source, isoRelativePath := range filesStore.additionalFiles {
		isoRelativeDir := filepath.Dir(isoRelativePath)
		artifactsToLiveOSMap = append(artifactsToLiveOSMap,
			StageFile{
				sourcePath:    source,
				targetRelPath: isoRelativeDir,
			})
	}

	// Stage the files
	for _, stageFile := range artifactsToLiveOSMap {
		err = stageLiveOSFile(stagingDir, stageFile)
		if err != nil {
			return fmt.Errorf("failed to stage (%s):\n%w", stageFile.sourcePath, err)
		}
	}

	// Stage config-defined additional files
	// - This is typically populated if the current configuration defines
	//   additional files. Source paths have already been resolved to absolute paths.
	var filesToCopy []safechroot.FileToCopy
	for _, additionalFile := range additionalIsoFiles {
		fileToCopy := safechroot.FileToCopy{
			Src:         additionalFile.Source,
			Content:     additionalFile.Content,
			Dest:        additionalFile.Destination,
			Permissions: (*fs.FileMode)(additionalFile.Permissions),
		}
		filesToCopy = append(filesToCopy, fileToCopy)
	}

	err = safechroot.AddFilesToDestination(stagingDir, filesToCopy...)
	if err != nil {
		return fmt.Errorf("failed to stage config-defined additional files:\n%w", err)
	}

	// Apply Rufus workaround
	err = isogenerator.ApplyRufusWorkaround(filesStore.bootEfiPath, filesStore.grubEfiPath, stagingDir)
	if err != nil {
		return fmt.Errorf("failed to apply Rufus work-around:\n%w", err)
	}

	return nil
}

func createIsoImage(buildDir string, initramfsType imagecustomizerapi.InitramfsImageType, filesStore *IsoFilesStore,
	kdumpBootFiles *imagecustomizerapi.KdumpBootFilesType, additionalIsoFiles imagecustomizerapi.AdditionalFileList,
	outputImagePath string, distroHandler DistroHandler,
) error {
	stagingDir := filepath.Join(buildDir, "iso-staging")

	err := stageLiveOSFiles(initramfsType, imagecustomizerapi.ImageFormatTypeIso, filesStore,
		kdumpBootFiles, additionalIsoFiles, stagingDir)
	if err != nil {
		return fmt.Errorf("failed to stage one or more iso files:\n%w", err)
	}

	if grubPrefixDir := distroHandler.LiveOSGrubEfiPrefixDir(); grubPrefixDir != "" {
		err = writeGrubPrefixRedirector(stagingDir, grubPrefixDir, isogenerator.DefaultVolumeId)
		if err != nil {
			return fmt.Errorf("failed to stage grub prefix redirector:\n%w", err)
		}
	}

	biosBootEnabled := false
	biosFilesDirPath := ""
	err = isogenerator.BuildIsoImage(stagingDir, biosBootEnabled, biosFilesDirPath, outputImagePath)
	if err != nil {
		return fmt.Errorf("failed to create (%s) using the (%s) folder:\n%w", outputImagePath, stagingDir, err)
	}

	return nil
}

// writeGrubPrefixRedirector writes a minimal grub.cfg into grubPrefixDir (the directory the grub EFI binary uses as
// its baked-in 'prefix', e.g. EFI/azurelinux) within rootDir, and chains to the real configuration at isoGrubCfgPath.
// BLS-style distros (Azure Linux 4.0, Fedora) ship a grub binary whose prefix points at EFI/<distro> rather than the
// boot media root, so without this file grub would look for <prefix>/grub.cfg, find nothing, and drop to the 'grub>'
// rescue prompt.
//
// How $root is established before chaining depends on the boot media: for media grub must locate by filesystem label
// (the ISO), pass its volume id in searchVolumeId so the redirector issues a 'search --label'; for network boot (PXE)
// pass "" because $root is already the TFTP device grub was network-loaded from.
func writeGrubPrefixRedirector(rootDir, grubPrefixDir, searchVolumeId string) error {
	redirector := ""
	if searchVolumeId != "" {
		redirector = fmt.Sprintf("search --label %s --set root\n", searchVolumeId)
	}
	redirector += fmt.Sprintf("set prefix=($root)%s\nconfigfile ($root)%s\n", grubCfgDir, isoGrubCfgPath)

	targetPath := filepath.Join(rootDir, grubPrefixDir, isoGrubCfg)
	err := os.MkdirAll(filepath.Dir(targetPath), os.ModePerm)
	if err != nil {
		return fmt.Errorf("failed to create grub prefix directory (%s):\n%w", filepath.Dir(targetPath), err)
	}

	err = file.Write(redirector, targetPath)
	if err != nil {
		return fmt.Errorf("failed to write grub prefix redirector (%s):\n%w", targetPath, err)
	}

	return nil
}

func getSizeOnDiskInBytes(fileOrDir string) (size uint64, err error) {
	logger.Log.Debugf("Calculating total size for (%s)", fileOrDir)

	duStdout, _, err := shell.Execute("du", "-s", fileOrDir)
	if err != nil {
		return 0, fmt.Errorf("failed to find the size of the specified file/dir using 'du' for (%s):\n%w", fileOrDir, err)
	}

	// parse and get count and unit
	diskSizeRegex := regexp.MustCompile(`^(\d+)\s+`)
	matches := diskSizeRegex.FindStringSubmatch(duStdout)
	if matches == nil || len(matches) < 2 {
		return 0, fmt.Errorf("failed to parse 'du -s' output (%s)", duStdout)
	}

	sizeInKbsString := matches[1]
	sizeInKbs, err := strconv.ParseUint(sizeInKbsString, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse disk size (%d):\n%w", sizeInKbs, err)
	}

	return sizeInKbs * diskutils.KiB, nil
}

func getDiskSizeEstimateInMBs(filesOrDirs []string, safetyFactor float64) (size uint64, err error) {
	totalSizeInBytes := uint64(0)
	for _, fileOrDir := range filesOrDirs {
		sizeInBytes, err := getSizeOnDiskInBytes(fileOrDir)
		if err != nil {
			return 0, fmt.Errorf("failed to get the size of (%s) on disk while estimating total disk size:\n%w", fileOrDir, err)
		}
		totalSizeInBytes += sizeInBytes
	}

	sizeInMBs := totalSizeInBytes/diskutils.MiB + 1
	estimatedSizeInMBs := uint64(float64(sizeInMBs) * safetyFactor)
	return estimatedSizeInMBs, nil
}

func createWriteableImageFromArtifacts(buildDir string, inputArtifactsStore *IsoArtifactsStore, rawImageFile string) error {
	logger.Log.Infof("Creating full OS writeable image from ISO artifacts")

	rootfsDir, err := os.MkdirTemp(buildDir, "tmp-full-os-root-")
	if err != nil {
		return fmt.Errorf("failed to create temporary mount folder for squashfs:\n%w", err)
	}
	defer os.RemoveAll(rootfsDir)

	squashfsExists, err := file.PathExists(inputArtifactsStore.files.squashfsImagePath)
	if err != nil {
		return fmt.Errorf("failed to check if the squash root file system image exists (%s):\n%w", inputArtifactsStore.files.squashfsImagePath, err)
	}

	var squashfsLoopDevice *safeloopback.Loopback
	var squashfsMount *safemount.Mount

	if squashfsExists {
		logger.Log.Infof("Detected bootstrap OS initrd configuration")
		squashfsLoopDevice, err = safeloopback.NewLoopback(inputArtifactsStore.files.squashfsImagePath)
		if err != nil {
			return fmt.Errorf("failed to create loop device for (%s):\n%w", inputArtifactsStore.files.squashfsImagePath, err)
		}
		defer squashfsLoopDevice.Close()

		squashfsMount, err = safemount.NewMount(squashfsLoopDevice.DevicePath(), rootfsDir,
			"squashfs" /*fstype*/, 0 /*flags*/, "" /*data*/, false /*makeAndDelete*/)
		if err != nil {
			return err
		}
		defer squashfsMount.Close()
	} else {
		logger.Log.Infof("Detected full OS initrd configuration")
		err = initrdutils.CreateFolderFromInitrdImage(inputArtifactsStore.files.initrdImagePath, rootfsDir)
		if err != nil {
			return fmt.Errorf("failed to extract files from the initrd image (%s):\n%w", inputArtifactsStore.files.initrdImagePath, err)
		}
	}

	logger.Log.Debugf("Populated (%s) with full file system", rootfsDir)

	// boot folder (from artifacts)
	artifactsBootDir := filepath.Join(inputArtifactsStore.files.artifactsDir, "boot")

	imageContentList := []string{
		rootfsDir,
		inputArtifactsStore.files.bootEfiPath,
		inputArtifactsStore.files.grubEfiPath,
		artifactsBootDir,
	}

	// estimate the new disk size
	safeDiskSizeMB, err := getDiskSizeEstimateInMBs(imageContentList, expansionSafetyFactor)
	if err != nil {
		return fmt.Errorf("failed to calculate the disk size of %s:\n%w", rootfsDir, err)
	}

	logger.Log.Debugf("safeDiskSizeMB = %d", safeDiskSizeMB)

	// define a disk layout with a boot partition and a rootfs partition
	maxDiskSizeMB := imagecustomizerapi.DiskSize(safeDiskSizeMB * diskutils.MiB)
	partitionStart := imagecustomizerapi.DiskSize(1 * diskutils.MiB)

	diskConfig := imagecustomizerapi.Disk{
		PartitionTableType: imagecustomizerapi.PartitionTableTypeGpt,
		MaxSize:            &maxDiskSizeMB,
		Partitions: []imagecustomizerapi.Partition{
			{
				Id:    "rootfs",
				Start: &partitionStart,
			},
		},
	}

	// Validate and populate computed partition fields (e.g. End, Size) that are
	// required by downstream code such as diskConfigToImager.
	err = diskConfig.IsValid()
	if err != nil {
		return fmt.Errorf("failed to validate disk config for writeable image:\n%w", err)
	}

	fileSystemConfigs := []imagecustomizerapi.FileSystem{
		{
			DeviceId:    "rootfs",
			PartitionId: "rootfs",
			Type:        imagecustomizerapi.FileSystemTypeExt4,
			MountPoint: &imagecustomizerapi.MountPoint{
				Path: "/",
			},
		},
	}

	targetOs, err := targetos.GetInstalledTargetOs(rootfsDir)
	if err != nil {
		return fmt.Errorf("failed to determine target OS of ISO squashfs:\n%w", err)
	}

	distroHandler, err := NewDistroHandler(targetOs)
	if err != nil {
		return err
	}

	// populate the newly created disk image with content from the squash fs
	installOSFunc := func(imageChroot *safechroot.Chroot) error {
		logger.Log.Infof("Installing files to empty image")
		// At the point when this copy will be executed, both the boot and the
		// root partitions will be mounted, and the files of /boot/efi will
		// land on the boot partition, while the rest will be on the rootfs
		// partition.
		err := copyPartitionFiles(rootfsDir+"/.", imageChroot.RootDir())
		if err != nil {
			return fmt.Errorf("failed to copy squashfs contents to a writeable disk:\n%w", err)
		}

		// Note that before the LiveOS ISO is first created, the boot folder is
		// removed from the squashfs since it is not needed. The boot artifacts
		// are stored directly on the ISO media outside the squashfs image.
		// Now that we are re-constructing the full file system, we need to
		// pull the boot artifacts back into the full file system so that
		// it is restored to its original state and subsequent customization
		// or extraction can proceed transparently.
		//
		// We are disabling the --no-clobber option since the target boot
		// folder may have common files already from the previous steps.
		// This can happen when kdump boot files are set to 'keep' in the
		// input iso which will result in two copies of the kernel vmlinux
		// file:
		// - one from the iso media
		// - one from the full OS image (next to the initramfs kdump.img file).
		// When the OS is being re-constructed, the attempt to re-copy the
		// kernel vmlinuz file will fail if we use --no-clobber. So, we disable
		// it here while coying the boot files from the artifacts.
		err = copyPartitionFilesWithOptions(artifactsBootDir, imageChroot.RootDir(), false /*noClobber*/)
		if err != nil {
			return fmt.Errorf("failed to copy (%s) contents to a writeable disk:\n%w", artifactsBootDir, err)
		}

		initrdDir := filepath.Join(imageChroot.RootDir(), "boot")
		for kernelVersion, kernelBootFiles := range inputArtifactsStore.files.kernelBootFiles {
			// The `initrd.img` must be on the form `initrd-*` so that `grub2-mkconfig`
			// can find it. If it cannot find it, the generated grub.cfg will be missing
			// all the boot entries.
			if kernelBootFiles.initrdImagePath == "" {
				kernelBootFiles.initrdImagePath = filepath.Join(initrdDir, "initramfs-"+kernelVersion+".img")
			}
			exists, err := file.PathExists(kernelBootFiles.initrdImagePath)
			if err != nil {
				return fmt.Errorf("failed to check if (%s) exists:\n%w", kernelBootFiles.initrdImagePath, err)
			}
			if !exists {
				// The input image might be coming from a full OS initramfs in
				// which case there is a single initramfs for all kernels used.
				// When grub-mkconfig is run to generate grub.cfg, it looks for
				// kernel/initramfs pairs, and if initramfs for a given kernel
				// version is missing, it does not generate a grub.cfg entry
				// for that combination.
				// To avoid this, we are creating dummy initramfs files to be
				// placeholders so that grub.cfg is generated correctly.
				// If the final output is a bootstrap initramfs, the dummy files
				// will be overwritten with the real initramfs files from dracut.
				dummyFile, err := os.Create(kernelBootFiles.initrdImagePath)
				if err != nil {
					return fmt.Errorf("failed to create (%s):\n%w", kernelBootFiles.initrdImagePath, err)
				}
				defer dummyFile.Close()

				_, err = dummyFile.WriteString(kernelBootFiles.initrdImagePath)
				if err != nil {
					return fmt.Errorf("failed to write to (%s):\n%w", kernelBootFiles.initrdImagePath, err)
				}
			}
		}

		targetEfiDir := filepath.Join(imageChroot.RootDir(), "boot/efi/EFI/BOOT")
		err = os.MkdirAll(targetEfiDir, os.ModePerm)
		if err != nil {
			return fmt.Errorf("failed to create destination efi directory (%s):\n%w", targetEfiDir, err)
		}

		targetShimPath := filepath.Join(targetEfiDir, filepath.Base(inputArtifactsStore.files.bootEfiPath))
		err = file.Copy(inputArtifactsStore.files.bootEfiPath, targetShimPath)
		if err != nil {
			return fmt.Errorf("failed to copy (%s) to (%s):\n%w", inputArtifactsStore.files.bootEfiPath, targetShimPath, err)
		}

		targetGrubPath := filepath.Join(targetEfiDir, filepath.Base(inputArtifactsStore.files.grubEfiPath))
		err = file.Copy(inputArtifactsStore.files.grubEfiPath, targetGrubPath)
		if err != nil {
			return fmt.Errorf("failed to copy (%s) to (%s):\n%w", inputArtifactsStore.files.grubEfiPath, targetGrubPath, err)
		}

		// The EFI/BOOT copy above keeps the reconstructed image bootable via the removable-media path. Some distros
		// place the package-owned grub EFI binary under a vendor directory instead
		// (e.g. EFI/azurelinux on Azure Linux 4.0), and that vendor location is where this distro's LiveOS grub
		// detection looks. Restore a copy there too so a subsequent LiveOS extraction from this reconstructed image
		// finds grub where it expects it. On distros that keep grub under EFI/BOOT this resolves to the same file and
		// is skipped.
		bootFilesConfig, err := distroHandler.GetBootArchConfig()
		if err != nil {
			return err
		}
		vendorGrubPath := filepath.Join(imageChroot.RootDir(), bootFilesConfig.osEspGrubBinaryPath)
		if vendorGrubPath != targetGrubPath {
			err = os.MkdirAll(filepath.Dir(vendorGrubPath), os.ModePerm)
			if err != nil {
				return fmt.Errorf("failed to create destination efi directory (%s):\n%w", filepath.Dir(vendorGrubPath), err)
			}
			err = file.Copy(inputArtifactsStore.files.grubEfiPath, vendorGrubPath)
			if err != nil {
				return fmt.Errorf("failed to copy (%s) to (%s):\n%w", inputArtifactsStore.files.grubEfiPath, vendorGrubPath, err)
			}
		}

		return err
	}

	// create the new raw disk image
	writeableChrootDir := "writeable-raw-image"
	_, osImageConnection, err := createNewImage(distroHandler, rawImageFile, diskConfig, fileSystemConfigs, buildDir, writeableChrootDir,
		installOSFunc)
	if err != nil {
		return fmt.Errorf("failed to copy squashfs into new writeable image (%s):\n%w", rawImageFile, err)
	}
	defer osImageConnection.Close()

	err = osImageConnection.CleanClose()
	if err != nil {
		return err
	}

	if squashfsMount != nil {
		err = squashfsMount.CleanClose()
		if err != nil {
			return err
		}
	}

	if squashfsLoopDevice != nil {
		err = squashfsLoopDevice.CleanClose()
		if err != nil {
			return err
		}
	}

	return nil
}
