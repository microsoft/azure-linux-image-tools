// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const nulPaddingFillerArg = "console=ttyAMA0,115200n8"

func TestCustomizeImageVerityUsrUki(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityUsrUkiHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityUsrUkiHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	toolsDir := testutils.GetDownloadedToolsDir(t, testutilsDir, baseImageInfo.Distro, baseImageInfo.Version)

	testTempDir := filepath.Join(tmpDir, fmt.Sprintf("TestCustomizeImageUsrVerityUki_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")
	outImageFilePath := filepath.Join(testTempDir, "image.raw")
	configFile := filepath.Join(testDir, verityUsrUkiConfigFile(t, baseImageInfo))

	previewFeatures := []imagecustomizerapi.PreviewFeature{imagecustomizerapi.PreviewFeatureToolsDir}
	previewFeatures = append(previewFeatures, baseImageInfo.PreviewFeatures...)

	// --tools-dir exercises the toolsChroot path in isPackageInstalled used by UKI 'create' validation. Adds rd.info.
	err = CustomizeImageWithConfigFile(t.Context(), configFile, ImageCustomizerOptions{
		BuildDir:             buildDir,
		InputImageFile:       baseImage,
		OutputImageFile:      outImageFilePath,
		OutputImageFormat:    imagecustomizerapi.ImageFormatType("raw"),
		UseBaseImageRpmRepos: true,
		PreviewFeatures:      previewFeatures,
		SetFilesContext:      *setfilesContext,
		ToolsDir:             toolsDir,
	})
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums, _, ok := verifyUsrVerity(t, buildDir, outImageFilePath,
		[]string{"rd.info", "console=tty0", "console=ttyS0"}, nil, nil)
	if !ok {
		return
	}

	// Customize again without changing /usr verity or the UKI, or resetting the bootloader.
	outImageFilePath2 := filepath.Join(testTempDir, "image2.raw")
	configFile2 := filepath.Join(testDir, "verity-reinit-usr-nop.yaml")

	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile2, outImageFilePath, outImageFilePath2, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	verifyUsrVerity(t, buildDir, outImageFilePath2, []string{"rd.info", "console=tty0", "console=ttyS0"}, nil,
		ukiFilesChecksums)
}

func TestCustomizeImageUkiCreateNoBootloaderReset(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageUkiCreateNoBootloaderResetHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageUkiCreateNoBootloaderResetHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir,
		fmt.Sprintf("TestCustomizeImageUkiCreateNoBootloaderReset_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")

	// Pass 1: Enlarge the ESP (the stock ESP may be too small to hold a UKI) and add systemd.log_level=debug.
	outImageFilePath1 := filepath.Join(testTempDir, "image1.raw")
	config1 := imagecustomizerapi.Config{
		Storage: imagecustomizerapi.Storage{
			BootType: imagecustomizerapi.BootTypeEfi,
			Disks: []imagecustomizerapi.Disk{
				{
					PartitionTableType: imagecustomizerapi.PartitionTableTypeGpt,
					Partitions: []imagecustomizerapi.Partition{
						{
							Id:   "esp",
							Type: imagecustomizerapi.PartitionTypeESP,
							Size: imagecustomizerapi.PartitionSize{
								Type: imagecustomizerapi.PartitionSizeTypeExplicit,
								Size: 250 * diskutils.MiB,
							},
						},
						{
							Id: "root",
							Size: imagecustomizerapi.PartitionSize{
								Type: imagecustomizerapi.PartitionSizeTypeExplicit,
								Size: 6 * diskutils.GiB,
							},
						},
					},
				},
			},
			FileSystems: []imagecustomizerapi.FileSystem{
				{
					DeviceId: "esp",
					Type:     imagecustomizerapi.FileSystemTypeFat32,
					MountPoint: &imagecustomizerapi.MountPoint{
						Path:    "/boot/efi",
						Options: "umask=0077",
					},
				},
				{
					DeviceId: "root",
					Type:     imagecustomizerapi.FileSystemTypeExt4,
					MountPoint: &imagecustomizerapi.MountPoint{
						Path: "/",
					},
				},
			},
		},
		OS: &imagecustomizerapi.OS{
			BootLoader: imagecustomizerapi.BootLoader{
				ResetType: imagecustomizerapi.ResetBootLoaderTypeHard,
			},
			KernelCommandLine: imagecustomizerapi.KernelCommandLine{
				ExtraCommandLine: []string{"systemd.log_level=debug"},
			},
		},
	}
	err = basicCustomizeImage(t.Context(), buildDir, testDir, &config1, baseImage, outImageFilePath1, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	// Pass 2: Convert grub -> UKI add rd.info but do not reset bootloader, keeping systemd.log_level=debug.
	outImageFilePath2 := filepath.Join(testTempDir, "image2.raw")
	configFile2 := filepath.Join(testDir, ukiNoResetConfigFile(t, baseImageInfo))
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile2, outImageFilePath1, outImageFilePath2,
		"raw", baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	verifyUkiCmdline(t, buildDir, outImageFilePath2, []string{"systemd.log_level=debug", "rd.info"}, nil)
}

func TestCustomizeImageVerityUsrUkiRecustomize(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityUsrUkiRecustomizeHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityUsrUkiRecustomizeHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir, fmt.Sprintf("TestCustomizeImageUsrVerityUkiRecustomize_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")

	// Adds systemd.log_level=debug but doesn't convert to UKI.
	outImageFilePath0 := filepath.Join(testTempDir, "image0.raw")
	config0 := imagecustomizerapi.Config{
		OS: &imagecustomizerapi.OS{
			KernelCommandLine: imagecustomizerapi.KernelCommandLine{
				ExtraCommandLine: []string{"systemd.log_level=debug"},
			},
		},
	}
	err = basicCustomizeImage(t.Context(), buildDir, testDir, &config0, baseImage, outImageFilePath0, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	// Converts to UKI and enables verity, removing systemd.log_level=debug (the bootloader is also being hard-reset).
	// Adds rd.info.
	outImageFilePath1 := filepath.Join(testTempDir, "image1.raw")
	configFile1 := filepath.Join(testDir, verityUsrUkiConfigFile(t, baseImageInfo))

	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile1, outImageFilePath0, outImageFilePath1,
		"raw", baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums, _, ok := verifyUsrVerity(t, buildDir, outImageFilePath1,
		[]string{"rd.info", "console=tty0", "console=ttyS0"},
		[]string{"systemd.log_level=debug"}, nil)
	if !ok {
		return
	}

	// Re-customize the UKI image with 'os.uki.mode: create', os.kernelCommandLine.extraCommandLine, and
	// 'os.bootloader.resetType: hard-reset'. Removes rd.info, adds rd.debug.
	outImageFilePath2 := filepath.Join(testTempDir, "image2.raw")
	configFile2 := filepath.Join(testDir, "verity-reinit-usr-uki.yaml")

	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile2, outImageFilePath1, outImageFilePath2,
		"raw", baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	absentCommandLine := []string{"rd.info", "console=tty0", "console=ttyS0"}
	if baseImageInfo.Distro == baseImageDistroAzureLinux && baseImageInfo.Version == baseImageVersionAzl4 {
		// AZL4 includes "console=ttyS0" in its default args.
		absentCommandLine = []string{"rd.info", "console=tty0"}
	}

	newUkiFilesChecksums, newAddonFilesChecksums, ok := verifyUsrVerity(t, buildDir, outImageFilePath2,
		[]string{"rd.debug"}, absentCommandLine, nil)
	if !ok {
		return
	}

	verifyUsrVerityUkiRecustomized(t, buildDir, outImageFilePath2, ukiFilesChecksums, newUkiFilesChecksums,
		newAddonFilesChecksums)
}

func TestCustomizeImageVerityUsrUkiRecustomizeMultiKernelThenKernelSwap(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityUsrUkiRecustomizeMultiKernelThenKernelSwapHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityUsrUkiRecustomizeMultiKernelThenKernelSwapHelper(t *testing.T,
	baseImageInfo testBaseImageInfo,
) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir,
		fmt.Sprintf("TestCustomizeImageVerityUsrUkiRecustomizeMultiKernelThenKernelSwap_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")

	// Pass 0: build the single-kernel usr-verity UKI image that the later passes re-customize.
	// Adds: rd.info console=tty0 console=ttyS0
	outImageFilePath0 := filepath.Join(testTempDir, "image0.raw")
	configFile0 := filepath.Join(testDir, verityUsrUkiConfigFile(t, baseImageInfo))
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile0, baseImage, outImageFilePath0, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums0, _, ok := verifyUsrVerity(t, buildDir, outImageFilePath0,
		[]string{"rd.info", "console=tty0", "console=ttyS0"}, nil, nil)
	if !ok {
		return
	}

	// Pass 1: re-customize, adding new kernels to the UKI image. Adds systemd.log_level=debug.
	outImageFilePath1 := filepath.Join(testTempDir, "image1.raw")
	configFile1 := filepath.Join(testDir, verityReinitUsrUkiNoResetMultiKernelConfigFile(t, baseImageInfo))
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile1, outImageFilePath0, outImageFilePath1,
		"raw", baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums1, addonFilesChecksums1, ok := verifyUsrVerity(t, buildDir, outImageFilePath1,
		[]string{"rd.info", "console=tty0", "console=ttyS0", "systemd.log_level=debug"}, nil, nil)
	if !ok {
		return
	}

	verifyUsrVerityUkiRecustomized(t, buildDir, outImageFilePath1, ukiFilesChecksums0, ukiFilesChecksums1,
		addonFilesChecksums1)

	if baseImageInfo.Version == baseImageVersionAzl4 {
		t.Skip("Azure Linux 4.0 has no alternative kernel package to swap to, only other versions of 'kernel'")
	}

	// Pass 2: re-customize, swapping the kernel to kernel-npi and replacing console args with console=ttyAMA0,115200n8.
	outImageFilePath2 := filepath.Join(testTempDir, "image2.raw")
	configFile2 := filepath.Join(testDir, verityReinitUsrUkiNoResetKernelSwapConfigFile(t, baseImageInfo))
	repoFile := filepath.Join(testDir, "repos", "lsg-6.18.repo")
	err = CustomizeImageWithConfigFile(t.Context(), configFile2, ImageCustomizerOptions{
		BuildDir:             buildDir,
		InputImageFile:       outImageFilePath1,
		OutputImageFile:      outImageFilePath2,
		OutputImageFormat:    "raw",
		RpmsSources:          []string{repoFile},
		UseBaseImageRpmRepos: true,
		PreviewFeatures:      baseImageInfo.PreviewFeatures,
		SetFilesContext:      *setfilesContext,
	})
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums2, addonFilesChecksums2, ok := verifyUsrVerity(t, buildDir, outImageFilePath2,
		[]string{"rd.info", "systemd.log_level=debug", "console=ttyAMA0,115200n8"},
		nil, nil)
	if !ok {
		return
	}

	verifyUsrVerityUkiRecustomizedKernelSwap(t, buildDir, outImageFilePath2, ukiFilesChecksums1, ukiFilesChecksums2,
		addonFilesChecksums2)
}

// verifyUsrVerityUkiRecustomizedKernelSwap checks that kernel swap re-customization replaces the previously
// generated UKIs with one for the swapped-in kernel.
func verifyUsrVerityUkiRecustomizedKernelSwap(t *testing.T, buildDir string, imagePath string,
	oldUkiChecksums, newUkiChecksums, newAddonChecksums map[string]string,
) {
	for oldUkiFile := range oldUkiChecksums {
		_, exists := newUkiChecksums[oldUkiFile]
		assert.False(t, exists, "old UKI file should be removed after kernel swap: %s", oldUkiFile)
	}

	assert.Equal(t, 1, len(newUkiChecksums), "kernel swap should leave exactly one main UKI")
	for newUkiFile := range newUkiChecksums {
		assert.Contains(t, filepath.Base(newUkiFile), "npi", "expected swapped kernel UKI path to contain npi")
	}

	assert.Empty(t, newAddonChecksums, "the main UKI should hold the kernel command line")

	verifyUsrVerityUkiRecustomizedCommon(t, buildDir, imagePath)
}

func TestCustomizeImageVerityUsrUkiPassthrough(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityUsrUkiPassthroughHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityUsrUkiPassthroughHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir, fmt.Sprintf("TestCustomizeImageUsrVerityUkiPassthrough_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")
	outImageFilePath := filepath.Join(testTempDir, "image.raw")
	configFile := filepath.Join(testDir, verityUsrUkiConfigFile(t, baseImageInfo))

	// Adds rd.info.
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile, baseImage, outImageFilePath, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums, _, ok := verifyUsrVerity(t, buildDir, outImageFilePath,
		[]string{"rd.info", "console=tty0", "console=ttyS0"}, nil, nil)
	if !ok {
		return
	}

	outImageFilePath2 := filepath.Join(testTempDir, "image-passthrough.raw")
	configFile2 := filepath.Join(testDir, "verity-uki-passthrough.yaml")

	// Does not reset the bootloader, preserving rd.info.
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile2, outImageFilePath, outImageFilePath2,
		"raw", baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	passthroughUkiChecksums, _, ok := verifyUsrVerity(t, buildDir, outImageFilePath2,
		[]string{"rd.info", "console=tty0", "console=ttyS0"}, nil,
		ukiFilesChecksums)
	if !ok {
		return
	}

	// Verify UKI checksums are unchanged.
	for ukiFile := range ukiFilesChecksums {
		originalChecksum := ukiFilesChecksums[ukiFile]
		passthroughChecksum, exists := passthroughUkiChecksums[ukiFile]
		assert.True(t, exists, "UKI file should exist after passthrough customization: %s", ukiFile)
		assert.Equal(t, originalChecksum, passthroughChecksum,
			"UKI checksum MUST NOT change in passthrough mode: %s", ukiFile)
	}
}

func TestCustomizeImageVerityRootUki(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityRootUkiHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityRootUkiHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir, fmt.Sprintf("TestCustomizeImageRootVerityUki_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	// Adds rd.info.
	buildDir := filepath.Join(testTempDir, "build")
	outImageFilePath := filepath.Join(testTempDir, "image.raw")
	configFile := filepath.Join(testDir, verityRootUkiConfigFile(t, baseImageInfo))

	// Customize image.
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile, baseImage, outImageFilePath, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	_, ok := verifyRootVerityUki(t, buildDir, outImageFilePath, []string{"rd.info"}, nil, nil)
	if !ok {
		return
	}

	// Customize again without changing /root verity or the UKI. Resets the kernel command-line back to the stock image,
	// dropping rd.info and adding rd.debug.
	outImageFilePath2 := filepath.Join(testTempDir, "image2.raw")
	configFile2 := filepath.Join(testDir, "verity-reinit-root-hard-reset.yaml")

	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile2, outImageFilePath, outImageFilePath2, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	verifyRootVerityUki(t, buildDir, outImageFilePath2, []string{"rd.debug"}, []string{"rd.info"}, nil)
}

func TestCustomizeImageVerityUsrUkiRecustomizeCmdline(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityUsrUkiRecustomizeCmdlineHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityUsrUkiRecustomizeCmdlineHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir, fmt.Sprintf("TestCustomizeImageVerityUsrUkiRecustomizeCmdline_%s", baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")

	// Pass 1: turn the grub-based base image into a UKI image. IC removes grub.cfg and writes
	// UKIs to the ESP, matching the ACL template image layout (UKIs present, no grub.cfg). Adds rd.info.
	outImageFilePath1 := filepath.Join(testTempDir, "uki-base.raw")
	configFile1 := filepath.Join(testDir, verityUsrUkiConfigFile(t, baseImageInfo))
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile1, baseImage, outImageFilePath1, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums1, _, ok := verifyUsrVerity(t, buildDir, outImageFilePath1,
		[]string{"rd.info", "console=tty0", "console=ttyS0"}, nil, nil)
	if !ok {
		return
	}

	// Pass 2: re-customize that UKI image with 'os.uki.mode: create' and os.kernelCommandLine.extraCommandLine but
	// doesn't hard-reset the bootloader. Preserves rd.info and replaces console args with console=ttyAMA0,115200n8.
	outImageFilePath2 := filepath.Join(testTempDir, "image.raw")
	configFile2 := filepath.Join(testDir, "verity-reinit-usr-uki-noreset.yaml")
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile2, outImageFilePath1, outImageFilePath2, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	ukiFilesChecksums2, addonFilesChecksums2, ok := verifyUsrVerity(t, buildDir, outImageFilePath2,
		[]string{"rd.info", "rd.debug", "console=ttyAMA0,115200n8"}, nil, nil)
	if !ok {
		return
	}

	verifyUsrVerityUkiRecustomized(t, buildDir, outImageFilePath2, ukiFilesChecksums1, ukiFilesChecksums2,
		addonFilesChecksums2)
}

// verifyUsrVerityUkiRecustomized checks that re-customizing a usr-verity UKI image in create mode rebuilt each main
// UKI with the new kernel command line, without addons, and that /boot contains only the ESP.
func verifyUsrVerityUkiRecustomized(t *testing.T, buildDir string, imagePath string,
	oldUkiChecksums, newUkiChecksums, newAddonChecksums map[string]string,
) {
	for ukiFile, oldChecksum := range oldUkiChecksums {
		newChecksum, exists := newUkiChecksums[ukiFile]
		assert.True(t, exists, "UKI file should exist after re-customization: %s", ukiFile)
		assert.NotEqual(t, oldChecksum, newChecksum,
			"Main UKI checksum should change with the kernel command line: %s", ukiFile)
	}

	assert.Empty(t, newAddonChecksums, "the main UKI should hold the kernel command line")

	verifyUsrVerityUkiRecustomizedCommon(t, buildDir, imagePath)
}

func verifyUsrVerityUkiRecustomizedCommon(t *testing.T, buildDir string, imagePath string) {
	// Mount parent-first (/, then /boot, then the ESP) so the ESP is actually exposed for reads.
	mountPoints := []testutils.MountPoint{
		{PartitionNum: 5, Path: "/", FileSystemType: "ext4"},
		{PartitionNum: 2, Path: "/boot", FileSystemType: "ext4"},
		{PartitionNum: 1, Path: "/boot/efi", FileSystemType: "vfat"},
	}
	imageConnection, err := testutils.ConnectToImage(buildDir, imagePath, false /*includeDefaultMounts*/, mountPoints)
	if !assert.NoError(t, err) {
		return
	}
	defer imageConnection.Close()

	// /boot should only contain "efi" and optionally "lost+found".
	bootPath := filepath.Join(imageConnection.Chroot().RootDir(), "/boot")
	bootEntries, err := os.ReadDir(bootPath)
	assert.NoError(t, err)
	assert.LessOrEqual(t, len(bootEntries), 2, "/boot should contain at most 2 entries: 'efi' and 'lost+found'")
	hasEfi := false
	for _, entry := range bootEntries {
		assert.True(t, entry.Name() == "efi" || entry.Name() == "lost+found",
			"unexpected entry in /boot: %s (expected only 'efi' and 'lost+found')", entry.Name())
		assert.True(t, entry.IsDir(), "%s should be a directory", entry.Name())
		if entry.Name() == "efi" {
			hasEfi = true
		}
	}
	assert.True(t, hasEfi, "/boot must contain the 'efi' directory")
}

// verifyUkiCmdlineArgs asserts that every UKI on the ESP has each of extraCommandLine present in its kernel
// command-line and none of absentCommandLine present.
func verifyUkiCmdlineArgs(t *testing.T, espPath string, buildDir string, extraCommandLine []string,
	absentCommandLine []string,
) {
	if len(extraCommandLine) == 0 && len(absentCommandLine) == 0 {
		return
	}

	kernelToArgs, err := extractKernelCmdlineFromUkiEfis(espPath, buildDir)
	if !assert.NoError(t, err) {
		return
	}

	assertKernelCmdlineArgs(t, kernelToArgs, extraCommandLine, absentCommandLine)
}

// verifyUkiCmdline connects to a (non-verity) UKI image and asserts that every UKI on the ESP has each of
// extraCommandLine present in its kernel command line and none of absentCommandLine present.
func verifyUkiCmdline(t *testing.T, buildDir string, imageFilePath string, extraCommandLine []string,
	absentCommandLine []string,
) {
	imageConnection, err := testutils.ConnectToImage(buildDir, imageFilePath, false, /*includeDefaultMounts*/
		[]testutils.MountPoint{
			{
				PartitionNum:   1,
				Path:           "/boot/efi",
				FileSystemType: "vfat",
			},
		})
	if !assert.NoError(t, err) {
		return
	}
	defer imageConnection.Close()

	espPath := filepath.Join(imageConnection.Chroot().RootDir(), "/boot/efi")
	verifyUkiCmdlineArgs(t, espPath, buildDir, extraCommandLine, absentCommandLine)
}

func verifyUsrVerity(t *testing.T, buildDir string, imagePath string, extraCommandLine []string, absentCommandLine []string,
	expectedUkiFilesChecksums map[string]string,
) (map[string]string, map[string]string, bool) {
	// Connect to customized image.
	mountPoints := []testutils.MountPoint{
		{
			PartitionNum:   5,
			Path:           "/",
			FileSystemType: "ext4",
		},
		{
			PartitionNum:   2,
			Path:           "/boot",
			FileSystemType: "ext4",
		},
		{
			PartitionNum:   1,
			Path:           "/boot/efi",
			FileSystemType: "vfat",
		},
		{
			PartitionNum:   3,
			Path:           "/usr",
			FileSystemType: "ext4",
			Flags:          unix.MS_RDONLY,
			Verity: &testutils.VerityMount{
				HashPartitionNum: 4,
			},
		},
		{
			PartitionNum:   6,
			Path:           "/var",
			FileSystemType: "ext4",
		},
	}

	imageConnection, err := testutils.ConnectToImage(buildDir, imagePath, false /*includeDefaultMounts*/, mountPoints)
	if !assert.NoError(t, err) {
		return nil, nil, false
	}
	defer imageConnection.Close()

	partitions, err := getDiskPartitionsMap(imageConnection.Loopback().DevicePath())
	assert.NoError(t, err, "get disk partitions")

	// Verify that verity is configured correctly.
	espPath := filepath.Join(imageConnection.Chroot().RootDir(), "/boot/efi")
	usrDevice := testutils.PartitionDevPath(imageConnection, 3)
	usrHashDevice := testutils.PartitionDevPath(imageConnection, 4)
	verifyVerityUki(t, espPath, usrDevice, partitions[3].SizeInBytes, usrHashDevice, "PARTUUID="+partitions[3].PartUuid,
		"PARTUUID="+partitions[4].PartUuid, "usr", buildDir, "panic-on-corruption", false /*inlineVerity*/)

	verifyUkiCmdlineArgs(t, espPath, buildDir, extraCommandLine, absentCommandLine)

	// Verify fstab entries
	expectedFstabEntries := []diskutils.FstabEntry{
		{
			Source:     "PARTUUID=" + partitions[5].PartUuid,
			Target:     "/",
			FsType:     "ext4",
			Options:    "noexec",
			VfsOptions: 0x8,
			FsOptions:  "",
			Freq:       0,
			PassNo:     1,
		},
		{
			Source:     "PARTUUID=" + partitions[2].PartUuid,
			Target:     "/boot",
			FsType:     "ext4",
			Options:    "defaults",
			VfsOptions: 0x0,
			FsOptions:  "",
			Freq:       0,
			PassNo:     2,
		},
		{
			Source:     "PARTUUID=" + partitions[1].PartUuid,
			Target:     "/boot/efi",
			FsType:     "vfat",
			Options:    "umask=0077",
			VfsOptions: 0x0,
			FsOptions:  "umask=0077",
			Freq:       0,
			PassNo:     2,
		},
		{
			Source:     "/dev/mapper/usr",
			Target:     "/usr",
			FsType:     "ext4",
			Options:    "ro",
			VfsOptions: 0x1,
			FsOptions:  "",
			Freq:       0,
			PassNo:     0,
		},
		{
			Source:     "PARTUUID=" + partitions[6].PartUuid,
			Target:     "/var",
			FsType:     "ext4",
			Options:    "defaults",
			VfsOptions: 0x0,
			FsOptions:  "",
			Freq:       0,
			PassNo:     2,
		},
	}
	filteredFstabEntries := getFilteredFstabEntries(t, imageConnection)
	assert.Equal(t, expectedFstabEntries, filteredFstabEntries)

	// Get UKI files and calculate checksums
	ukiFiles, err := getUkiFiles(espPath)
	if !assert.NoError(t, err) {
		return nil, nil, false
	}

	ukiFilesChecksums := calculateUkiFileChecksums(t, ukiFiles)
	if ukiFilesChecksums == nil {
		return nil, nil, false
	}

	if expectedUkiFilesChecksums != nil {
		// Verify that the UKI files haven't changed.
		// Note: This indirectly also checks that the verity partitions haven't changed since the UKIs contain the
		// verity root hash in the kernel command-line args.
		assert.Equal(t, expectedUkiFilesChecksums, ukiFilesChecksums)
	}

	// Get addon files and calculate checksums
	addonFiles, err := getUkiAddonFiles(espPath)
	if !assert.NoError(t, err) {
		return nil, nil, false
	}

	addonFilesChecksums := calculateUkiFileChecksums(t, addonFiles)
	if addonFilesChecksums == nil {
		return nil, nil, false
	}

	err = imageConnection.CleanClose()
	if !assert.NoError(t, err) {
		return nil, nil, false
	}

	return ukiFilesChecksums, addonFilesChecksums, true
}

func verifyRootVerityUki(t *testing.T, buildDir string, imagePath string, extraCommandLine []string, absentCommandLine []string,
	expectedUkiFilesChecksums map[string]string,
) (map[string]string, bool) {
	// Connect to customized image.
	mountPoints := []testutils.MountPoint{
		{
			PartitionNum:   3,
			Path:           "/",
			FileSystemType: "ext4",
			Flags:          unix.MS_RDONLY,
			Verity: &testutils.VerityMount{
				HashPartitionNum: 4,
			},
		},
		{
			PartitionNum:   2,
			Path:           "/boot",
			FileSystemType: "ext4",
		},
		{
			PartitionNum:   1,
			Path:           "/boot/efi",
			FileSystemType: "vfat",
		},
		{
			PartitionNum:   5,
			Path:           "/var",
			FileSystemType: "ext4",
		},
	}

	imageConnection, err := testutils.ConnectToImage(buildDir, imagePath, false /*includeDefaultMounts*/, mountPoints)
	if !assert.NoError(t, err) {
		return nil, false
	}
	defer imageConnection.Close()

	partitions, err := getDiskPartitionsMap(imageConnection.Loopback().DevicePath())
	assert.NoError(t, err, "get disk partitions")

	// Verify that verity is configured correctly.
	espPath := filepath.Join(imageConnection.Chroot().RootDir(), "/boot/efi")
	rootDevice := testutils.PartitionDevPath(imageConnection, 3)
	rootHashDevice := testutils.PartitionDevPath(imageConnection, 4)
	verifyVerityUki(t, espPath, rootDevice, partitions[3].SizeInBytes, rootHashDevice,
		"PARTUUID="+partitions[3].PartUuid, "PARTUUID="+partitions[4].PartUuid, "root", buildDir, "panic-on-corruption",
		false /*inlineVerity*/)

	verifyUkiCmdlineArgs(t, espPath, buildDir, extraCommandLine, absentCommandLine)

	expectedFstabEntries := []diskutils.FstabEntry{
		{
			Source:     "/dev/mapper/root",
			Target:     "/",
			FsType:     "ext4",
			Options:    "ro",
			VfsOptions: 0x1,
			FsOptions:  "",
			Freq:       0,
			PassNo:     0,
		},
		{
			Source:     "PARTUUID=" + partitions[2].PartUuid,
			Target:     "/boot",
			FsType:     "ext4",
			Options:    "defaults",
			VfsOptions: 0x0,
			FsOptions:  "",
			Freq:       0,
			PassNo:     2,
		},
		{
			Source:     "PARTUUID=" + partitions[1].PartUuid,
			Target:     "/boot/efi",
			FsType:     "vfat",
			Options:    "umask=0077",
			VfsOptions: 0x0,
			FsOptions:  "umask=0077",
			Freq:       0,
			PassNo:     2,
		},
		{
			Source:     "PARTUUID=" + partitions[5].PartUuid,
			Target:     "/var",
			FsType:     "ext4",
			Options:    "defaults",
			VfsOptions: 0x0,
			FsOptions:  "",
			Freq:       0,
			PassNo:     2,
		},
	}
	filteredFstabEntries := getFilteredFstabEntries(t, imageConnection)
	assert.Equal(t, expectedFstabEntries, filteredFstabEntries)

	ukiFiles, err := getUkiFiles(espPath)
	if !assert.NoError(t, err) {
		return nil, false
	}

	ukiFilesChecksums := calculateUkiFileChecksums(t, ukiFiles)
	if ukiFilesChecksums == nil {
		return nil, false
	}

	if expectedUkiFilesChecksums != nil {
		// Verify that the UKI files haven't changed.
		// Note: This indirectly also checks that the verity partitions haven't changed since the UKIs contain the
		// verity root hash in the kernel command-line args.
		assert.Equal(t, expectedUkiFilesChecksums, ukiFilesChecksums)
	}

	err = imageConnection.CleanClose()
	if !assert.NoError(t, err) {
		return nil, false
	}

	return ukiFilesChecksums, true
}

// verityUsrUkiConfigFile returns the verity-usr-uki test config file appropriate for the
// given base image version (azl3 vs azl4) and host architecture.
func verityUsrUkiConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl3:
		return "verity-usr-uki-azl3.yaml"
	case baseImageVersionAzl4:
		return "verity-usr-uki-azl4.yaml"
	default:
		t.Fatalf("unsupported base image version for verity-usr-uki test: %s", baseImageInfo.Version)
		return ""
	}
}

// verityReinitUsrUkiNoResetMultiKernelConfigFile returns the noreset recustomization config that installs
// additional kernels into an existing UKI image.
func verityReinitUsrUkiNoResetMultiKernelConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl3:
		return "verity-reinit-usr-uki-noreset-multikernel-azl3.yaml"
	case baseImageVersionAzl4:
		return "verity-reinit-usr-uki-noreset-multikernel-azl4.yaml"
	default:
		t.Fatalf("unsupported base image version for verity-reinit-usr-uki-noreset multikernel test: %s",
			baseImageInfo.Version)
		return ""
	}
}

// verityReinitUsrUkiNoResetKernelSwapConfigFile returns the noreset recustomization config that swaps the kernel
// to kernel-npi.
func verityReinitUsrUkiNoResetKernelSwapConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl3:
		return "verity-reinit-usr-uki-noreset-kernel-swap-azl3.yaml"
	default:
		t.Fatalf("unsupported base image version for verity-reinit-usr-uki-noreset kernel-swap test: %s",
			baseImageInfo.Version)
		return ""
	}
}

