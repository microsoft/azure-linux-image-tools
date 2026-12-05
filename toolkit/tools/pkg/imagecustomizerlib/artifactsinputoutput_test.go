package imagecustomizerlib

import (
	"fmt"
	"os"
	"path/filepath"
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
)

const (
	pseudoSignedMarker = "##TEST_MARKER_INJECTED##"
)

func TestOutputAndInjectArtifacts(t *testing.T) {
	baseImage, baseImageInfo := checkSkipForCustomizeDefaultAzureLinuxImage(t)
	if baseImageInfo.Version == baseImageVersionAzl2 {
		t.Skip("'systemd-boot' is not available on Azure Linux 2.0")
	}

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir, "TestOutputAndInjectArtifacts")
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")
	buildDirCustomize := filepath.Join(buildDir, "customize")
	outImageFilePath := filepath.Join(testTempDir, "image.raw")
	configFile := filepath.Join(testDir, artifactsOutputConfigFile(t, baseImageInfo))
	outputArtifactsDir := filepath.Join(testDir, "out/artifacts-output/artifacts")

	// Clean artifacts dir
	err = os.RemoveAll(outputArtifactsDir)
	if !assert.NoError(t, err) {
		return
	}

	// Customize image
	err = basicCustomizeImageWithConfigFile(t.Context(), buildDirCustomize, configFile, baseImage, outImageFilePath, "raw",
		baseImageInfo.PreviewFeatures)
	if !assert.NoError(t, err) {
		return
	}

	espFiles := verifyAndSignOutputtedArtifacts(t, baseImageInfo, outputArtifactsDir, false)

	injectConfigPath := filepath.Join(outputArtifactsDir, "inject-files.yaml")

	// Add extra file to config.
	var config imagecustomizerapi.InjectFilesConfig
	err = imagecustomizerapi.UnmarshalYamlFile(injectConfigPath, &config)
	if !assert.NoError(t, err) {
		return
	}

	aFilePath := filepath.Join(testDir, "files/a.txt")
	config.InjectFiles = append(config.InjectFiles, imagecustomizerapi.InjectArtifactMetadata{
		Partition: imagecustomizerapi.InjectFilePartition{
			MountIdType: imagecustomizerapi.MountIdentifierTypePartLabel,
			Id:          "EFI System Partition",
		},
		Source:      aFilePath,
		Destination: "/a.txt",
	})

	err = imagecustomizerapi.MarshalYamlFile(injectConfigPath, &config)
	if !assert.NoError(t, err) {
		return
	}

	// Use new buildDir to ensure the buildDir is created if it doesn't exist.
	buildDirInject := filepath.Join(buildDir, "inject")

	// Inject artifacts into a fresh copy of the raw image
	options := InjectFilesOptions{
		BuildDir:       buildDirInject,
		InputImageFile: outImageFilePath,
	}
	err = InjectFilesWithConfigFile(t.Context(), injectConfigPath, options)
	if !assert.NoError(t, err) {
		return
	}

	// Mount injected image and verify one file was injected
	// Connect to customized image.
	mountPoints := []testutils.MountPoint{
		{
			PartitionNum:   3,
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
	}

	// Connect to customized image.
	imageConnection, err := testutils.ConnectToImage(buildDir, outImageFilePath, false /*includeDefaultMounts*/, mountPoints)
	if !assert.NoError(t, err) {
		return
	}
	defer imageConnection.Close()

	verifyInjectedFiles(t, filepath.Join(imageConnection.Chroot().RootDir(), "boot/efi"), espFiles)
	verifyFileContentsSame(t, aFilePath, filepath.Join(imageConnection.Chroot().RootDir(), "/boot/efi/a.txt"))
}

// artifactsOutputConfigFile returns the artifacts-output test config file appropriate for the
// given base image version (azl3 vs azl4) and host architecture.
func artifactsOutputConfigFile(t *testing.T, baseImageInfo testBaseImageInfo) string {
	switch baseImageInfo.Version {
	case baseImageVersionAzl2, baseImageVersionAzl3:
		return "artifacts-output-azl3.yaml"
	case baseImageVersionAzl4:
		return "artifacts-output-azl4.yaml"
	default:
		t.Fatalf("unsupported base image version for artifacts-output test: %s", baseImageInfo.Version)
		return ""
	}
}

