// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/imagecustomizerapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/logger"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/ulikunitz/xz"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	ocifile "oras.land/oras-go/v2/content/file"
	"oras.land/oras-go/v2/registry/remote"
)

const ociSupportedFileExtensionsStr = "*.vhdx, *.vhd, *.qcow2, *.img, *.raw"

var OciSupportedFileExtensions = []string{".vhdx", ".vhd", ".qcow2", ".img", ".raw"}
var OciSupportedFileCompressionExtensions = []string{".xz"}

var (
	ErrOciDownloadMissingCacheDir  = NewImageCustomizerError("Oci:MissingImageCacheDir", "image cache directory (--image-cache-dir) must be provided to download images")
	ErrOciDownloadCreateCacheDir   = NewImageCustomizerError("Oci:CreateCacheDir", "failed to create image cache directory")
	ErrOciImageNotFound            = NewImageCustomizerError("Oci:ImageNotFound", "OCI image not found")
	ErrOciSignatureCheckFailed     = NewImageCustomizerError("Oci:SignatureCheckFailed", "OCI signature check failed")
	ErrOciOpenRepository           = NewImageCustomizerError("Oci:OpenRepository", "failed to open OCI repository")
	ErrOciImageDecompressionFailed = NewImageCustomizerError("Oci:ImageDecompressionFailed", "failed to decompress image file")
)

var (
	magicXz = []byte{0xFD, '7', 'z', 'X', 'Z', 0x00}
)

// downloadOciImage downloads an OCI image to the local cache directory.
// buildDir must exist and be a writable directory when a descriptor is not provided but signature check options are.
func downloadOciImage(ctx context.Context, ociImage imagecustomizerapi.OciImage, ociDescriptor *ociv1.Descriptor,
	buildDir string, imageCacheDir string, signatureCheckOptions *ociSignatureCheckOptions,
) (string, error) {
	logger.Log.Debugf("Downloading OCI image (%s)", ociImage.Uri)

	err := validateImageCacheDir(imageCacheDir)
	if err != nil {
		return "", err
	}

	remoteRepo, descriptor, err := openOciImage(ctx, ociImage, ociDescriptor, signatureCheckOptions, buildDir)
	if err != nil {
		return "", err
	}

	digestsDir := filepath.Join(imageCacheDir, "digests", string(descriptor.Digest.Algorithm()))
	decompressedImagesDir := filepath.Join(imageCacheDir, "decompressed", string(descriptor.Digest.Algorithm()))

	err = os.MkdirAll(digestsDir, os.ModePerm)
	if err != nil {
		return "", fmt.Errorf("%w (%s):\n%w", ErrOciDownloadCreateCacheDir, digestsDir, err)
	}

	digestDir := filepath.Join(digestsDir, string(descriptor.Digest.Encoded()))
	decompressedImageDir := filepath.Join(decompressedImagesDir, string(descriptor.Digest.Encoded()))

	// Check if image has already been downloaded.
	digestDirExists, err := file.PathExists(digestDir)
	if err != nil {
		return "", fmt.Errorf("failed to check if digest cache directory exists (%s):\n%w", digestDir, err)
	}

	if digestDirExists {
		logger.Log.Debugf("Using cached OCI image")
	} else {
		err = downloadOciToDirectory(ctx, remoteRepo, digestDir, descriptor)
		if err != nil {
			return "", err
		}
	}

	imageFilePath, err := findImageFileInDirectory(digestDir)
	if err != nil {
		return "", err
	}

	imageFilePath, err = decompressOciImageFileIfNeeded(imageFilePath, decompressedImageDir)
	if err != nil {
		return "", fmt.Errorf("%w:\n%w", ErrOciImageDecompressionFailed, err)
	}

	return imageFilePath, err
}

func validateImageCacheDir(imageCacheDir string) error {
	if imageCacheDir == "" {
		return ErrOciDownloadMissingCacheDir
	}

	// Note: os.MkdirAll will error if the path is not a directory.
	err := os.MkdirAll(imageCacheDir, os.ModePerm)
	if err != nil {
		return fmt.Errorf("%w (%s):\n%w", ErrOciDownloadCreateCacheDir, imageCacheDir, err)
	}

	return nil
}