// ukiNoResetConfigFile returns the pass-2 grub->UKI-without-reset test config file appropriate for the given base
// image version (azl3 vs azl4) and host architecture.
func ukiNoResetConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl3:
		return "uki-noreset-azl3.yaml"
	case baseImageVersionAzl4:
		return "uki-noreset-azl4.yaml"
	default:
		t.Fatalf("unsupported base image version for uki-noreset test: %s", baseImageInfo.Version)
		return ""
	}
}

// verityRootUkiConfigFile returns the verity-root-uki test config file appropriate for the
// given base image version (azl3 vs azl4) and host architecture.
func verityRootUkiConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl3:
		return "verity-root-uki-azl3.yaml"
	case baseImageVersionAzl4:
		return "verity-root-uki-azl4.yaml"
	default:
		t.Fatalf("unsupported base image version for verity-root-uki test: %s", baseImageInfo.Version)
		return ""
	}
}

// verityUsrInlineUkiConfigFile returns the verity-usr-inline-uki test config file appropriate for the
// given base image version (azl3 vs azl4) and host architecture.
func verityUsrInlineUkiConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl3:
		return "verity-usr-inline-uki-azl3.yaml"
	case baseImageVersionAzl4:
		return "verity-usr-inline-uki-azl4.yaml"
	default:
		t.Fatalf("unsupported base image version for verity-usr-inline-uki test: %s", baseImageInfo.Version)
		return ""
	}
}

