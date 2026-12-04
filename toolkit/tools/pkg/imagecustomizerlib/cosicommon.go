package imagecustomizerlib

import (
	"archive/tar"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagegen/diskutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/ptrutils"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/randomization"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safeloopback"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/sliceutils"
)

const (
	CosiMetadataName = "metadata.json"
)

var (
	// COSI-related errors
	ErrCosiDirectoryCreate = NewImageCustomizerError("COSI:DirectoryCreate", "failed to create COSI directory")
	ErrCosiBuildFile       = NewImageCustomizerError("COSI:BuildFile", "failed to build COSI file")
	ErrCosiMetadataMarshal = NewImageCustomizerError("COSI:MetadataMarshal", "failed to marshal COSI metadata")
	ErrCosiFileCreate      = NewImageCustomizerError("COSI:FileCreate", "failed to create COSI file")
)

type ImageBuildData struct {
	Source       string
	KnownInfo    outputPartitionMetadata
	Metadata     *cosiapi.FileSystem
	VeritySource string
}

func convertToCosi(buildDirAbs string, rawImageFile string, outputImageFile string,
	partitionsLayout []fstabEntryPartNum, verityMetadata []verityDeviceMetadata,
	osRelease string, osPackages []cosiapi.OsPackage, imageUuid [randomization.UuidSize]byte, imageUuidStr string,
	cosiBootMetadata *cosiapi.Bootloader, compressionLevel int, compressionLong int, includeVhdFooter bool,
	partitionOriginalSizes map[string]uint64,
) error {
	outputImageBase := strings.TrimSuffix(filepath.Base(outputImageFile), filepath.Ext(outputImageFile))
	outputDir := filepath.Join(buildDirAbs, "cosiimages")
	err := os.MkdirAll(outputDir, os.ModePerm)
	if err != nil {
		return fmt.Errorf("%w (directory='%s'):\n%w", ErrCosiDirectoryCreate, outputDir, err)
	}
	defer os.Remove(outputDir)

	imageLoopback, err := safeloopback.NewLoopback(rawImageFile)
	if err != nil {
		return err
	}
	defer imageLoopback.Close()

	// Extract GPT/MBR partition table data
	gptData, err := extractGptData(imageLoopback.DevicePath(), rawImageFile, outputDir, outputImageBase,
		imageUuid, compressionLevel, compressionLong)
	if err != nil {
		return fmt.Errorf("failed to extract GPT data:\n%w", err)
	}
	defer os.Remove(gptData.CompressedFilePath)

	partitionMetadataOutput, err := extractPartitions(imageLoopback.DevicePath(), outputDir, outputImageBase,
		"raw-zst", imageUuid, compressionLevel, compressionLong, partitionOriginalSizes)
	if err != nil {
		return err
	}
	for _, partition := range partitionMetadataOutput {
		defer os.Remove(path.Join(outputDir, partition.PartitionFilename))
	}

	err = buildCosiFile(outputDir, outputImageFile, partitionMetadataOutput, verityMetadata,
		partitionsLayout, imageUuidStr, osRelease, osPackages, cosiBootMetadata, gptData, compressionLong)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrCosiBuildFile, err)
	}

	if includeVhdFooter {
		err = padToMegabyte(outputImageFile)
		if err != nil {
			return fmt.Errorf("failed to pad image file to megabyte boundary:\n%w", err)
		}

		// Reame outputImageFile to have .raw extension
		tempOutputImageFile := outputImageFile + ".raw"
		err = os.Rename(outputImageFile, tempOutputImageFile)
		if err != nil {
			return fmt.Errorf("failed to rename image file:\n%w", err)
		}

		err = ConvertImageFile(tempOutputImageFile, outputImageFile, imagecustomizerapi.ImageFormatVhdTypeFixed)
		if err != nil {
			return fmt.Errorf("failed to append VHD footer to image:\n%w", err)
		}
	}

	logger.Log.Infof("Successfully converted to COSI: %s", outputImageFile)

	err = imageLoopback.CleanClose()
	if err != nil {
		return err
	}

	return nil
}

