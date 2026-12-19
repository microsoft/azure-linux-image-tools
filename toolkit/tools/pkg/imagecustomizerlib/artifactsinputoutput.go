// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.opentelemetry.io/otel"
	"go.yaml.in/yaml/v3"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/randomization"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safemount"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/sliceutils"
	"golang.org/x/sys/unix"
)

var (
	// Artifact handling errors
	ErrArtifactImageConnection              = NewImageCustomizerError("Artifacts:ImageConnection", "failed to connect to image file to output artifacts")
	ErrArtifactESPPartitionMount            = NewImageCustomizerError("Artifacts:ESPPartitionMount", "failed to mount ESP partition")
	ErrArtifactUKIDirectoryRead             = NewImageCustomizerError("Artifacts:UKIDirectoryRead", "failed to read UKI directory")
	ErrArtifactBinaryCopy                   = NewImageCustomizerError("Artifacts:BinaryCopy", "failed to copy binary")
	ErrArtifactRootHashDump                 = NewImageCustomizerError("Artifacts:RootHashDump", "failed to dump root hash")
	ErrArtifactInjectFilesYamlWrite         = NewImageCustomizerError("Artifacts:InjectFilesYamlWrite", "failed to write inject-files.yaml")
	ErrArtifactInjectFilesYamlMarshal       = NewImageCustomizerError("Artifacts:InjectFilesYamlMarshal", "failed to marshal inject files metadata")
	ErrArtifactInvalidInjectFilesConfig     = NewImageCustomizerError("Artifacts:InvalidInjectFilesConfig", "invalid inject files config")
	ErrArtifactInjectFilesPathResolution    = NewImageCustomizerError("Artifacts:InjectFilesPathResolution", "failed to get absolute path of inject-files.yaml")
	ErrArtifactInjectFilesImageConnection   = NewImageCustomizerError("Artifacts:InjectFilesImageConnection", "failed to connect to image file to inject files")
	ErrArtifactInjectFilesPartitionMount    = NewImageCustomizerError("Artifacts:InjectFilesPartitionMount", "failed to mount partition for file injection")
	ErrArtifactPartitionUnmount             = NewImageCustomizerError("Artifacts:PartitionUnmount", "failed to cleanly unmount partition")
	ErrArtifactCosiImageInfoCollect         = NewImageCustomizerError("Artifacts:CosiImageInfoCollect", "failed to collect OS information for cosi output format")
	ErrArtifactCosiImageConversion          = NewImageCustomizerError("Artifacts:CosiImageConversion", "failed to convert customized raw image to cosi output format")
	ErrArtifactOutputImageConversion        = NewImageCustomizerError("Artifacts:OutputImageConversion", "failed to convert customized raw image to output format")
	ErrArtifactImageConnectionForExtraction = NewImageCustomizerError("Artifacts:ImageConnectionForExtraction", "failed to connect to image")
	ErrArtifactImageConnectionClose         = NewImageCustomizerError("Artifacts:ImageConnectionClose", "failed to cleanly close image connection")
	ErrArtifactReleaseFileRead              = NewImageCustomizerError("Artifacts:ReleaseFileRead", "failed to read release file")
	ErrArtifactImageUuidNotFound            = NewImageCustomizerError("Artifacts:ImageUuidNotFound", "IMAGE_UUID not found in release file")
	ErrArtifactImageUuidParse               = NewImageCustomizerError("Artifacts:ImageUuidParse", "failed to parse IMAGE_UUID")
)

var ukiRegex = regexp.MustCompile(`^vmlinuz-.*\.efi$`)

