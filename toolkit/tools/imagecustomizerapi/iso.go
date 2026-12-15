// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerapi

import (
	"fmt"
	"path/filepath"
)

// Iso defines how the generated iso media should be configured.
type Iso struct {
	KernelCommandLine KernelCommandLine   `yaml:"kernelCommandLine" json:"kernelCommandLine,omitempty"`
	AdditionalFiles   AdditionalFileList  `yaml:"additionalFiles" json:"additionalFiles,omitempty"`
	InitramfsType     InitramfsImageType  `yaml:"initramfsType" json:"initramfsType,omitempty"`
	KdumpBootFiles    *KdumpBootFilesType `yaml:"kdumpBootFiles" json:"kdumpBootFiles,omitempty"`
	SaveBootFiles     []string            `yaml:"saveBootFiles" json:"saveBootFiles,omitempty"`
}

func (i *Iso) IsValid() error {
	err := i.KernelCommandLine.IsValid()
	if err != nil {
		return fmt.Errorf("invalid kernelCommandLine: %w", err)
	}

	if len(i.KernelCommandLine.Replace) > 0 {
		// Supporting this would require updating the format of saved-configs.yaml to handle hierarchical configs, which
		// is too much effort for now.
		return fmt.Errorf("invalid kernelCommandLine: 'replace' not supported for 'iso'")
	}

	err = i.AdditionalFiles.IsValid()
	if err != nil {
		return fmt.Errorf("invalid additionalFiles:\n%w", err)
	}

	err = i.InitramfsType.IsValid()
	if err != nil {
		return fmt.Errorf("invalid initramfs type:\n%w", err)
	}

	if i.KdumpBootFiles != nil {
		err = i.KdumpBootFiles.IsValid()
		if err != nil {
			return fmt.Errorf("invalid kdumpBootFiles:\n%w", err)
		}
	}

	for i, pattern := range i.SaveBootFiles {
		if err := isValidSaveBootFile(pattern); err != nil {
			return fmt.Errorf("invalid saveBootFiles item at index %d:\n%w", i, err)
		}
	}

	return nil
}

func isValidSaveBootFile(pattern string) error {
	if _, err := filepath.Match(pattern, ""); err != nil {
		return fmt.Errorf("invalid pattern (%q):\n%w", pattern, err)
	}

	return nil
}