func buildCosiFile(sourceDir string, outputFile string, partitions []outputPartitionMetadata,
	verityMetadata []verityDeviceMetadata, partitionsLayout []fstabEntryPartNum,
	imageUuidStr string, osRelease string, osPackages []cosiapi.OsPackage, cosiBootMetadata *cosiapi.Bootloader,
	gptData *GptExtractedData, compressionLong int,
) error {
	// Pre-compute a map from partition UUID to index for quick lookup
	partUuidToIndex := make(map[string]int)
	for i, partition := range partitions {
		partUuidToIndex[partition.PartUuid] = i
	}

	// Pre-compute a set of verity hash UUIDs for quick lookup
	verityHashUuids := make(map[string]struct{})
	for _, verity := range verityMetadata {
		if verity.hashPartUuid == verity.dataPartUuid {
			// Inline verity.
			continue
		}

		verityHashUuids[verity.hashPartUuid] = struct{}{}
	}

	imageData := []ImageBuildData{}
	partitionImageFiles := make(map[int]cosiapi.ImageFile)
	for _, partition := range partitions {
		partitionPath := path.Join("images", partition.PartitionFilename)
		partitionSource := path.Join(sourceDir, partition.PartitionFilename)

		// Create and populate cosiapi.ImageFile for partition
		partitionImageFile := cosiapi.ImageFile{
			Path:             partitionPath,
			UncompressedSize: partition.UncompressedSize,
		}

		// Populate compressed size and checksum
		if err := populateImageFile(partitionSource, &partitionImageFile); err != nil {
			return fmt.Errorf("failed to populate partition metadata (partition=%d, source='%s'):\n%w",
				partition.PartitionNum, partitionSource, err)
		}

		partitionImageFiles[partition.PartitionNum] = partitionImageFile
	}

	// Build imageData only for mounted filesystems
	for _, partition := range partitions {
		// Skip verity hash partitions as their metadata will be assigned to the corresponding data partitions
		if _, isVerityHash := verityHashUuids[partition.PartUuid]; isVerityHash {
			continue
		}

		// Skip partitions that are unmounted or have no filesystem type for imageData
		entry, hasMount := sliceutils.FindValueFunc(partitionsLayout, func(entry fstabEntryPartNum) bool {
			return entry.PartUuid != "" && partition.PartUuid == entry.PartUuid
		})
		if !hasMount || entry.FstabEntry.Target == "" || partition.FileSystemType == "" {
			continue
		}

		metadataImage := cosiapi.FileSystem{
			Image:      partitionImageFiles[partition.PartitionNum],
			PartType:   partition.PartitionTypeUuid,
			MountPoint: entry.FstabEntry.Target,
			FsType:     partition.FileSystemType,
			FsUuid:     partition.Uuid,
		}

		imageDataEntry := ImageBuildData{
			Source:    path.Join(sourceDir, partition.PartitionFilename),
			Metadata:  &metadataImage,
			KnownInfo: partition,
		}

		// Add Verity metadata if the partition has a matching entry in verityMetadata
		for _, verity := range verityMetadata {
			if partition.PartUuid == verity.dataPartUuid {
				hashPartitionIndex, exists := partUuidToIndex[verity.hashPartUuid]
				if !exists {
					return fmt.Errorf("missing metadata for hash partition UUID:\n%s", verity.hashPartUuid)
				}

				hashOffset := (*uint64)(nil)
				if verity.formatSettings.hashOffsetBytes != 0 {
					hashOffset = ptrutils.PtrTo(verity.formatSettings.hashOffsetBytes)
				}

				hashPartition := partitions[hashPartitionIndex]
				metadataImage.Verity = &cosiapi.VerityConfig{
					Roothash:   verity.rootHash,
					Image:      partitionImageFiles[hashPartition.PartitionNum],
					HashOffset: hashOffset,
				}

				veritySourcePath := path.Join(sourceDir, hashPartition.PartitionFilename)
				imageDataEntry.VeritySource = veritySourcePath

				// If the verity device's root hash signature is stored on its own
				// dedicated partition (rather than embedded as a file in the image),
				// find it and attach its metadata too. If the signature is not
				// partition-backed (e.g. it is a file path), there is nothing to
				// attach here.
				sigPartition, found, err := resolveVeritySignaturePartition(verity.hashSignaturePath, partitions)
				if err != nil {
					return fmt.Errorf("failed to resolve verity signature partition:\n%w", err)
				}
				if found {
					sigPartitionImageFile, exists := partitionImageFiles[sigPartition.PartitionNum]
					if !exists {
						return fmt.Errorf("missing metadata for signature partition UUID:\n%s", sigPartition.PartUuid)
					}

					metadataImage.Verity.Signature = &sigPartitionImageFile
				}

				break
			}
		}

		imageData = append(imageData, imageDataEntry)
	}

	// Build GPT image file metadata
	gptImageFile := cosiapi.ImageFile{
		Path:             path.Join("images", filepath.Base(gptData.CompressedFilePath)),
		UncompressedSize: gptData.UncompressedSize,
	}
	err := populateImageFile(gptData.CompressedFilePath, &gptImageFile)
	if err != nil {
		return fmt.Errorf("failed to populate GPT image metadata:\n%w", err)
	}

	diskInfo, err := buildDiskMetadata(gptData, gptImageFile, partitionImageFiles)
	if err != nil {
		return fmt.Errorf("failed to build disk metadata:\n%w", err)
	}

	metadata := cosiapi.MetadataJson{
		Version:    "1.3",
		OsArch:     getArchitectureForCosi(),
		Id:         imageUuidStr,
		Disk:       diskInfo,
		Images:     make([]cosiapi.FileSystem, len(imageData)),
		OsRelease:  osRelease,
		OsPackages: osPackages,
		Bootloader: handleBootloaderMetadata(cosiBootMetadata),
		Compression: cosiapi.Compression{
			MaxWindowLog: compressionLong,
		},
	}

	// Copy updated metadata
	for i, data := range imageData {
		metadata.Images[i] = *data.Metadata
	}

	// Marshal metadata.json
	metadataJson, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrCosiMetadataMarshal, err)
	}

	// Create COSI file
	cosiFile, err := os.Create(outputFile)
	if err != nil {
		return fmt.Errorf("%w:\n%w", ErrCosiFileCreate, err)
	}
	defer cosiFile.Close()

	tw := tar.NewWriter(cosiFile)
	defer tw.Close()

	err = tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "cosi-marker",
		Size:     0,
		Mode:     0o400,
		Format:   tar.FormatUSTAR,
	})
	if err != nil {
		return fmt.Errorf("failed to write cosi-marker header:\n%w", err)
	}

	err = tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     CosiMetadataName,
		Size:     int64(len(metadataJson)),
		Mode:     0o400,
		Format:   tar.FormatPAX,
	})
	if err != nil {
		return fmt.Errorf("failed to write metadata.json header:\n%w", err)
	}
	_, err = tw.Write(metadataJson)
	if err != nil {
		return fmt.Errorf("failed to write metadata.json content:\n%w", err)
	}

	// Add GPT file to COSI (first image, after metadata.json)
	err = addFileToCosi(tw, gptData.CompressedFilePath, gptImageFile)
	if err != nil {
		return fmt.Errorf("failed to add GPT file to COSI:\n%w", err)
	}
	logger.Log.Infof("Added GPT file to COSI: %s", gptImageFile.Path)

	// Add all partition files to the tar
	for _, partition := range partitions {
		partitionSource := path.Join(sourceDir, partition.PartitionFilename)
		if err := addFileToCosi(tw, partitionSource, partitionImageFiles[partition.PartitionNum]); err != nil {
			return fmt.Errorf("failed to add partition %s to COSI:\n%w", partitionSource, err)
		}
	}

	if err = tw.Flush(); err != nil {
		return fmt.Errorf("failed to flush COSI tar writer:\n%w", err)
	}

	logger.Log.Infof("Finished building COSI: %s", outputFile)
	return nil
}