// openOciImage opens the remote OCI repository and optionally resolves and verifies the OCI image artifact.
// buildDir must exist and be a writable directory when a descriptor is not provided but signature check options are.
func openOciImage(ctx context.Context, ociImage imagecustomizerapi.OciImage, ociDescriptor *ociv1.Descriptor,
	signatureCheckOptions *ociSignatureCheckOptions, buildDir string,
) (*remote.Repository, ociv1.Descriptor, error) {
	remoteRepo, err := remote.NewRepository(ociImage.Uri)
	if err != nil {
		return nil, ociv1.Descriptor{}, fmt.Errorf("%w (%s):\n%w", ErrOciOpenRepository, ociImage.Uri, err)
	}

	if ociDescriptor != nil {
		return remoteRepo, *ociDescriptor, nil
	}

	// remote.NewRepository() also parses the tag from the URL for us.
	tag := remoteRepo.Reference.Reference

	descriptor, err := resolveOciReference(ctx, ociImage, remoteRepo, tag)
	if err != nil {
		return nil, ociv1.Descriptor{}, fmt.Errorf("%w for OCI image %q (reference %q):\n%w", ErrOciImageNotFound, ociImage.Uri, tag, err)
	}

	if signatureCheckOptions != nil {
		err = checkNotationSignature(ctx, buildDir, remoteRepo, descriptor, *signatureCheckOptions)
		if err != nil {
			return nil, ociv1.Descriptor{}, fmt.Errorf("%w for OCI image %q (reference %q):\n%w", ErrOciSignatureCheckFailed, ociImage.Uri, tag, err)
		}
	}

	return remoteRepo, descriptor, nil
}

func resolveOciReference(ctx context.Context, ociImage imagecustomizerapi.OciImage, targetRepo oras.ReadOnlyTarget,
	tag string,
) (ociv1.Descriptor, error) {
	ociPlatform := (*ociv1.Platform)(nil)
	if ociImage.Platform != nil {
		ociPlatform = &ociv1.Platform{
			OS:           ociImage.Platform.OS,
			Architecture: ociImage.Platform.Architecture,
		}
	} else {
		descriptor, err := oras.Resolve(ctx, targetRepo, tag, oras.DefaultResolveOptions)
		if err != nil {
			return ociv1.Descriptor{}, fmt.Errorf("failed to retrieve OCI image artifact manifest:\n%w", err)
		}

		switch descriptor.MediaType {
		case ociv1.MediaTypeImageIndex:
			// OCI is a multi-arch manifest.
			// Default to current CPU architecture.
			ociPlatform = &ociv1.Platform{
				OS:           "linux",
				Architecture: runtime.GOARCH,
			}

		default:
			return descriptor, nil
		}
	}

	resolveOptions := oras.DefaultResolveOptions
	resolveOptions.TargetPlatform = ociPlatform

	descriptor, err := oras.Resolve(ctx, targetRepo, tag, resolveOptions)
	if err != nil {
		return ociv1.Descriptor{}, fmt.Errorf("failed to retrieve OCI image artifact manifest:\n%w", err)
	}

	return descriptor, nil
}

func downloadOciToDirectory(ctx context.Context, sourceRepo content.ReadOnlyStorage, destinationDir string,
	root ociv1.Descriptor,
) error {
	parentDir := filepath.Dir(destinationDir)
	dirName := filepath.Base(destinationDir)

	stagingDirPath, err := os.MkdirTemp(parentDir, dirName+".tmp")
	if err != nil {
		return fmt.Errorf("failed to create OCI download staging directory:\n%w", err)
	}
	defer os.RemoveAll(stagingDirPath)

	fs, err := ocifile.New(stagingDirPath)
	if err != nil {
		return fmt.Errorf("failed to initialize OCI download staging directory (%s):\n%w", stagingDirPath, err)
	}
	defer fs.Close()

	copyGraphOptions := oras.DefaultCopyGraphOptions
	copyGraphOptions.PreCopy = func(ctx context.Context, desc ociv1.Descriptor) error {
		title, hasTitle := desc.Annotations[ociv1.AnnotationTitle]
		if hasTitle {
			logger.Log.Debugf("Downloading OCI file (%s)", title)
		}

		return nil
	}

	err = oras.CopyGraph(ctx, sourceRepo, fs, root, copyGraphOptions)
	if err != nil {
		return fmt.Errorf("failed to stage OCI image artifact:\n%w", err)
	}

	err = fs.Close()
	if err != nil {
		return fmt.Errorf("failed to finalize OCI image download:\n%w", err)
	}

	err = os.Rename(stagingDirPath, destinationDir)
	if err != nil {
		return fmt.Errorf("failed to rename download directory (old='%s', new='%s):\n%w", stagingDirPath,
			destinationDir, err)
	}

	return nil
}

