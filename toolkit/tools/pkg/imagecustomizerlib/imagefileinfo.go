// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/shell"
)

var (
	// Image file info errors
	ErrImageFormatCheck  = NewImageCustomizerError("ImageInfo:FormatCheck", "failed to check image file's disk format")
	ErrQemuImgInfo       = NewImageCustomizerError("ImageInfo:QemuImgInfo", "failed to parse qemu-img info JSON")
	ErrImageExternalFile = NewImageCustomizerError("ImageInfo:ExternalFile", "image depends on an external file")
)

type ImageFileInfo struct {
	Format      string `json:"format"`
	VirtualSize int64  `json:"virtual-size"`
}

func GetImageFileInfo(inputImageFile string) (ImageFileInfo, error) {
	if err := checkQcow2Dependencies(inputImageFile); err != nil {
		return ImageFileInfo{}, fmt.Errorf("%w:\n%w", ErrImageFormatCheck, err)
	}

	stdout, _, err := shell.Execute("qemu-img", "info", "--output", "json", inputImageFile)
	if err != nil {
		return ImageFileInfo{}, fmt.Errorf("%w:\n%w", ErrImageFormatCheck, err)
	}

	return parseImageFileInfo(stdout)
}

func parseImageFileInfo(output string) (ImageFileInfo, error) {
	var metadata map[string]any
	if err := json.Unmarshal([]byte(output), &metadata); err != nil {
		return ImageFileInfo{}, fmt.Errorf("%w:\n%w", ErrQemuImgInfo, err)
	}
	if metadata == nil {
		return ImageFileInfo{}, fmt.Errorf("%w: missing image metadata", ErrQemuImgInfo)
	}
	if hasExternalFileDependency(metadata) {
		return ImageFileInfo{}, ErrImageExternalFile
	}
	if specific, present := metadata["format-specific"]; present {
		details, ok := specific.(map[string]any)
		if !ok {
			return ImageFileInfo{}, fmt.Errorf("%w: invalid format-specific metadata", ErrQemuImgInfo)
		}
		if data, present := details["data"]; present {
			if _, ok := data.(map[string]any); !ok {
				return ImageFileInfo{}, fmt.Errorf("%w: invalid format-specific data", ErrQemuImgInfo)
			}
		}
	}

	info := ImageFileInfo{}
	if err := json.Unmarshal([]byte(output), &info); err != nil {
		return ImageFileInfo{}, fmt.Errorf("%w:\n%w", ErrQemuImgInfo, err)
	}
	if info.Format == "" || metadata["virtual-size"] == nil {
		return ImageFileInfo{}, fmt.Errorf("%w: missing format or virtual size", ErrQemuImgInfo)
	}

	return info, nil
}

func hasExternalFileDependency(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			switch key {
			case "backing-filename", "full-backing-filename", "backing-filename-format", "backing-file", "data-file":
				return true
			}
			if hasExternalFileDependency(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if hasExternalFileDependency(child) {
				return true
			}
		}
	}
	return false
}

func checkQcow2Dependencies(path string) error {
	image, err := os.Open(path)
	if err != nil {
		return err
	}
	defer image.Close()

	var header [80]byte
	if _, err := io.ReadFull(image, header[:4]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			// Too short to be a QCOW2 image.
			return nil
		}
		return err
	}
	if string(header[:4]) != "QFI\xfb" {
		return nil
	}
	if _, err := io.ReadFull(image, header[4:16]); err != nil {
		return err
	}
	version := binary.BigEndian.Uint32(header[4:8])
	if version != 2 && version != 3 {
		return fmt.Errorf("unsupported qcow2 header version: %d", version)
	}
	if binary.BigEndian.Uint64(header[8:16]) != 0 {
		return ErrImageExternalFile
	}
	if version == 3 {
		if _, err := io.ReadFull(image, header[16:80]); err != nil {
			return err
		}
		if binary.BigEndian.Uint64(header[72:80])&(1<<2) != 0 {
			return ErrImageExternalFile
		}
	}
	return nil
}