// resolveVeritySignaturePartition checks whether a verity device's root hash
// signature is stored on its own dedicated partition, rather than as a file
// embedded in the image (e.g. under /boot) or a `base64:`-encoded value
// embedded directly in the kernel command line.
//
// The signature path comes from the `root-hash-signature=<value>` systemd
// verity option. Unlike `systemd.verity_root_data=`/`_hash=` (which accept
// the familiar fstab-style UUID=/PARTUUID=/PARTLABEL= source syntax),
// systemd's veritysetup parser for `root-hash-signature=` (as of systemd
// v255) only accepts a `base64:`-prefixed inline value or an absolute path;
// a partition-backed signature is represented as one of the static
// `/dev/disk/by-uuid/<id>`, `/dev/disk/by-partuuid/<id>`, or
// `/dev/disk/by-partlabel/<id>` paths. Any other absolute path is assumed to
// be a plain signature file (e.g. embedded under /boot), and a `base64:`
// value is obviously not partition-backed either; both cases return
// the zero metadata value, false, and no error. A recognized partition path
// that cannot be resolved returns an error.
func resolveVeritySignaturePartition(signaturePath string, partitions []outputPartitionMetadata,
) (outputPartitionMetadata, bool, error) {
	idType, id, ok := parseVerityDiskByPath(signaturePath)
	if !ok {
		return outputPartitionMetadata{}, false, nil
	}

	for _, partition := range partitions {
		matches := false
		switch idType {
		case imagecustomizerapi.MountIdentifierTypeUuid:
			matches = partition.Uuid == id
		case imagecustomizerapi.MountIdentifierTypePartUuid:
			matches = partition.PartUuid == id
		case imagecustomizerapi.MountIdentifierTypePartLabel:
			matches = partition.PartLabel == id
		}

		if matches {
			return partition, true, nil
		}
	}

	return outputPartitionMetadata{}, false, fmt.Errorf("signature partition not found for path %q", signaturePath)
}