func outputArtifacts(ctx context.Context, items []imagecustomizerapi.OutputArtifactsItemType,
	outputDir string, buildDir string, buildImage string, verityMetadata []verityDeviceMetadata,
	distroHandler DistroHandler,
) error {
	logger.Log.Infof("Outputting artifacts")

	_, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "output_artifacts")
	defer span.End()

	var outputArtifactsMetadata []imagecustomizerapi.InjectArtifactMetadata

	loopback, err := safeloopback.NewLoopback(buildImage)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrArtifactImageConnection, err)
	}
	defer loopback.Close()

	diskPartitions, err := diskutils.GetDiskPartitions(loopback.DevicePath())
	if err != nil {
		return err
	}

	systemBootPartition, err := findSystemBootPartition(diskPartitions)
	if err != nil {
		return err
	}

	bootPartition, err := findBootPartitionFromEsp(systemBootPartition, diskPartitions, buildDir, distroHandler)
	if err != nil {
		return err
	}

	systemBootPartitionTmpDir := filepath.Join(buildDir, tmpEspPartitionDirName)
	systemBootPartitionMount, err := safemount.NewMount(systemBootPartition.Path,
		systemBootPartitionTmpDir, systemBootPartition.FileSystemType, unix.MS_RDONLY, "", true)
	if err != nil {
		return fmt.Errorf("%w (partition='%s'):\n%w", ErrArtifactESPPartitionMount, systemBootPartition.Path, err)
	}
	defer systemBootPartitionMount.Close()

	// Detect system architecture
	bootConfig, err := distroHandler.GetBootArchConfig()
	if err != nil {
		return err
	}

	espInjectFilePartition := imagecustomizerapi.InjectFilePartition{
		MountIdType: imagecustomizerapi.MountIdentifierTypePartUuid,
		Id:          systemBootPartition.PartUuid,
	}

	bootInjectFilePartition := imagecustomizerapi.InjectFilePartition{
		MountIdType: imagecustomizerapi.MountIdentifierTypePartUuid,
		Id:          bootPartition.PartUuid,
	}

	// Tracks files that have identical file contents.
	// Some files are placed in multiple locations.
	// For example:
	// - /boot/efi/EFI/BOOT/grubx64.efi
	// - /boot/efi/EFI/azurelinux/grubx64.efi
	// If two or more files have the same file contents, then it should only output once so that it is only signed once.
	sha265ToOutputPath := map[string]string{}
	seenOutputPaths := map[string]string{}

	handleBootloaderFile := func(itemType, injectItemType imagecustomizerapi.OutputArtifactsItemType,
		espFilePath string, subdir string, optional bool,
	) error {
		fullEspFilePath := filepath.Join(systemBootPartitionTmpDir, espFilePath)
		sha256, err := file.GenerateSHA256(fullEspFilePath)
		if err != nil {
			if optional && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("failed to calculate hash of file (%s):\n%w", fullEspFilePath, err)
		}

		// Check for identical files.
		outputPath, seenSha256 := sha265ToOutputPath[sha256]
		if seenSha256 {
			logger.Log.Debugf("Reusing %s artifact for <ESP>/%s", outputPath, espFilePath)
		} else {
			binaryName := filepath.Base(espFilePath)
			outputPath = filepath.Join(string(itemType), subdir, binaryName)

			if otherEspFilePath, seenOutputPath := seenOutputPaths[outputPath]; seenOutputPath {
				// There are two files with the same file name but different file contents.
				// This could mean something is funky with the image. So, inform the user.
				logger.Log.Infof("Two %s output artifacts (%s, %s) have the same file name but different file contents", itemType,
					espFilePath, otherEspFilePath)

				// Use the path within the ESP in the output path, since this should be unique.
				// While this could be done for all the files, which would avoid the complexity of 'seenOutputPaths'
				// altogether, using a flat structure for most cases keeps backwards-compatability and results in a
				// cleaner output for normal images.
				outputPath = filepath.Join(string(itemType), subdir, espFilePath)
				if _, seenOutputPath := seenOutputPaths[outputPath]; seenOutputPath {
					return fmt.Errorf("internal error: expected nested output path to be unique (%s)", outputPath)
				}
			}
			seenOutputPaths[outputPath] = espFilePath

			// Copy the file to the output directory.
			// This also creates the output directory if it doesn't exist.
			fullOutputPath := filepath.Join(outputDir, outputPath)
			err := file.Copy(fullEspFilePath, fullOutputPath)
			if err != nil {
				return fmt.Errorf("%w (source='%s', destination='%s'):\n%w", ErrArtifactBinaryCopy, fullEspFilePath,
					fullOutputPath, err)
			}

			sha265ToOutputPath[sha256] = outputPath
		}

		outputArtifactsMetadata = append(outputArtifactsMetadata, imagecustomizerapi.InjectArtifactMetadata{
			Partition:   espInjectFilePartition,
			Source:      "./" + outputPath,
			Destination: filepath.Join("/", espFilePath),
			Type:        injectItemType,
		})
		logger.Log.Debugf("Added %s file to metadata: %s", itemType, outputPath)

		return nil
	}

	// Output UKIs
	if slices.Contains(items, imagecustomizerapi.OutputArtifactsItemUkis) {
		// Read the UKIs directory in the ESP.
		ukiDir := filepath.Join(systemBootPartitionTmpDir, UkiOutputDir)
		dirEntries, err := os.ReadDir(ukiDir)
		if err != nil {
			return fmt.Errorf("%w (directory='%s'):\n%w", ErrArtifactUKIDirectoryRead, ukiDir, err)
		}

		for _, entry := range dirEntries {
			ukiFileName := entry.Name()
			if entry.IsDir() || !ukiRegex.MatchString(ukiFileName) {
				// Not a UKI.
				continue
			}

			// Output the UKI.
			ukiEspFilePath := filepath.Join(UkiOutputDir, ukiFileName)
			err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemUkis,
				imagecustomizerapi.OutputArtifactsItemUkis, ukiEspFilePath,
				"" /*subdir*/, false /*optional*/)
			if err != nil {
				return err
			}

			// Check for any addons in the addon directory (e.g., vmlinuz-6.6.104.2-4.azl3.efi.extra.d/)
			addonDirName := entry.Name() + ".extra.d"
			addonExtrasDirPath := filepath.Join(ukiDir, addonDirName)
			extrasFiles, err := os.ReadDir(addonExtrasDirPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("failed to read UKI extras directory (%s):\n%w", addonExtrasDirPath, err)
			}

			for _, extraFile := range extrasFiles {
				ukiAddonFileName := extraFile.Name()

				// TODO: Previously all the files under *.extra.d were output.
				// Is this needed by something?
				// *.sysext.raw and *.confext.raw seem likely candidates.
				// Though, those will need to be signed differently from a UKI.
				// So, perhaps they should have a different inject type?
				if entry.IsDir() || strings.HasSuffix(ukiAddonFileName, ".addon.efi") {
					// Not a UKI addon.
					continue
				}

				// Output the UKI addon.
				extraEspFilePath := filepath.Join(UkiOutputDir, addonDirName, ukiAddonFileName)
				err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemUkis,
					imagecustomizerapi.OutputArtifactsItemUkiAddons, extraEspFilePath,
					addonDirName, false /*optional*/)
				if err != nil {
					return err
				}
			}
		}

		// Search the all of distro's optional addons directory (if any).
		for _, optionalAddonsDir := range bootConfig.espExtraAddonsDirs {
			fullOptionalAddonsDir := filepath.Join(systemBootPartitionTmpDir, optionalAddonsDir)

			// Read the option UKI addons directory.
			dirEntries, err := os.ReadDir(fullOptionalAddonsDir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("failed to read distro's extra UKI addons dir (directory='%s'):\n%w",
					fullOptionalAddonsDir, err)
			}

			for _, entry := range dirEntries {
				ukiAddonFileName := entry.Name()
				if entry.IsDir() || strings.HasSuffix(ukiAddonFileName, ".addon.efi") {
					// Not a UKI addon.
					continue
				}

				// Output the optional UKI addon.
				espFilePath := filepath.Join(optionalAddonsDir, ukiAddonFileName)
				err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemUkis,
					imagecustomizerapi.OutputArtifactsItemUkiAddons, espFilePath,
					"" /*subdir*/, false /*optional*/)
				if err != nil {
					return err
				}
			}
		}
	}

	// Output shim
	if slices.Contains(items, imagecustomizerapi.OutputArtifactsItemShim) {
		err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemShim,
			imagecustomizerapi.OutputArtifactsItemShim, bootConfig.espBootBinaryPath,
			"" /*subdir*/, false /*optional*/)
		if err != nil {
			return err
		}

		for _, efiPath := range bootConfig.espExtraShimEfiPaths {
			err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemShim,
				imagecustomizerapi.OutputArtifactsItemShim, efiPath,
				"" /*subdir*/, false /*optional*/)
			if err != nil {
				return err
			}
		}
	}

	// Output bootloader (e.g. GRUBX64.efi)
	if slices.Contains(items, imagecustomizerapi.OutputArtifactsItemBootloader) {
		err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemBootloader,
			imagecustomizerapi.OutputArtifactsItemBootloader, bootConfig.espGrubBinaryPath,
			"" /*subdir*/, false /*optional*/)
		if err != nil {
			return err
		}

		for _, efiPath := range bootConfig.espExtraBootloaderEfiPaths {
			err = handleBootloaderFile(imagecustomizerapi.OutputArtifactsItemBootloader,
				imagecustomizerapi.OutputArtifactsItemBootloader, efiPath,
				"" /*subdir*/, false /*optional*/)
			if err != nil {
				return err
			}
		}
	}

	// Output verity hash
	if slices.Contains(items, imagecustomizerapi.OutputArtifactsItemVerityHash) {
		// Create subdirectory for verity hashes
		verityHashOutputSubdir := filepath.Join(outputDir, string(imagecustomizerapi.OutputArtifactsItemVerityHash))
		err = os.MkdirAll(verityHashOutputSubdir, 0o755)
		if err != nil {
			return fmt.Errorf("failed to create verity-hash subdirectory:\n%w", err)
		}

		for _, verity := range verityMetadata {
			if verity.hashSignaturePath == "" {
				continue
			}

			// Use the exact destination filename (e.g., "usr.hash" if hashSignaturePath is "/boot/usr.hash").
			destination := strings.TrimPrefix(verity.hashSignaturePath, "/boot")
			hashFile := filepath.Base(destination)
			destPath := filepath.Join(verityHashOutputSubdir, hashFile)
			err = file.Write(verity.rootHash, destPath)
			if err != nil {
				return fmt.Errorf("%w (name='%s', path='%s'):\n%w", ErrArtifactRootHashDump, verity.name, destPath, err)
			}

			source := "./" + string(imagecustomizerapi.OutputArtifactsItemVerityHash) + "/" + hashFile
			outputArtifactsMetadata = append(outputArtifactsMetadata, imagecustomizerapi.InjectArtifactMetadata{
				Partition:   bootInjectFilePartition,
				Source:      source,
				Destination: filepath.Join("/", destination),
				Type:        imagecustomizerapi.OutputArtifactsItemVerityHash,
			})
			logger.Log.Debugf("Added verity hash file to metadata: %s", hashFile)
		}
	}

	err = writeInjectFilesYaml(outputArtifactsMetadata, outputDir)
	if err != nil {
		return fmt.Errorf("%w (outputDir='%s'):\n%w", ErrArtifactInjectFilesYamlWrite, outputDir, err)
	}

	err = systemBootPartitionMount.CleanClose()
	if err != nil {
		return err
	}

	err = loopback.CleanClose()
	if err != nil {
		return err
	}

	return nil
}

