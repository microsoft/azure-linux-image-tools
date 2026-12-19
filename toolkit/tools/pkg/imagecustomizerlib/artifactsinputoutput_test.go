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
)

const (
	pseudoSignedMarker = "##TEST_MARKER_INJECTED##"
)

func TestOutputAndInjectArtifacts(t *testing.T) {
	for _, baseImageInfo := range baseImageAzureLinux3Plus {
		t.Run(baseImageInfo.Name, func(t *testing.T) {
			testOutputAndInjectArtifacts(t, baseImageInfo)
		})
	}
}

func testOutputAndInjectArtifacts(t *testing.T, baseImageInfo testBaseImageInfo) {
	baseImage := checkSkipForCustomizeImage(t, baseImageInfo)

	ukifyExists, err := file.CommandExists("ukify")
	assert.NoError(t, err)
	if !ukifyExists {
		t.Skip("The 'ukify' command is not available")
	}

	testTempDir := filepath.Join(tmpDir, "TestOutputAndInjectArtifacts"+baseImageInfo.Name)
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

func verifyAndSignOutputtedArtifacts(t *testing.T, baseImageInfo testBaseImageInfo, outputArtifactsDir string,
	expectVerityHash bool,
) []string {
	type expectedInjectArtifactMetadata struct {
		Partition   string
		Destination string
		Source      string
		Type        imagecustomizerapi.OutputArtifactsItemType
	}

	type artifactTestImageKey struct {
		distro  string
		version string
		arch    string
	}

	var expectedEfiArtifacts = map[artifactTestImageKey][]expectedInjectArtifactMetadata{
		{baseImageDistroAzureLinux, baseImageVersionAzl3, "amd64"}: {
			{"esp", "/EFI/BOOT/bootx64.efi", "./shim/bootx64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/mmx64.efi", "./shim/mmx64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/grubx64.efi", "./bootloader/grubx64.efi", imagecustomizerapi.OutputArtifactsItemBootloader},
		},
		{baseImageDistroAzureLinux, baseImageVersionAzl3, "arm64"}: {
			{"esp", "/EFI/BOOT/bootaa64.efi", "./shim/bootaa64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/mmaa64.efi", "./shim/mmaa64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/grubaa64.efi", "./bootloader/grubaa64.efi", imagecustomizerapi.OutputArtifactsItemBootloader},
		},
		{baseImageDistroAzureLinux, baseImageVersionAzl4, "amd64"}: {
			{"esp", "/EFI/BOOT/BOOTX64.EFI", "./shim/BOOTX64.EFI", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/fbx64.efi", "./shim/fbx64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/mmx64.efi", "./shim/mmx64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/azurelinux/mmx64.efi", "./shim/mmx64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/azurelinux/shim.efi", "./shim/BOOTX64.EFI", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/azurelinux/shimx64.efi", "./shim/BOOTX64.EFI", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/grubx64.efi", "./bootloader/grubx64.efi", imagecustomizerapi.OutputArtifactsItemBootloader},
			{"esp", "/EFI/azurelinux/grubx64.efi", "./bootloader/grubx64.efi", imagecustomizerapi.OutputArtifactsItemBootloader},
		},
		{baseImageDistroAzureLinux, baseImageVersionAzl4, "arm64"}: {
			{"esp", "/EFI/BOOT/BOOTAA64.EFI", "./shim/BOOTAA64.EFI", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/fbaa64.efi", "./shim/fbaa64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/mmaa64.efi", "./shim/mmaa64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/azurelinux/mmaa64.efi", "./shim/mmaa64.efi", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/azurelinux/shim.efi", "./shim/BOOTAA64.EFI", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/azurelinux/shimaa64.efi", "./shim/BOOTAA64.EFI", imagecustomizerapi.OutputArtifactsItemShim},
			{"esp", "/EFI/BOOT/grubaa64.efi", "./bootloader/grubaa64.efi", imagecustomizerapi.OutputArtifactsItemBootloader},
			{"esp", "/EFI/azurelinux/grubaa64.efi", "./bootloader/grubaa64.efi", imagecustomizerapi.OutputArtifactsItemBootloader},
		},
	}

	injectConfigPath := filepath.Join(outputArtifactsDir, "inject-files.yaml")
	var injectConfig imagecustomizerapi.InjectFilesConfig
	require.NoError(t, imagecustomizerapi.UnmarshalYamlFile(injectConfigPath, &injectConfig))
	assert.Contains(t, injectConfig.PreviewFeatures, imagecustomizerapi.PreviewFeatureInjectFiles, "Expected previewFeatures to include 'inject-files'")

	expected, ok := expectedEfiArtifacts[artifactTestImageKey{baseImageInfo.Distro, baseImageInfo.Version, runtime.GOARCH}]
	require.Truef(t, ok, "No expected artifacts for Azure Linux %s on %s", baseImageInfo.Version, runtime.GOARCH)
	if expectVerityHash {
		expected = append(expected, expectedInjectArtifactMetadata{
			"boot", "/root.hash", "./verity-hash/root.hash", imagecustomizerapi.OutputArtifactsItemVerityHash,
		})
	}
	assert.Len(t, injectConfig.InjectFiles, len(expected)+1, "Expected the listed artifacts and one main UKI")

	expectedByDestination := make(map[string]expectedInjectArtifactMetadata, len(expected))
	for _, entry := range expected {
		expectedByDestination[entry.Destination] = entry
	}

	partitions := make(map[string]imagecustomizerapi.InjectFilePartition)
	signedSources := make(map[string]struct{})
	hasUKI := false
	hasUKIAddon := false
	var espFiles []string
	for _, entry := range injectConfig.InjectFiles {
		switch entry.Type {
		case imagecustomizerapi.OutputArtifactsItemUkis:
			assert.True(t, strings.HasPrefix(entry.Destination, "/EFI/Linux/vmlinuz"), "Expected UKI destination to start with /EFI/Linux/vmlinuz")
			assert.True(t, strings.HasSuffix(entry.Destination, ".efi"), "Expected UKI destination to end with .efi")
			assert.True(t, strings.HasPrefix(entry.Source, "./ukis/"), "Expected UKI source to be in ukis/ subdirectory")
			assert.False(t, strings.Contains(entry.Destination, ".efi.extra.d/"), "Expected main UKI files to not be in .extra.d/ directory")
			hasUKI = true
			espFiles = append(espFiles, entry.Destination)

		case imagecustomizerapi.OutputArtifactsItemUkiAddons:
			assert.True(t, strings.HasPrefix(entry.Destination, "/EFI/Linux/vmlinuz"), "Expected UKI addon destination to start with /EFI/Linux/vmlinuz")
			assert.True(t, strings.Contains(entry.Destination, ".efi.extra.d/"), "Expected UKI addon destination to be in .efi.extra.d/ subdirectory")
			assert.True(t, strings.HasSuffix(entry.Destination, ".addon.efi"), "Expected UKI addon destination to end with .addon.efi")
			assert.True(t, strings.HasPrefix(entry.Source, "./ukis/"), "Expected UKI addon source to be in ukis/ subdirectory")
			assert.True(t, strings.Contains(entry.Source, ".efi.extra.d/"), "Expected UKI addon source to be in .efi.extra.d/ subdirectory")
			hasUKIAddon = true
			espFiles = append(espFiles, entry.Destination)

		case imagecustomizerapi.OutputArtifactsItemShim, imagecustomizerapi.OutputArtifactsItemBootloader,
			imagecustomizerapi.OutputArtifactsItemVerityHash:

			// Mark off each expected artifact as it is found.
			want, ok := expectedByDestination[entry.Destination]
			require.Truef(t, ok, "Unexpected or duplicate artifact destination %q", entry.Destination)
			delete(expectedByDestination, entry.Destination)

			require.Equal(t, want.Source, entry.Source, "Artifact source for %s", entry.Destination)
			require.Equal(t, want.Type, entry.Type, "Artifact type for %s", entry.Destination)

			assert.Equal(t, imagecustomizerapi.MountIdentifierTypePartUuid, entry.Partition.MountIdType)
			assert.True(t, imagecustomizerapi.IsValidUuid(entry.Partition.Id))

			// The contents of entry.Partition.Id is dynamic and random. So, it can't be checked against a static value.
			// But at least ensure that entries that should be on the same partition are on the same partition.
			if partition, ok := partitions[want.Partition]; ok {
				assert.Equal(t, partition, entry.Partition, "Expected %s to be on %q", entry.Destination, partition)
			} else {
				partitions[want.Partition] = entry.Partition
			}
			if want.Partition == "esp" {
				espFiles = append(espFiles, entry.Destination)
			}

		default:
			t.Fatalf("Unexpected artifact type %q for %q", entry.Type, entry.Destination)
		}

		require.Truef(t, filepath.IsLocal(entry.Source), "Expected a relative artifact source, got %q", entry.Source)
		unsignedPath := filepath.Join(outputArtifactsDir, entry.Source)
		if _, signed := signedSources[unsignedPath]; !signed {
			info, err := os.Stat(unsignedPath)
			require.NoError(t, err)
			require.Truef(t, info.Mode().IsRegular(), "Expected an artifact file at %q", unsignedPath)
			if entry.Type == imagecustomizerapi.OutputArtifactsItemVerityHash {
				assert.Positive(t, info.Size(), "Expected verity hash file to have content")
			}
			require.NoError(t, pseudoSignFile(unsignedPath))
			signedSources[unsignedPath] = struct{}{}
		}
	}

	assert.Empty(t, expectedByDestination, "Missing expected artifacts")
	assert.True(t, hasUKI, "Expected at least one inject entry for main UKI")
	assert.False(t, hasUKIAddon, "Expected no UKI addons, since the main UKI holds the kernel command line")
	if expectVerityHash {
		// There is currently a limitation in Image Customizer where the verity hash file must be stored on a separate
		// /boot partition.
		assert.NotEqual(t, partitions["esp"], partitions["boot"], "Expected distinct ESP and boot partitions")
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