// parseVerityDiskByPath recognizes the static `/dev/disk/by-uuid/<id>`,
// `/dev/disk/by-partuuid/<id>`, and `/dev/disk/by-partlabel/<id>` path forms
// systemd's veritysetup parser actually accepts for a partition-backed
// `root-hash-signature=` (see resolveVeritySignaturePartition's doc comment
// for why this differs from the fstab-style UUID=/PARTUUID=/PARTLABEL=
// syntax used elsewhere). `by-partlabel` entries are unescaped using udev's
// standard escaping rules, since a label containing spaces or other
// non-trivial characters appears `\xHH`-escaped in the symlink name.
func parseVerityDiskByPath(path string) (imagecustomizerapi.MountIdentifierType, string, bool) {
	const (
		byUuidPrefix      = "/dev/disk/by-uuid/"
		byPartUuidPrefix  = "/dev/disk/by-partuuid/"
		byPartLabelPrefix = "/dev/disk/by-partlabel/"
	)

	switch {
	case strings.HasPrefix(path, byUuidPrefix):
		return imagecustomizerapi.MountIdentifierTypeUuid, path[len(byUuidPrefix):], true

	case strings.HasPrefix(path, byPartUuidPrefix):
		return imagecustomizerapi.MountIdentifierTypePartUuid, path[len(byPartUuidPrefix):], true

	case strings.HasPrefix(path, byPartLabelPrefix):
		return imagecustomizerapi.MountIdentifierTypePartLabel, unescapeUdevPath(path[len(byPartLabelPrefix):]), true

	default:
		return imagecustomizerapi.MountIdentifierTypeDefault, "", false
	}
}

// unescapeUdevPath reverses udev's `\xHH` hex-escaping of bytes that aren't
// safe to use verbatim in a symlink path (e.g. spaces become `\x20`), which
// systemd applies when constructing `/dev/disk/by-partlabel/<label>` names.
func unescapeUdevPath(escaped string) string {
	var sb strings.Builder
	for i := 0; i < len(escaped); i++ {
		if escaped[i] == '\\' && i+3 < len(escaped) && escaped[i+1] == 'x' {
			if b, err := strconv.ParseUint(escaped[i+2:i+4], 16, 8); err == nil {
				sb.WriteByte(byte(b))
				i += 3
				continue
			}
		}
		sb.WriteByte(escaped[i])
	}
	return sb.String()
}