func writeInjectFilesYaml(metadata []imagecustomizerapi.InjectArtifactMetadata, outputDir string) error {
	injectPreviewFeatures := []imagecustomizerapi.PreviewFeature{imagecustomizerapi.PreviewFeatureInjectFiles}

	yamlStruct := imagecustomizerapi.InjectFilesConfig{
		InjectFiles:     metadata,
		PreviewFeatures: injectPreviewFeatures,
	}

	yamlBytes, err := yaml.Marshal(&yamlStruct)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrArtifactInjectFilesYamlMarshal, err)
	}

	outputFilePath := filepath.Join(outputDir, "inject-files.yaml")
	if err := os.WriteFile(outputFilePath, yamlBytes, 0o644); err != nil {
		return fmt.Errorf("%w (file='%s'):\n%w", ErrArtifactInjectFilesYamlWrite, outputFilePath, err)
	}

	return nil
}

func InjectFilesWithConfigFile(ctx context.Context, configFile string, options InjectFilesOptions) error {
	var config imagecustomizerapi.InjectFilesConfig
	err := imagecustomizerapi.UnmarshalYamlFile(configFile, &config)
	if err != nil {
		return err
	}

	if err := config.IsValid(); err != nil {
		return fmt.Errorf("%w:\n%w", ErrArtifactInvalidInjectFilesConfig, err)
	}

	if err := options.IsValid(); err != nil {
		return err
	}

	baseConfigPath, _ := filepath.Split(configFile)

	absBaseConfigPath, err := filepath.Abs(baseConfigPath)
	if err != nil {
		return fmt.Errorf("%w (path='%s'):\n%w", ErrArtifactInjectFilesPathResolution, baseConfigPath, err)
	}

	err = injectFilesWithOptions(ctx, absBaseConfigPath, config.InjectFiles, options)
	if err != nil {
		return err
	}

	return nil
}