// calculateUkiFileChecksums generates SHA256 checksums for a list of UKI files.
// Returns nil if any error occurs during checksum calculation.
func calculateUkiFileChecksums(t *testing.T, ukiFiles []string) map[string]string {
	ukiFilesChecksums := make(map[string]string)
	for _, ukiFile := range ukiFiles {
		checksum, err := file.GenerateSHA256(ukiFile)
		if !assert.NoError(t, err) {
			return nil
		}
		ukiFilesChecksums[ukiFile] = checksum
	}

	return ukiFilesChecksums
}

// getUkiAddonFiles returns a list of UKI addon files (.addon.efi) in the ESP partition.
func getUkiAddonFiles(espPath string) ([]string, error) {
	espLinuxPath := filepath.Join(espPath, "EFI/Linux")
	addonDirs, err := filepath.Glob(filepath.Join(espLinuxPath, "vmlinuz-*.efi.extra.d"))
	if err != nil {
		return nil, fmt.Errorf("failed to search for UKI addon directories in ESP partition:\n%w", err)
	}

	var addonFiles []string
	for _, addonDir := range addonDirs {
		addons, err := filepath.Glob(filepath.Join(addonDir, "*.addon.efi"))
		if err != nil {
			return nil, fmt.Errorf("failed to search for addon files in %s:\n%w", addonDir, err)
		}
		addonFiles = append(addonFiles, addons...)
	}

	return addonFiles, nil
}