func addFileToCosi(tw *tar.Writer, source string, image cosiapi.ImageFile) error {
	file, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("failed to open file :\n%w", err)
	}
	defer file.Close()

	err = tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     image.Path,
		Size:     int64(image.CompressedSize),
		Mode:     0o400,
		Format:   tar.FormatPAX,
	})
	if err != nil {
		return fmt.Errorf("failed to write tar header for file '%s':\n%w", image.Path, err)
	}

	_, err = io.Copy(tw, file)
	if err != nil {
		return fmt.Errorf("failed to write image '%s' to COSI:\n%w", image.Path, err)
	}

	return nil
}

func sha384sum(path string) (string, error) {
	sha384 := sha512.New384()
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	if _, err := io.Copy(sha384, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha384.Sum(nil)), nil
}

func populateImageFile(source string, imageFile *cosiapi.ImageFile) error {
	stat, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("failed to stat %s:\n%w", source, err)
	}
	if stat.IsDir() {
		return fmt.Errorf("%s is a directory", source)
	}
	imageFile.CompressedSize = uint64(stat.Size())

	sha384, err := sha384sum(source)
	if err != nil {
		return fmt.Errorf("failed to calculate sha384 of %s:\n%w", source, err)
	}
	imageFile.Sha384 = sha384

	return nil
}

func getArchitectureForCosi() string {
	if runtime.GOARCH == "amd64" {
		return "x86_64"
	}
	return runtime.GOARCH
}

func extractCosiBootMetadata(buildDirAbs string, imageConnection *imageconnection.ImageConnection,
	distroHandler DistroHandler, toolsChroot *safechroot.Chroot,
) (*cosiapi.Bootloader, error) {
	bootloaderType, err := distroHandler.DetectBootloaderType(imageConnection.Chroot(), toolsChroot)
	if err != nil {
		return nil, fmt.Errorf("failed to detect bootloader type:\n%w", err)
	}

	switch bootloaderType {
	case cosiapi.BootloaderTypeSystemdBoot:

		entries, err := collectSystemdBootEntriesForCosi(buildDirAbs, imageConnection, distroHandler)
		if err != nil {
			return nil, err
		}

		if len(entries) <= 0 {
			return nil, fmt.Errorf("systemd-boot detected, but no supported boot entries found")
		}

		return &cosiapi.Bootloader{
			Type:        cosiapi.BootloaderTypeSystemdBoot,
			SystemdBoot: &cosiapi.SystemDBoot{Entries: entries},
		}, nil

	case cosiapi.BootloaderTypeGrub:
		return &cosiapi.Bootloader{
			Type:        cosiapi.BootloaderTypeGrub,
			SystemdBoot: nil,
		}, nil

	default:
		return nil, fmt.Errorf("unsupported bootloader type")
	}
}

func collectSystemdBootEntriesForCosi(buildDirAbs string, imageConnection *imageconnection.ImageConnection,
	distroHandler DistroHandler,
) ([]cosiapi.SystemDBootEntry, error) {
	espConfigEntries, err := extractSystemdBootEntriesIfPresent(imageConnection.Chroot().RootDir(),
		distroHandler.GetEspDir())
	if err != nil {
		return nil, fmt.Errorf("failed to extract systemd-boot config entries from ESP:\n%w", err)
	}

	xbootldrConfigEntries, err := collectXbootldrSystemdBootEntriesForCosi(imageConnection)
	if err != nil {
		return nil, fmt.Errorf("failed to collect xbootldr systemd-boot config entries:\n%w", err)
	}

	ukiEntries, err := extractUkiEntriesIfPresent(imageConnection.Chroot().RootDir(), buildDirAbs, distroHandler)
	if err != nil {
		return nil, fmt.Errorf("failed to extract UKI standalone entries:\n%w", err)
	}

	allEntries := slices.Concat(espConfigEntries, xbootldrConfigEntries, ukiEntries)
	return allEntries, nil
}