func findImageFileInDirectory(dirPath string) (string, error) {
	dirEntries, err := os.ReadDir(dirPath)
	if err != nil {
		return "", fmt.Errorf("failed to read OCI download directory:\n%w", err)
	}

	imageFilePaths := []string(nil)
	for _, dirEntry := range dirEntries {
		if dirEntry.IsDir() {
			continue
		}

		fileName := dirEntry.Name()
		fileExt := filepath.Ext(fileName)

		// Check for any compression file extensions.
		imageExt := fileExt
		if slices.Contains(OciSupportedFileCompressionExtensions, fileExt) {
			nameWithoutExt := fileName[:len(fileName)-len(fileExt)]
			imageExt = filepath.Ext(nameWithoutExt)
		}

		if slices.Contains(OciSupportedFileExtensions, imageExt) {
			imageFilePaths = append(imageFilePaths, filepath.Join(dirPath, dirEntry.Name()))
		}
	}

	if len(imageFilePaths) <= 0 {
		return "", fmt.Errorf("no image files (%s) found in OCI artifact", ociSupportedFileExtensionsStr)
	}

	if len(imageFilePaths) > 1 {
		err = fmt.Errorf("too many image files (%s) found in OCI artifact (count=%d)", ociSupportedFileExtensionsStr,
			len(imageFilePaths))
		return "", err
	}

	imageFilePath := imageFilePaths[0]
	return imageFilePath, nil
}

func decompressOciImageFileIfNeeded(imageFilePath string, decompressedImageDir string) (string, error) {
	imageFilePathExt := filepath.Ext(imageFilePath)
	hasCompressionExt := slices.Contains(OciSupportedFileCompressionExtensions, imageFilePathExt)
	if !hasCompressionExt {
		// Not a compressed file. So, use the image file as-is.
		return imageFilePath, nil
	}

	logger.Log.Debugf("Decompressing OCI image file (%s)", imageFilePath)

	pathWithoutExt := imageFilePath[:len(imageFilePath)-len(imageFilePathExt)]
	decompressedImageFileName := filepath.Base(pathWithoutExt)

	decompressedImageFilePath := filepath.Join(decompressedImageDir, decompressedImageFileName)
	exists, err := file.PathExists(decompressedImageFilePath)
	if err != nil {
		return "", err
	}

	if exists {
		// File is already decompressed. So, use it.
		logger.Log.Debugf("Using cached decompressed OCI image file")
		return decompressedImageFilePath, nil
	}

	parentDir := filepath.Dir(decompressedImageDir)
	err = os.MkdirAll(parentDir, os.ModePerm)
	if err != nil {
		return "", fmt.Errorf("failed to create decompression cache directory (%s):\n%w", parentDir, err)
	}

	dirName := filepath.Base(decompressedImageDir)

	// Create a staging directory for the decompression operation.
	stagingDirPath, err := os.MkdirTemp(parentDir, dirName+".tmp")
	if err != nil {
		return "", fmt.Errorf("failed to create decompression staging directory:\n%w", err)
	}
	defer os.RemoveAll(stagingDirPath)

	// Decompress the file.
	stagingImageFilePath := filepath.Join(stagingDirPath, decompressedImageFileName)
	err = decompressOciImageFile(imageFilePath, stagingImageFilePath)
	if err != nil {
		return "", err
	}

	// Move the result to its final location.
	err = os.Rename(stagingDirPath, decompressedImageDir)
	if err != nil {
		return "", fmt.Errorf("failed to rename decompress directory (old='%s', new='%s):\n%w", stagingDirPath,
			decompressedImageDir, err)
	}

	return decompressedImageFilePath, nil
}

func decompressOciImageFile(inputPath string, outputPath string) error {
	inputFile, err := os.Open(inputPath)
	if err != nil {
		return fmt.Errorf("failed to open compressed file (%s):\n%w", inputPath, err)
	}
	defer inputFile.Close()

	inputReader := bufio.NewReader(inputFile)

	maxMagicStrLen := max(len(magicXz))
	fileHeader, err := inputReader.Peek(maxMagicStrLen)
	if err != nil {
		return fmt.Errorf("failed to read compressed file header (%s):\n%w", inputPath, err)
	}

	var decompressedReader io.Reader
	switch {
	case bytes.Equal(fileHeader, magicXz):
		decompressedReader, err = xz.NewReader(inputReader)
		if err != nil {
			return fmt.Errorf("failed to open xz reader (%s):\n%w", inputPath, err)
		}

	default:
		return fmt.Errorf("unknown file compression format (%s)", inputPath)
	}

	outputFile, err := os.OpenFile(outputPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.ModePerm)
	if err != nil {
		return fmt.Errorf("failed to open decompression output file (%s):\n%w", outputPath, err)
	}
	defer outputFile.Close()

	_, err = io.Copy(outputFile, decompressedReader)
	if err != nil {
		return fmt.Errorf("failed to decompress file (input='%s', output='%s'):\n%w", inputPath, outputPath, err)
	}

	err = outputFile.Close()
	if err != nil {
		return fmt.Errorf("failed to close decompression output file (%s):\n%w", outputPath, err)
	}

	return nil
}