// artifactsOutputVerityConfigFile returns the artifacts-output-verity test config file appropriate for the
// given base image version (azl3 vs azl4) and host architecture.
func artifactsOutputVerityConfigFile(t *testing.T, baseImageInfo testBaseImageInfo, useToolsDir bool) string {
	toolsDirSuffix := ""
	if useToolsDir {
		toolsDirSuffix = "-toolsdir"
	}

	switch baseImageInfo.Version {
	case baseImageVersionAzl2, baseImageVersionAzl3:
		return fmt.Sprintf("artifacts-output-verity-azl3%s.yaml", toolsDirSuffix)

	case baseImageVersionAzl4:
		return fmt.Sprintf("artifacts-output-verity-azl4%s.yaml", toolsDirSuffix)

	default:
		t.Fatalf("unsupported base image version for artifacts-output-verity test: %s", baseImageInfo.Version)
		return ""
	}
}

func TestOutputAndInjectArtifactsCosi(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinuxAll {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testOutputAndInjectArtifactsCosiHelper(t, baseImageInfo, false)
		})

		t.Run(baseImageInfo.Name+"ToolsDir", func(t *testing.T) {
			testOutputAndInjectArtifactsCosiHelper(t, baseImageInfo, true)
		})
	}
}

func testOutputAndInjectArtifactsCosiHelper(t *testing.T, baseImageInfo testBaseImageInfo, useToolsDir bool) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)
	if baseImageInfo.Version == baseImageVersionAzl2 {
		t.Skip("'systemd-boot' is not available on Azure Linux 2.0")
	}

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	toolsDir := ""
	if useToolsDir {
		toolsDir = testutils.GetDownloadedToolsDir(t, testutilsDir, baseImageInfo.Distro, baseImageInfo.Version)
	}

	testTempDir := filepath.Join(tmpDir, "TestOutputAndInjectArtifacts"+baseImageInfo.Name)
	if useToolsDir {
		testTempDir += "ToolsDir"
	}
	defer os.RemoveAll(testTempDir)

	buildDir := filepath.Join(testTempDir, "build")
	outImageFilePath := filepath.Join(testTempDir, "image.raw")
	cosiFilePath := filepath.Join(testTempDir, "image.cosi")
	configFile := filepath.Join(testDir, artifactsOutputVerityConfigFile(t, baseImageInfo, useToolsDir))
	outputArtifactsDir := filepath.Join(testDir, "./out/artifacts-output-verity/artifacts")
	injectConfigPath := filepath.Join(outputArtifactsDir, "inject-files.yaml")

	// Clean artifacts dir
	err = os.RemoveAll(outputArtifactsDir)
	if !assert.NoError(t, err) {
		return
	}

	// Customize image.
	err = CustomizeImageWithConfigFile(t.Context(), configFile, ImageCustomizerOptions{
		BuildDir:             buildDir,
		InputImageFile:       baseImage,
		OutputImageFile:      outImageFilePath,
		OutputImageFormat:    "raw",
		UseBaseImageRpmRepos: true,
		PreviewFeatures:      baseImageInfo.PreviewFeatures,
		SetFilesContext:      *setfilesContext,
		ToolsDir:             toolsDir,
	})
	if !assert.NoError(t, err) {
		return
	}

	espFiles := verifyAndSignOutputtedArtifacts(t, baseImageInfo, outputArtifactsDir, true)

	// Inject artifacts into image.
	options := InjectFilesOptions{
		BuildDir:          buildDir,
		InputImageFile:    outImageFilePath,
		OutputImageFile:   cosiFilePath,
		OutputImageFormat: "cosi",
		ToolsDir:          toolsDir,
	}
	err = InjectFilesWithConfigFile(t.Context(), injectConfigPath, options)
	if !assert.NoError(t, err) {
		return
	}

	const (
		espPartitionNum      = 1
		bootPartitionNum     = 2
		rootPartitionNum     = 3
		rootHashPartitionNum = 4
		varPartitionNum      = 5
	)

	expectedCosiMetadata := cosiapi.MetadataJson{
		Disk: cosiapi.Disk{
			Size:       5639 * diskutils.MiB,
			GptRegions: newTestCosiGptSections([]int{espPartitionNum, bootPartitionNum, rootPartitionNum, rootHashPartitionNum, varPartitionNum}),
		},
		Images: []cosiapi.FileSystem{
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", espPartitionNum),
				},
				MountPoint: "/boot/efi",
				FsType:     "vfat",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeESP],
			},
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", bootPartitionNum),
				},
				MountPoint: "/boot",
				FsType:     "ext4",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeLinuxGeneric],
			},
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", rootPartitionNum),
				},
				MountPoint: "/",
				FsType:     "ext4",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeLinuxGeneric],
				Verity: &cosiapi.VerityConfig{
					Image: cosiapi.ImageFile{
						Path: fmt.Sprintf("images/image_%d.raw.zst", rootHashPartitionNum),
					},
				},
			},
			{
				Image: cosiapi.ImageFile{
					Path: fmt.Sprintf("images/image_%d.raw.zst", varPartitionNum),
				},
				MountPoint: "/var",
				FsType:     "ext4",
				PartType:   imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeLinuxGeneric],
			},
		},
		Bootloader: cosiapi.Bootloader{
			Type: "systemd-boot",
			SystemdBoot: &cosiapi.SystemDBoot{
				Entries: []cosiapi.SystemDBootEntry{
					{
						Type: "uki-standalone",
						Path: "/boot/efi/EFI/Linux/vmlinuz-",
					},
				},
			},
		},
		Compression: cosiapi.Compression{
			MaxWindowLog: imagecustomizerapi.DefaultCosiCompressionLong,
		},
	}

	// Connect to image.
	cosiExtractDir := filepath.Join(testTempDir, "cosiextract")
	if _, ok := extractCosiAndVerifyMetadata(t, cosiFilePath, cosiExtractDir, expectedCosiMetadata); !ok {
		return
	}

	rootMountDir := filepath.Join(testTempDir, "testrootdir")
	connection, err := testutils.ConnectToCosi(rootMountDir, cosiExtractDir, false, /*includeDefaultMounts*/
		[]testutils.MountPoint{
			{
				PartitionNum:   rootPartitionNum,
				Path:           "/",
				FileSystemType: "ext4",
				Verity: &testutils.VerityMount{
					HashPartitionNum: rootHashPartitionNum,
				},
			},
			{
				PartitionNum:   bootPartitionNum,
				Path:           "/boot",
				FileSystemType: "ext4",
			},
			{
				PartitionNum:   espPartitionNum,
				Path:           "/boot/efi",
				FileSystemType: "vfat",
			},
			{
				PartitionNum:   varPartitionNum,
				Path:           "/var",
				FileSystemType: "ext4",
			},
		})
	require.NoError(t, err)
	defer connection.Close()

	gptPath := filepath.Join(cosiExtractDir, "image_gpt.raw")
	gptStat, err := os.Stat(gptPath)
	require.NoError(t, err)

	espStat := connection.PartStat(espPartitionNum)
	bootStat := connection.PartStat(bootPartitionNum)
	rootStat := connection.PartStat(rootPartitionNum)
	rootHashStat := connection.PartStat(rootHashPartitionNum)
	varStat := connection.PartStat(varPartitionNum)

	// Check partition sizes.
	// Standard GPT size = MBR (512) + GPT Header (512) + Partition Entries (128 × 128 = 16384) = 17408 bytes
	assert.Equal(t, int64(17408), gptStat.Size())
	assert.Equal(t, int64(500*diskutils.MiB), espStat.Size())
	assert.Equal(t, int64(2*diskutils.GiB), rootStat.Size())
	assert.Equal(t, int64(17*diskutils.MiB), rootHashStat.Size())

	// These partitions are shrunk. Their final size will vary based on base image version, package versions, filesystem
	// implementation details, and randomness. So, just enforce that the final size is below an arbitary value. Values
	// were picked by observing values seen during test and adding a good buffer.
	assert.Greater(t, int64(150*diskutils.MiB), bootStat.Size())
	assert.Greater(t, int64(150*diskutils.MiB), varStat.Size())

	espMountPath := filepath.Join(rootMountDir, "boot/efi")
	rootDevice := connection.PartitionDevPath(rootPartitionNum)
	rootHashDevice := connection.PartitionDevPath(rootHashPartitionNum)

	rootUuid, _, err := shell.Execute("blkid", "--probe", "-s", "UUID", "-o", "value", rootDevice)
	require.NoError(t, err)
	rootUuid = strings.TrimSpace(rootUuid)

	rootHashUuid, _, err := shell.Execute("blkid", "--probe", "-s", "UUID", "-o", "value", rootHashDevice)
	require.NoError(t, err)
	rootHashUuid = strings.TrimSpace(rootHashUuid)

	verifyInjectedFiles(t, espMountPath, espFiles)
	verifyVerityUki(t, espMountPath, rootDevice, uint64(rootStat.Size()), rootHashDevice,
		"UUID="+rootUuid, "UUID="+rootHashUuid, "root", buildDir, "restart-on-corruption", false /*inlineVerity*/)

	require.NoError(t, connection.CleanClose())
}