func collectXbootldrSystemdBootEntriesForCosi(imageConnection *imageconnection.ImageConnection,
) ([]cosiapi.SystemDBootEntry, error) {
	partitions, err := diskutils.GetDiskPartitions(imageConnection.Loopback().DevicePath())
	if err != nil {
		return nil, err
	}

	xbootLdPartTypeUuid := imagecustomizerapi.PartitionTypeToUuid[imagecustomizerapi.PartitionTypeXbootldr]
	xbootldrPartInfo, foundXbootldr := sliceutils.FindValueFunc(partitions,
		func(partInfo diskutils.PartitionInfo) bool {
			return partInfo.PartitionTypeUuid == xbootLdPartTypeUuid
		})
	if !foundXbootldr {
		// No xbootldr partition found. So, not entries are available.
		return nil, nil
	}

	xbootLdrMountPoint, foundXbootLdrMountPoint := sliceutils.FindValueFunc(imageConnection.Chroot().GetMountPoints(),
		func(mountPoint *safechroot.MountPoint) bool {
			return xbootldrPartInfo.Path == mountPoint.GetSource()
		})
	if !foundXbootLdrMountPoint {
		return nil, fmt.Errorf("xbootldr partition is not mounted")
	}

	entries, err := extractSystemdBootEntriesIfPresent(imageConnection.Chroot().RootDir(),
		xbootLdrMountPoint.GetTarget())
	if err != nil {
		return nil, fmt.Errorf("failed to extract systemd-boot config entries from xbootldr:\n%w", err)
	}

	return entries, nil
}

func extractUkiEntriesIfPresent(chrootDir, buildDir string, distroHandler DistroHandler) ([]cosiapi.SystemDBootEntry, error) {
	espDir := filepath.Join(chrootDir, distroHandler.GetEspDir())

	cmdlines, err := extractKernelCmdlineFromUkiEfis(espDir, buildDir)
	if err != nil {
		return nil, fmt.Errorf("failed to extract kernel cmdline from UKI .efi files:\n%w", err)
	}

	var entries []cosiapi.SystemDBootEntry
	for kernelName, cmdline := range cmdlines {
		efiPath := filepath.Join("/", distroHandler.GetEspDir(), "EFI/Linux", fmt.Sprintf("%s.efi", kernelName))
		kernelVersion, err := getKernelVersion(kernelName)
		if err != nil {
			return nil, fmt.Errorf("invalid kernel name in UKI file (%s):\n%w", kernelName, err)
		}
		entries = append(entries, cosiapi.SystemDBootEntry{
			Type:    cosiapi.SystemDBootEntryTypeUKIStandalone,
			Path:    efiPath,
			Kernel:  kernelVersion,
			Cmdline: strings.TrimRight(cmdline, "\n"),
		})
	}
	return entries, nil
}

func extractSystemdBootEntriesIfPresent(chrootDir string, bootPartitionDir string) ([]cosiapi.SystemDBootEntry, error) {
	chrootEntryDir := filepath.Join("/", bootPartitionDir, blsLoaderEntriesDir)
	entryDir := filepath.Join(chrootDir, chrootEntryDir)

	exists, err := file.DirExists(entryDir)
	if err != nil {
		return nil, fmt.Errorf("failed while checking if systemd-boot entry dir '%s' exists:\n%w", entryDir, err)
	}
	if !exists {
		return nil, nil
	}

	entries, err := extractSystemdBootEntries(entryDir, chrootEntryDir)
	if err != nil {
		return nil, fmt.Errorf("failed to extract systemd-boot entries:\n%w", err)
	}

	return entries, nil
}

func extractSystemdBootEntries(entryDir string, chrootEntryDir string) ([]cosiapi.SystemDBootEntry, error) {
	files, err := os.ReadDir(entryDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read directory %s:\n%w", entryDir, err)
	}

	var entries []cosiapi.SystemDBootEntry

	for _, file := range files {
		entry, err := parseSystemdBootEntryFromFile(entryDir, chrootEntryDir, file)
		if err != nil {
			return nil, err
		}
		if entry != nil {
			entries = append(entries, *entry)
		}
	}

	return entries, nil
}