func injectFilesWithOptions(ctx context.Context, baseConfigPath string,
	metadata []imagecustomizerapi.InjectArtifactMetadata, options InjectFilesOptions,
) error {
	logger.Log.Debugf("Injecting Files")

	ctx, span := otel.GetTracerProvider().Tracer(OtelTracerName).Start(ctx, "inject_files")
	defer span.End()

	buildDirAbs, err := filepath.Abs(options.BuildDir)
	if err != nil {
		return err
	}

	// Ensure build directory exists.
	err = os.MkdirAll(buildDirAbs, os.ModePerm)
	if err != nil {
		return err
	}

	var toolsChrootOuter *ToolsChroot
	var toolsChroot *safechroot.Chroot
	if options.ToolsDir != "" {
		if err := validateToolsDir(options.ToolsDir); err != nil {
			return err
		}

		toolsChrootOuter, err = initToolsChroot(ctx, options.ToolsDir)
		if err != nil {
			return err
		}
		defer toolsChrootOuter.Close()

		toolsChroot = toolsChrootOuter.Chroot()
	}

	rawImageFile := filepath.Join(buildDirAbs, BaseImageName)

	detectedImageFormat, err := convertImageToRaw(options.InputImageFile, rawImageFile)
	if err != nil {
		return err
	}

	if options.OutputImageFormat != "" {
		detectedImageFormat = imagecustomizerapi.ImageFormatType(options.OutputImageFormat)
	}

	outputImageFile := options.OutputImageFile
	if outputImageFile == "" {
		outputImageFile = options.InputImageFile
	}

	err = injectFilesIntoImage(options.BuildDir, baseConfigPath, rawImageFile, metadata)
	if err != nil {
		return err
	}

	err = convertRawImageToOutputFormat(ctx, buildDirAbs, rawImageFile, detectedImageFormat, outputImageFile,
		options.CosiCompressionLevel, toolsChroot)
	if err != nil {
		return err
	}

	if toolsChrootOuter != nil {
		err = toolsChrootOuter.CleanClose()
		if err != nil {
			return err
		}
	}

	logger.Log.Infof("Success!")

	return nil
}