func TestGetKernelNameFromUki(t *testing.T) {
	tests := []struct {
		name        string
		ukiPath     string
		expected    string
		expectError bool
	}{
		{
			name:     "standard vmlinuz naming",
			ukiPath:  "/boot/efi/EFI/Linux/vmlinuz-6.6.51.1-5.azl3.efi",
			expected: "vmlinuz-6.6.51.1-5.azl3",
		},
		{
			name:     "non-standard naming (ACL)",
			ukiPath:  "/boot/EFI/Linux/acl.efi",
			expected: "acl",
		},
		{
			name:     "non-standard naming with path",
			ukiPath:  "/some/path/custom-kernel.efi",
			expected: "custom-kernel",
		},
		{
			name:        "no .efi extension",
			ukiPath:     "/boot/EFI/Linux/vmlinuz-6.6.51",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := getKernelNameFromUki(tt.ukiPath)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

// TestCustomizeImageVerityUsrUkiRecustomizeNulPaddedCmdline is the end-to-end regression test for a failure where
// re-customizing a UKI usr-verity image aborted because its `.cmdline` PE section carried trailing NUL padding.
//
// The base-image validation reads the UKI `.cmdline`, discovers the usr-verity partition, and parses
// `systemd.verity_usr_options` (including the numeric `hash-offset` at the end), then re-provisions verity and rebuilds
// the UKI.
//
// A `.cmdline` section holds a NUL-terminated string. When a tool rewrites it with shorter content
// (for example `objcopy --update-section`), the section keeps its original size and the freed bytes are zero-filled,
// leaving trailing NUL padding after the last argument. If that padding is not stripped, the trailing `hash-offset
// value fails to parse and customization aborts with "cannot validate target OS of the base image".
//
// This test builds an inline-usr-verity UKI image (inline verity, where data and hash is on the same partition, makes
// IC append `...,hash-offset=<N>` to the command line), rewrites the main UKI's `.cmdline` with shorter NUL-terminated
// content to recreate the padding, then re-customizes and asserts success.
func TestCustomizeImageVerityUsrUkiRecustomizeNulPaddedCmdline(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testCustomizeImageVerityUsrUkiRecustomizeNulPaddedCmdlineHelper(t, baseImageInfo)
		})
	}
}