func parseSystemdBootEntryFromFile(entryDir string, chrootEntryDir string, file fs.DirEntry,
) (*cosiapi.SystemDBootEntry, error) {
	if file.IsDir() || !strings.HasSuffix(file.Name(), ".conf") {
		return nil, nil
	}

	absPath := filepath.Join(entryDir, file.Name())
	content, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s:\n%w", absPath, err)
	}

	entry := &cosiapi.SystemDBootEntry{
		Path: filepath.Join(chrootEntryDir, file.Name()),
	}

	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		// Handle line endings
		line = strings.TrimRight(line, "\r\n")

		// Ignore blank lines and comment lines (even with leading spaces/tabs)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		// Split key and value on first space/tab
		idx := strings.IndexAny(line, " \t")
		if idx == -1 {
			continue // No key-value separator
		}

		key := strings.TrimSpace(line[:idx])
		value := strings.Trim(line[idx:], " \t") // Remove leading and trailing spaces/tabs

		// Remove surrounding quotes from value, if any
		if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") && len(value) >= 2 {
			value = value[1 : len(value)-1]
		}

		switch key {
		case "options":
			if entry.Cmdline != "" {
				entry.Cmdline += " "
			}
			entry.Cmdline += value

		case "linux":
			if kernelVer, err := getKernelVersion(filepath.Base(value)); err == nil {
				entry.Kernel = kernelVer
			}

		case "uki":
			if kernelVer, err := getKernelVersion(filepath.Base(value)); err == nil {
				entry.Kernel = kernelVer
			}
			entry.Type = cosiapi.SystemDBootEntryTypeUKIConfig
		}
	}

	// Determine fallback type
	if entry.Type == "" {
		if strings.HasSuffix(entry.Kernel, ".efi") {
			entry.Type = cosiapi.SystemDBootEntryTypeUKIConfig
		} else {
			entry.Type = cosiapi.SystemDBootEntryTypeConfig
		}
	}

	return entry, nil
}

func handleBootloaderMetadata(bootloader *cosiapi.Bootloader) cosiapi.Bootloader {
	if bootloader == nil {
		return cosiapi.Bootloader{}
	}
	return *bootloader
}

func padToMegabyte(imageFile string) error {
	cosiFile, err := os.OpenFile(imageFile, os.O_WRONLY, fs.ModePerm)
	if err != nil {
		return fmt.Errorf("failed to open image file for appending VHD footer:\n%w", err)
	}
	defer cosiFile.Close()

	currentSize, err := cosiFile.Seek(0, io.SeekEnd)
	if err != nil {
		return fmt.Errorf("failed to get current size of image file:\n%w", err)
	}

	padSize := int64(1024*1024) - (currentSize % int64(1024*1024))
	if padSize != int64(1024*1024) {
		err = cosiFile.Truncate(currentSize + padSize)
		if err != nil {
			return fmt.Errorf("failed to pad image file to 1 MiB:\n%w", err)
		}
	}

	return nil
}

// detectBootloaderType reports which bootloader is installed in imageChroot by probing for the presence of any
// candidate package. The name of the detected package is also returned. toolsChroot has the same semantics as in
// DistroHandler.IsPackageInstalled.
func detectBootloaderType(distroHandler DistroHandler, imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot, grubEfiPackages, systemdBootPackages []string,
) (cosiapi.BootloaderType, string, error) {
	for _, pkg := range grubEfiPackages {
		logger.Log.Debugf("Checking if package (%s) is installed", pkg)
		installed, err := distroHandler.IsPackageInstalled(imageChroot, toolsChroot, pkg)
		if err != nil {
			return "", "", err
		}
		if installed {
			return cosiapi.BootloaderTypeGrub, pkg, nil
		}
	}
	pkg, err := isSystemdBootPackageInstalled(distroHandler, imageChroot, toolsChroot, systemdBootPackages)
	if err == nil {
		return cosiapi.BootloaderTypeSystemdBoot, pkg, nil
	}

	allPackages := slices.Concat(grubEfiPackages, systemdBootPackages)
	if len(allPackages) == 1 {
		return "", "", fmt.Errorf("unknown bootloader: package (%s) is not installed", allPackages[0])
	}
	return "", "", fmt.Errorf("unknown bootloader: none of the packages (%v) are installed", allPackages)
}