func injectFilesIntoImage(buildDir string, baseConfigPath string, rawImageFile string,
	metadata []imagecustomizerapi.InjectArtifactMetadata,
) error {
	loopback, err := safeloopback.NewLoopback(rawImageFile)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrArtifactInjectFilesImageConnection, err)
	}
	defer loopback.Close()

	diskPartitions, err := diskutils.GetDiskPartitions(loopback.DevicePath())
	if err != nil {
		return err
	}

	partitionsToMountpoints := make(map[imagecustomizerapi.InjectFilePartition]string)
	partUuidsToMountpoints := make(map[string]string)
	var mountedPartitions []*safemount.Mount

	for _, item := range metadata {
		partitionKey := item.Partition

		mountPath, exists := partitionsToMountpoints[item.Partition]
		if !exists {
			partition, _, err := findPartition(item.Partition.MountIdType, item.Partition.Id, diskPartitions)
			if err != nil {
				return err
			}

			mountPath, exists = partUuidsToMountpoints[partition.PartUuid]
			if !exists {
				mountPath = filepath.Join(buildDir, fmt.Sprintf("inject-partition-%d", len(mountedPartitions)))

				mount, err := safemount.NewMount(partition.Path, mountPath, partition.FileSystemType, 0, "", true)
				if err != nil {
					return fmt.Errorf("%w (partition='%s'):\n%w", ErrArtifactInjectFilesPartitionMount, partition.Path, err)
				}
				defer mount.Close()

				mountedPartitions = append(mountedPartitions, mount)
				partUuidsToMountpoints[partition.PartUuid] = mountPath
			}

			partitionsToMountpoints[partitionKey] = mountPath
		}

		srcPath := file.GetAbsPathWithBase(baseConfigPath, item.Source)
		destPath := filepath.Join(mountPath, item.Destination)
		err := file.Copy(srcPath, destPath)
		if err != nil {
			return fmt.Errorf("%w (source='%s', destination='%s'):\n%w", ErrArtifactBinaryCopy, srcPath, destPath, err)
		}
	}

	for _, m := range mountedPartitions {
		if err := m.CleanClose(); err != nil {
			return fmt.Errorf("%w (target='%s'):\n%w", ErrArtifactPartitionUnmount, m.Target(), err)
		}
	}

	err = loopback.CleanClose()
	if err != nil {
		return err
	}

	return nil
}