func testCustomizeImageVerityUsrUkiRecustomizeNulPaddedCmdlineHelper(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	for _, command := range []string{"ukify", "objcopy"} {
		exists, err := file.CommandExists(command)
		assert.NoError(t, err)
		if !exists {
			t.Skipf("The '%s' command is not available", command)
		}
	}

	testTempDir := filepath.Join(tmpDir, fmt.Sprintf("TestCustomizeImageVerityUsrUkiRecustomizeNulPaddedCmdline_%s",
		baseImageInfo.Name))
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")

	// Build an inline-usr-verity UKI image whose command line ends with
	// `systemd.verity_usr_options=...,hash-offset=<N>`. Adds rd.info and <nulPaddingFillerArg>.
	ukiImageFilePath := filepath.Join(testTempDir, "uki-verity.raw")
	configFile := filepath.Join(testDir, verityUsrInlineUkiConfigFile(t, baseImageInfo))
	err := basicCustomizeImageWithConfigFile(t.Context(), buildDir, configFile, baseImage, ukiImageFilePath, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	// Rewrite the main UKI's `.cmdline` with shorter, NUL-terminated content so the re-read command line carries
	// trailing NUL padding after its last argument. Removes <nulPaddingFillerArg>.
	if !injectUkiCmdlineNulPadding(t, buildDir, ukiImageFilePath) {
		return
	}

	// Re-customize. Resets the bootloader, so removes rd.info and adds rd.debug.
	outImageFilePath := filepath.Join(testTempDir, "recustomized.raw")
	reinitConfigFile := filepath.Join(testDir, "verity-reinit-usr-uki.yaml")
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDir, reinitConfigFile, ukiImageFilePath, outImageFilePath,
		"raw", baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	// Validate the re-customized image. Reading the UKI command line back is the code path the fix touches, so this
	// also confirms the usr-verity configuration is well-formed, including a parseable inline hash-offset.
	verifyUsrInlineVerityUki(t, buildDir, outImageFilePath, []string{"rd.debug"}, []string{"rd.info", nulPaddingFillerArg})
}

// injectUkiCmdlineNulPadding rewrites every main UKI `.cmdline` section on the image's ESP with shorter, NUL-terminated
// content using `objcopy --update-section`, so the re-read command line carries trailing NUL padding after its last
// argument.
//
// `objcopy --update-section` keeps the section's original size and zero-pads the freed bytes, which is how trailing
// NULs end up in a `.cmdline` section in practice. The content is shortened by dropping the throwaway
// nulPaddingFillerArg argument added by the build config, keeping the verity `hash-offset` value last so the padding
// lands on it.
//
// Returns false (after failing the test) if no UKI carrying the command line was found to patch.
func injectUkiCmdlineNulPadding(t *testing.T, buildDir string, imageFilePath string) bool {
	imageConnection, err := testutils.ConnectToImage(buildDir, imageFilePath, false, /*includeDefaultMounts*/
		[]testutils.MountPoint{
			{
				PartitionNum:   1,
				Path:           "/boot/efi",
				FileSystemType: "vfat",
			},
		})
	if !assert.NoError(t, err) {
		return false
	}
	defer imageConnection.Close()

	espDir := filepath.Join(imageConnection.Chroot().RootDir(), "/boot/efi")
	ukiFiles, err := getUkiFiles(espDir)
	if !assert.NoError(t, err) {
		return false
	}
	if !assert.NotEmpty(t, ukiFiles, "expected at least one UKI on the ESP") {
		return false
	}

	dumpPath := filepath.Join(buildDir, "uki-cmdline-orig.bin")
	shortPath := filepath.Join(buildDir, "uki-cmdline-short.bin")

	patched := false
	for _, ukiFile := range ukiFiles {
		_, _, err := shell.Execute("objcopy", "--dump-section", ".cmdline="+dumpPath, ukiFile)
		if !assert.NoError(t, err) {
			return false
		}

		content, err := os.ReadFile(dumpPath)
		if !assert.NoError(t, err) {
			return false
		}

		// IC writes a clean command line (no NULs). Drop the throwaway nulPaddingFillerArg to make the content shorter
		// than the section, then re-terminate with a single NUL. objcopy keeps the original section size and zero-pads
		// the freed bytes, leaving trailing NULs after the last argument.
		cmdline := string(content)
		shortened := strings.Replace(cmdline, " "+nulPaddingFillerArg, "", 1)
		if shortened == cmdline {
			// Not the UKI carrying the padded command line; leave it untouched.
			continue
		}

		err = os.WriteFile(shortPath, append([]byte(shortened), 0), 0o644)
		if !assert.NoError(t, err) {
			return false
		}

		_, _, err = shell.Execute("objcopy", "--update-section", ".cmdline="+shortPath, ukiFile)
		if !assert.NoError(t, err) {
			return false
		}
		patched = true
	}

	return assert.True(t, patched, "no UKI carrying the throwaway "+nulPaddingFillerArg+" argument was found to patch")
}

// verifyUsrInlineVerityUki validates that an inline-usr-verity UKI image is well-formed. It reads the usr-verity
// kernel command line back from the UKIs on the ESP (the code path the NUL-trim fix touches), checks the
// systemd.verity_usr_* arguments including a parseable inline hash-offset, and runs `veritysetup verify` against the
// usr partition.
func verifyUsrInlineVerityUki(t *testing.T, buildDir string, imageFilePath string, extraCommandLine []string, absentCommandLine []string) {
	imageConnection, err := testutils.ConnectToImage(buildDir, imageFilePath, false, /*includeDefaultMounts*/
		[]testutils.MountPoint{
			{
				PartitionNum:   1,
				Path:           "/boot/efi",
				FileSystemType: "vfat",
			},
		})
	if !assert.NoError(t, err) {
		return
	}
	defer imageConnection.Close()

	partitions, err := getDiskPartitionsMap(imageConnection.Loopback().DevicePath())
	if !assert.NoError(t, err, "get disk partitions") {
		return
	}

	// Inline verity keeps the usr data and hash tree on the same partition, so the data and hash device and id are
	// both the usr partition.
	espPath := filepath.Join(imageConnection.Chroot().RootDir(), "/boot/efi")
	usrDevice := testutils.PartitionDevPath(imageConnection, 3)
	usrPartUuid := "PARTUUID=" + partitions[3].PartUuid
	verifyVerityUki(t, espPath, usrDevice, partitions[3].SizeInBytes, usrDevice, usrPartUuid, usrPartUuid, "usr",
		buildDir, "panic-on-corruption", true /*inlineVerity*/)

	verifyUkiCmdlineArgs(t, espPath, buildDir, extraCommandLine, absentCommandLine)

	err = imageConnection.CleanClose()
	assert.NoError(t, err)
}

func TestGetFallbackKernelArgs(t *testing.T) {
	tests := []struct {
		name             string
		existingUkis     map[string]string
		grub             map[string]string
		expectedCmdline  string
		expectedErrorMsg string
	}{
		{
			name:            "shared cmdline from existing UKIs",
			existingUkis:    map[string]string{"vmlinuz-1": "rd.info", "vmlinuz-2": "rd.info"},
			grub:            map[string]string{},
			expectedCmdline: "rd.info",
		},
		{
			name:            "shared cmdline from grub",
			existingUkis:    map[string]string{},
			grub:            map[string]string{"vmlinuz-1": "rd.debug", "vmlinuz-2": "rd.debug"},
			expectedCmdline: "rd.debug",
		},
		{
			name:            "ignores kernels with an empty cmdline",
			existingUkis:    map[string]string{"vmlinuz-1": "", "vmlinuz-2": "rd.info"},
			grub:            map[string]string{},
			expectedCmdline: "rd.info",
		},
		{
			name:             "no cmdline available",
			existingUkis:     map[string]string{},
			grub:             map[string]string{},
			expectedErrorMsg: "no fallback command line available",
		},
		{
			name:             "divergent cmdlines",
			existingUkis:     map[string]string{"vmlinuz-1": "rd.info", "vmlinuz-2": "rd.debug"},
			grub:             map[string]string{},
			expectedErrorMsg: "divergent command lines",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmdline, err := getFallbackKernelArgs(test.existingUkis, test.grub)
			if test.expectedErrorMsg != "" {
				assert.ErrorContains(t, err, test.expectedErrorMsg)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.expectedCmdline, cmdline)
		})
	}
}