func verifyAndSignOutputtedArtifacts(t *testing.T, baseImageInfo testBaseImageInfo, outputArtifactsDir string, expectVerityHash bool) []string {
	// Resolve the distro-version's boot file layout so artifact destinations can be checked against the distro's
	// actual ESP paths. The boot file names differ per distro-version (for example, Azure Linux 4 uses the Fedora-style
	// uppercase BOOTX64.EFI shim, while Azure Linux 3 uses lowercase bootx64.efi).
	distroHandler, err := NewDistroHandler(baseImageInfo.TargetOs())
	if !assert.NoError(t, err) {
		return nil
	}
	bootConfig, err := distroHandler.GetBootArchConfig()
	if !assert.NoError(t, err) {
		return nil
	}

	// Confirm inject-files.yaml was generated
	injectConfigPath := filepath.Join(outputArtifactsDir, "inject-files.yaml")
	exists, err := file.PathExists(injectConfigPath)
	assert.NoError(t, err)
	assert.True(t, exists, "Expected inject-files.yaml to be generated")

	var injectConfig imagecustomizerapi.InjectFilesConfig
	err = imagecustomizerapi.UnmarshalYamlFile(injectConfigPath, &injectConfig)
	assert.NoError(t, err)

	// Check previewFeatures
	assert.Contains(t, injectConfig.PreviewFeatures, imagecustomizerapi.PreviewFeatureInjectFiles, "Expected previewFeatures to include 'inject-files'")

	// Check artifacts
	hasShim := false
	hasBootloader := false
	hasUKI := false
	hasUKIAddon := false
	hasVerityHash := false
	espFiles := []string(nil)

	for _, entry := range injectConfig.InjectFiles {
		// Verify the type field is set
		assert.NotEmpty(t, entry.Type, "Expected type field to be set for entry with destination: %s", entry.Destination)

		switch entry.Type {
		case imagecustomizerapi.OutputArtifactsItemShim:
			expectedShimDestination := filepath.Join("/", bootConfig.espBootBinaryPath)
			assert.Equal(t, expectedShimDestination, entry.Destination, "Expected shim destination to match the distro ESP boot binary path")
			assert.True(t, strings.HasPrefix(entry.Source, "./shim/"), "Expected shim source to be in shim/ subdirectory")
			hasShim = true
			espFiles = append(espFiles, entry.Destination)

		case imagecustomizerapi.OutputArtifactsItemBootloader:
			expectedBootloaderDestination := filepath.Join("/", bootConfig.espGrubBinaryPath)
			assert.Equal(t, expectedBootloaderDestination, entry.Destination, "Expected bootloader destination to match the distro ESP grub binary path")
			assert.True(t, strings.HasPrefix(entry.Source, "./bootloader/"), "Expected bootloader source to be in bootloader/ subdirectory")
			hasBootloader = true
			espFiles = append(espFiles, entry.Destination)

		case imagecustomizerapi.OutputArtifactsItemUkis:
			assert.True(t, strings.HasPrefix(entry.Destination, "/EFI/Linux/vmlinuz"), "Expected UKI destination to start with /EFI/Linux/vmlinuz")
			assert.True(t, strings.HasSuffix(entry.Destination, ".efi"), "Expected UKI destination to end with .efi")
			assert.True(t, strings.HasPrefix(entry.Source, "./ukis/"), "Expected UKI source to be in ukis/ subdirectory")
			assert.False(t, strings.Contains(entry.Destination, ".efi.extra.d/"), "Expected main UKI files to not be in .extra.d/ directory")
			hasUKI = true
			espFiles = append(espFiles, entry.Destination)

		case imagecustomizerapi.OutputArtifactsItemUkiAddons:
			// UKI addon file validation
			assert.True(t, strings.HasPrefix(entry.Destination, "/EFI/Linux/vmlinuz"), "Expected UKI addon destination to start with /EFI/Linux/vmlinuz")
			assert.True(t, strings.Contains(entry.Destination, ".efi.extra.d/"), "Expected UKI addon destination to be in .efi.extra.d/ subdirectory")
			assert.True(t, strings.HasSuffix(entry.Destination, ".addon.efi"), "Expected UKI addon destination to end with .addon.efi")
			assert.True(t, strings.HasPrefix(entry.Source, "./ukis/"), "Expected UKI addon source to be in ukis/ subdirectory")
			assert.True(t, strings.Contains(entry.Source, ".efi.extra.d/"), "Expected UKI addon source to be in .efi.extra.d/ subdirectory")
			hasUKIAddon = true
			espFiles = append(espFiles, entry.Destination)

		case imagecustomizerapi.OutputArtifactsItemVerityHash:
			// Verify verity hash artifact properties
			assert.Equal(t, "/root.hash", entry.Destination, "Expected verity hash destination to be /root.hash")
			assert.True(t, strings.HasPrefix(entry.Source, "./verity-hash/"), "Expected verity hash source to be in verity-hash/ subdirectory")
			assert.Equal(t, "./verity-hash/root.hash", entry.Source, "Expected verity hash source filename to match destination filename")

			// Verify the hash file exists
			hashFilePath := filepath.Join(outputArtifactsDir, entry.Source)
			hashFileExists, err := file.PathExists(hashFilePath)
			assert.NoError(t, err)
			assert.True(t, hashFileExists, "Expected verity hash file to exist at %s", hashFilePath)

			// Verify the hash file has content (should be hex-encoded root hash)
			hashContent, err := os.ReadFile(hashFilePath)
			assert.NoError(t, err)
			assert.NotEmpty(t, hashContent, "Expected verity hash file to have content")

			hasVerityHash = true
		}

		// Check that the unsigned file exists at the source path
		unsignedPath := filepath.Join(outputArtifactsDir, entry.Source)
		_, err := os.Stat(unsignedPath)
		assert.NoErrorf(t, err, "failed to check if unsigned file exists ('%s')", unsignedPath)

		// Pseudo sign the file by replacing it with a signed version
		err = pseudoSignFile(unsignedPath)
		assert.NoErrorf(t, err, "pseudo sign file failed (path='%s')", unsignedPath)
	}

	// Ensure all the expected files were seen.
	expectedCount := 3 // shim, bootloader, main UKI
	if expectVerityHash {
		expectedCount = 4 // + verity hash
	}

	assert.Equal(t, expectedCount, len(injectConfig.InjectFiles))
	assert.True(t, hasShim, "Expected an inject entry for shim")
	assert.True(t, hasBootloader, "Expected an inject entry for bootloader")
	assert.True(t, hasUKI, "Expected at least one inject entry for main UKI")
	assert.False(t, hasUKIAddon, "Expected no UKI addons, since the main UKI holds the kernel command line")
	if expectVerityHash {
		assert.True(t, hasVerityHash, "Expected an inject entry for verity-hash")
	}

	return espFiles
}

func verifyInjectedFiles(t *testing.T, partitionDir string, partitionFiles []string) {
	// Check the injected files.
	for _, filePath := range partitionFiles {
		injectedFilePath := filepath.Join(partitionDir, filePath)

		contains, err := fileContainsMarker(injectedFilePath, pseudoSignedMarker)
		assert.NoError(t, err)
		assert.Truef(t, contains, "Expected injected file to exist (%s)", injectedFilePath)
	}
}

func pseudoSignFile(filePath string) error {
	err := appendMarker(filePath, pseudoSignedMarker)
	if err != nil {
		return err
	}

	return nil
}

func appendMarker(path string, marker string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	_, err = f.WriteString(marker)
	return err
}

func fileContainsMarker(path string, marker string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return strings.Contains(string(content), marker), nil
}