func prepareImageConversionData(ctx context.Context, buildDir string,
	toolsChroot *safechroot.Chroot, osImageConnection *osImageConnection, distroHandler DistroHandler,
) ([]fstabEntryPartNum, []verityDeviceMetadata, string,
	[]cosiapi.OsPackage, [randomization.UuidSize]byte, string, *cosiapi.Bootloader, error,
) {
	osRelease, err := extractOSRelease(osImageConnection.imageConnection)
	if err != nil {
		return nil, nil, "", nil, [randomization.UuidSize]byte{}, "", nil, err
	}

	osPackages, cosiBootMetadata, err := collectOSInfoHelper(ctx, buildDir, osImageConnection.imageConnection,
		distroHandler, toolsChroot)
	if err != nil {
		return nil, nil, "", nil, [randomization.UuidSize]byte{}, "", nil, err
	}

	imageUuid, imageUuidStr, err := tryExtractImageUUID(osImageConnection.imageConnection)
	if err != nil {
		return nil, nil, "", nil, [randomization.UuidSize]byte{}, "", nil, err
	}

	if imageUuidStr == "" {
		// File not generated by Image Customizer.
		// So, generate a new UUID.
		imageUuid, imageUuidStr, err = randomization.CreateUuid()
		if err != nil {
			return nil, nil, "", nil, [randomization.UuidSize]byte{}, "", nil, err
		}
	}

	return osImageConnection.partitionsLayout, osImageConnection.verityMetadata, osRelease, osPackages, imageUuid,
		imageUuidStr, cosiBootMetadata, nil
}

func tryExtractImageUUID(imageConnection *imageconnection.ImageConnection) ([randomization.UuidSize]byte, string, error) {
	var emptyUuid [randomization.UuidSize]byte

	releasePath := filepath.Join(imageConnection.Chroot().RootDir(), ImageCustomizerReleasePath)
	data, err := file.Read(releasePath)
	if errors.Is(err, fs.ErrNotExist) {
		return emptyUuid, "", nil
	}
	if err != nil {
		return emptyUuid, "", fmt.Errorf("%w (path='%s'):\n%w", ErrArtifactReleaseFileRead, releasePath, err)
	}

	lines := strings.Split(string(data), "\n")
	line, found := sliceutils.FindValueFunc(lines, func(line string) bool {
		return strings.HasPrefix(line, "IMAGE_UUID=")
	})
	if !found {
		return emptyUuid, "", fmt.Errorf("%w (path='%s')", ErrArtifactImageUuidNotFound, releasePath)
	}

	uuidStr := strings.Trim(strings.TrimPrefix(line, "IMAGE_UUID="), `"`)

	parsed, err := randomization.ParseUuidString(uuidStr)
	if err != nil {
		return emptyUuid, "", fmt.Errorf("%w (IMAGE_UUID='%s'):\n%w", ErrArtifactImageUuidParse, uuidStr, err)
	}

	return parsed, uuidStr, nil
}