func TestMergeUkiCmdlineParts(t *testing.T) {
	tests := []struct {
		name          string
		mainCmdline   string
		addonCmdlines map[string]string
		expected      string
	}{
		{
			name:        "main UKI first, then addons in file-name order",
			mainCmdline: "root=/dev/sda",
			addonCmdlines: map[string]string{
				"oem.addon.efi":       "flatcar.oem.id=azure",
				"firstboot.addon.efi": "flatcar.first_boot=detected",
			},
			expected: "root=/dev/sda flatcar.first_boot=detected flatcar.oem.id=azure",
		},
		{
			name:          "empty main UKI and empty addons skipped",
			addonCmdlines: map[string]string{"a.addon.efi": "", "b.addon.efi": "console=tty0"},
			expected:      "console=tty0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmdline, err := mergeUkiCmdlineParts(tt.mainCmdline, tt.addonCmdlines)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, cmdline)
		})
	}
}

// TestUkiKernelInfoWritersKeepBaseLayout verifies that create mode applies the kernel command-line changes to the saved
// command line, keeping the base UKI layout saved with it, and that passthrough mode rejects them.
func TestUkiKernelInfoWritersKeepBaseLayout(t *testing.T) {
	buildDir := t.TempDir()
	ukiKernelInfoPath := filepath.Join(buildDir, UkiBuildDir, UkiKernelInfoJson)
	err := os.MkdirAll(filepath.Dir(ukiKernelInfoPath), os.ModePerm)
	assert.NoError(t, err)

	baseLayout := UkiLayout{
		MainCmdline: "root=/dev/sda usrhash=old",
		Addons:      map[string]string{"oem.addon.efi": "flatcar.oem.id=azure"},
		ExtraFiles:  map[string]string{"policy.cred": "abc"},
	}
	err = writeUkiKernelInfoFile(ukiKernelInfoPath, map[string]UkiKernelInfo{
		"vmlinuz-1": {Cmdline: "root=/dev/sda usrhash=old flatcar.oem.id=azure", Initramfs: "initramfs-1.img",
			BaseLayout: &baseLayout, Layout: baseLayout},
	})
	assert.NoError(t, err)

	b := &BootCustomizer{bootConfigType: bootConfigTypeUki, ukiMode: imagecustomizerapi.UkiModeCreate,
		ukiKernelInfoPath: ukiKernelInfoPath}
	err = b.AddKernelCommandLine([]string{"rd.info"})
	assert.NoError(t, err)

	err = b.UpdateSELinuxCommandLine(imagecustomizerapi.SELinuxModeEnforcing)
	assert.NoError(t, err)

	err = ukiUpdateVerityKernelCmdlineArgs(buildDir, []string{"usrhash=new"})
	assert.NoError(t, err)

	expectedLayout := UkiLayout{
		MainCmdline: "root=/dev/sda usrhash=new rd.info security=selinux selinux=1",
		Addons:      map[string]string{"oem.addon.efi": "flatcar.oem.id=azure"},
		ExtraFiles:  map[string]string{"policy.cred": "abc"},
	}

	kernelInfo, err := readUkiKernelInfoFile(ukiKernelInfoPath)
	assert.NoError(t, err)
	assert.Equal(t, map[string]UkiKernelInfo{
		"vmlinuz-1": {
			Cmdline:   "root=/dev/sda usrhash=new rd.info security=selinux selinux=1 flatcar.oem.id=azure",
			Initramfs: "initramfs-1.img", BaseLayout: &baseLayout, Layout: expectedLayout},
	}, kernelInfo)

	b.ukiMode = imagecustomizerapi.UkiModePassthrough
	assert.ErrorIs(t, b.AddKernelCommandLine([]string{"rd.info"}), ErrBootUkiPassthroughCmdlineModified)
	assert.ErrorIs(t, b.UpdateSELinuxCommandLine(imagecustomizerapi.SELinuxModeEnforcing),
		ErrBootUkiPassthroughCmdlineModified)
}

// checkSkipForUkiStubs skips the test unless ukify, objcopy and the host's systemd-boot stubs are available. It returns
// the UKI stub and addon stub paths.
func checkSkipForUkiStubs(t *testing.T) (string, string) {
	for _, command := range []string{"ukify"} {
		exists, err := file.CommandExists(command)
		require.NoError(t, err)
		if !exists {
			t.Skipf("The '%s' command is not available", command)
		}
	}

	stubPath := filepath.Join(ukiEfiStubDir, ukiEfiStubx64Binary)
	addonStubPath := filepath.Join(ukiEfiStubDir, ukiAddonStubx64Binary)
	if runtime.GOARCH == "arm64" {
		stubPath = filepath.Join(ukiEfiStubDir, ukiEfiStubAA64Binary)
		addonStubPath = filepath.Join(ukiEfiStubDir, ukiAddonStubAA64Binary)
	}

	for _, path := range []string{stubPath, addonStubPath} {
		exists, err := file.PathExists(path)
		require.NoError(t, err)
		if !exists {
			t.Skipf("The systemd-boot stub (%s) is not available", path)
		}
	}

	return stubPath, addonStubPath
}

func TestCustomizeImageAcltUkiVerityPassthroughCosi(t *testing.T) {
	baseImageInfo := testBaseImageAclt3
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	for _, command := range []string{"ukify", "objcopy"} {
		exists, err := file.CommandExists(command)
		require.NoError(t, err)
		if !exists {
			t.Skipf("The '%s' command is not available", command)
		}
	}

	toolsDir := testutils.GetDownloadedToolsDir(t, testutilsDir, baseImageDistroAzureLinux, baseImageVersionAzl3)

	testTempDir := filepath.Join(tmpDir, "TestCustomizeImageAcltUkiVerityPassthrough")
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")
	outImageFilePath := filepath.Join(testTempDir, "image.cosi")
	configFile := filepath.Join(testDir, "verity-uki-passthrough-aclt.yaml")
	previewFeatures := append([]imagecustomizerapi.PreviewFeature{imagecustomizerapi.PreviewFeatureToolsDir},
		baseImageInfo.PreviewFeatures...)

	err := CustomizeImageWithConfigFile(t.Context(), configFile, ImageCustomizerOptions{
		BuildDir:             buildDir,
		InputImageFile:       baseImage,
		OutputImageFile:      outImageFilePath,
		OutputImageFormat:    "cosi",
		UseBaseImageRpmRepos: true,
		PreviewFeatures:      previewFeatures,
		SetFilesContext:      *setfilesContext,
		ToolsDir:             toolsDir,
	})
	require.NoError(t, err)

	const (
		espPartitionNum   = 1
		usrAPartitionNum  = 2
		hashAPartitionNum = 3
		usrBPartitionNum  = 4
		hashBPartitionNum = 5
		oemPartitionNum   = 6
		rootPartitionNum  = 7
	)

	expectedCosiMetadata := cosiapi.MetadataJson{
		Disk: cosiapi.Disk{
			Size: 31248 * diskutils.MiB,
			GptRegions: newTestCosiGptSections([]int{espPartitionNum, usrAPartitionNum, hashAPartitionNum,
				usrBPartitionNum, hashBPartitionNum, oemPartitionNum, rootPartitionNum}),
		},
		Images: []cosiapi.FileSystem{
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", espPartitionNum),
				},
				MountPoint: "/boot",
				FsType:     "vfat",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeESP],
			},
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", usrAPartitionNum),
				},
				MountPoint: "/usr",
				FsType:     "btrfs",
				PartType:   "5dfbf5f4-2848-4bac-aa5e-0d9a20b745a6",
				Verity: &cosiapi.VerityConfig{
					Image: cosiapi.ImageFile{
						Path: fmt.Sprintf("images/image_%d.raw.zst", hashAPartitionNum),
					},
				},
			},
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", oemPartitionNum),
				},
				MountPoint: "/oem",
				FsType:     "btrfs",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeLinuxGeneric],
			},
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", rootPartitionNum),
				},
				MountPoint: "/",
				FsType:     "ext4",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeRoot],
			},
		},
		Bootloader: cosiapi.Bootloader{
			Type: cosiapi.BootloaderTypeSystemdBoot,
			SystemdBoot: &cosiapi.SystemDBoot{
				Entries: []cosiapi.SystemDBootEntry{
					{
						Type: "uki-standalone",
						Path: "/boot/EFI/Linux/vmlinuz-",
					},
				},
			},
		},
		Compression: cosiapi.Compression{
			MaxWindowLog: imagecustomizerapi.DefaultCosiCompressionLong,
		},
	}

	// Attach partition files.
	cosiExtractDir := filepath.Join(testTempDir, "cosiextract")
	if _, ok := extractCosiAndVerifyMetadata(t, outImageFilePath, cosiExtractDir, expectedCosiMetadata); !ok {
		return
	}

	rootMountDir := filepath.Join(testTempDir, "testrootdir")
	connection, err := testutils.ConnectToCosi(rootMountDir, cosiExtractDir, false, /*includeDefaultMounts*/
		baseImageInfo.MountPoints)
	require.NoError(t, err)
	defer connection.Close()
}

func TestCustomizeImageAcltKernelSwapInitramfs(t *testing.T) {
	baseImageInfo := testBaseImageAclt3
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	for _, command := range []string{"ukify", "objcopy"} {
		exists, err := file.CommandExists(command)
		require.NoError(t, err)
		if !exists {
			t.Skipf("The '%s' command is not available", command)
		}
	}

	toolsDir := testutils.GetDownloadedToolsDir(t, testutilsDir, baseImageDistroAzureLinux, baseImageVersionAzl3)

	testTempDir := filepath.Join(tmpDir, "TestCustomizeImageAclKernelSwapInitramfs")
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")
	outImageFilePath := filepath.Join(testTempDir, "image.raw")
	configFile := filepath.Join(testDir, "aclt-kernel-swap-initramfs.yaml")
	previewFeatures := append([]imagecustomizerapi.PreviewFeature{
		imagecustomizerapi.PreviewFeatureToolsDir,
	}, baseImageInfo.PreviewFeatures...)
	err := CustomizeImageWithConfigFile(t.Context(), configFile, ImageCustomizerOptions{
		BuildDir:             buildDir,
		InputImageFile:       baseImage,
		OutputImageFile:      outImageFilePath,
		OutputImageFormat:    imagecustomizerapi.ImageFormatTypeRaw,
		UseBaseImageRpmRepos: true,
		PreviewFeatures:      previewFeatures,
		SetFilesContext:      *setfilesContext,
		ToolsDir:             toolsDir,
	})
	require.NoError(t, err)

	// Inspect the UKI persisted in the output image, not the intermediate build files.
	imageConnection, err := testutils.ConnectToImage(buildDir, outImageFilePath, false, baseImageInfo.MountPoints)
	require.NoError(t, err)
	defer imageConnection.Close()

	espPath := filepath.Join(imageConnection.Chroot().RootDir(), "boot")
	ukiFiles, err := getUkiFiles(espPath)
	require.NoError(t, err)
	require.Len(t, ukiFiles, 1, "kernel swap should leave exactly one main UKI")

	initramfsPath := filepath.Join(testTempDir, "initramfs.img")
	err = extractSectionFromUkiToFile(ukiFiles[0], ".initrd", initramfsPath)
	require.NoError(t, err)
	initramfsInfo, err := os.Stat(initramfsPath)
	require.NoError(t, err, "the resulting UKI must contain an embedded initramfs")
	assert.Positive(t, initramfsInfo.Size(), "the embedded initramfs must not be empty")

	assert.NoError(t, imageConnection.CleanClose())
}
