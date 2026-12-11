// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"errors"
	"slices"
	"testing"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/stretchr/testify/assert"
)

type mockBootloaderDistroHandler struct {
	DistroHandler
	isPackageInstalled func(safechroot.ChrootInterface, *safechroot.Chroot, string) (bool, error)
}

func (d *mockBootloaderDistroHandler) IsPackageInstalled(imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot, packageName string,
) (bool, error) {
	return d.isPackageInstalled(imageChroot, toolsChroot, packageName)
}

func TestDetectBootloaderType(t *testing.T) {
	packageError := errors.New("package query failed")
	tests := []struct {
		name              string
		installedPackages []string
		errorPackage      string
		wantType          cosiapi.BootloaderType
		expectedError     error
	}{
		{
			name:              "grub",
			installedPackages: []string{"grub"},
			wantType:          cosiapi.BootloaderTypeGrub,
		},
		{
			name:              "alternate grub package",
			installedPackages: []string{"grub-alternate"},
			wantType:          cosiapi.BootloaderTypeGrub,
		},
		{
			name:              "systemd-boot",
			installedPackages: []string{"systemd-boot"},
			wantType:          cosiapi.BootloaderTypeSystemdBoot,
		},
		{
			name:              "alternate systemd-boot package",
			installedPackages: []string{"systemd-boot-alternate"},
			wantType:          cosiapi.BootloaderTypeSystemdBoot,
		},
		{
			name:              "grub takes precedence over systemd-boot",
			installedPackages: []string{"grub", "systemd-boot"},
			wantType:          cosiapi.BootloaderTypeGrub,
		},
		{
			name:          "no bootloader",
			expectedError: ErrCosiUnknownBootloader,
		},
		{
			name:              "grub query error",
			installedPackages: []string{"systemd-boot"},
			errorPackage:      "grub-alternate",
			expectedError:     packageError,
		},
		{
			name:          "systemd-boot query error",
			errorPackage:  "systemd-boot-alternate",
			expectedError: packageError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &mockBootloaderDistroHandler{
				isPackageInstalled: func(image safechroot.ChrootInterface, tools *safechroot.Chroot,
					packageName string,
				) (bool, error) {
					if packageName == tt.errorPackage {
						return false, packageError
					}
					return slices.Contains(tt.installedPackages, packageName), nil
				},
			}

			bootloaderType, err := detectBootloaderType(handler, nil, nil,
				[]string{"grub", "grub-alternate"}, []string{"systemd-boot", "systemd-boot-alternate"})
			assert.Equal(t, tt.wantType, bootloaderType)
			switch {
			case tt.expectedError != nil:
				assert.ErrorIs(t, err, tt.expectedError)
			default:
				assert.NoError(t, err)
			}
		})
	}
}

func TestAclDetectBootloaderType(t *testing.T) {
	packageError := errors.New("package query failed")
	tests := []struct {
		name              string
		installedPackages []string
		errorPackage      string
		wantType          cosiapi.BootloaderType
		expectedError     error
	}{
		{
			name:              "grub",
			installedPackages: []string{grubEfiPackageAzl3},
			wantType:          cosiapi.BootloaderTypeGrub,
		},
		{
			name:              "alternate grub package",
			installedPackages: []string{grubEfiNoPrefixPackageAzl3},
			wantType:          cosiapi.BootloaderTypeGrub,
		},
		{
			name:              "systemd-boot",
			installedPackages: []string{systemdBootPackage},
			wantType:          cosiapi.BootloaderTypeSystemdBoot,
		},
		{
			name:              "systemd-boot takes precedence over grub",
			installedPackages: []string{grubEfiPackageAzl3, systemdBootPackage},
			wantType:          cosiapi.BootloaderTypeSystemdBoot,
		},
		{
			name:              "full mshv boot chain",
			installedPackages: []string{systemdBootPackage, "efitreeloader", "edk2-hvloader"},
			wantType:          cosiapi.BootloaderTypeEfitreeloaderMshvSystemdBoot,
		},
		{
			name:              "full mshv boot chain takes precedence over grub",
			installedPackages: []string{grubEfiPackageAzl3, systemdBootPackage, "efitreeloader", "edk2-hvloader"},
			wantType:          cosiapi.BootloaderTypeEfitreeloaderMshvSystemdBoot,
		},
		{
			name:              "mshv boot chain without efitreeloader",
			installedPackages: []string{systemdBootPackage, "edk2-hvloader"},
			wantType:          cosiapi.BootloaderTypeSystemdBoot,
		},
		{
			name:              "mshv boot chain without hvloader",
			installedPackages: []string{systemdBootPackage, "efitreeloader"},
			wantType:          cosiapi.BootloaderTypeSystemdBoot,
		},
		{
			name:              "mshv boot chain without systemd-boot",
			installedPackages: []string{"efitreeloader", "edk2-hvloader"},
			expectedError:     ErrCosiUnknownBootloader,
		},
		{
			name:              "grub with incomplete mshv boot chain",
			installedPackages: []string{grubEfiPackageAzl3, "efitreeloader", "edk2-hvloader"},
			wantType:          cosiapi.BootloaderTypeGrub,
		},
		{
			name:          "no bootloader",
			expectedError: ErrCosiUnknownBootloader,
		},
		{
			name:              "grub query error",
			installedPackages: []string{systemdBootPackage, "efitreeloader", "edk2-hvloader"},
			errorPackage:      grubEfiPackageAzl3,
			expectedError:     packageError,
		},
		{
			name:              "systemd-boot query error",
			installedPackages: []string{grubEfiPackageAzl3},
			errorPackage:      systemdBootPackage,
			expectedError:     packageError,
		},
		{
			name:              "efitreeloader query error",
			installedPackages: []string{systemdBootPackage},
			errorPackage:      "efitreeloader",
			expectedError:     packageError,
		},
		{
			name:              "hvloader query error",
			installedPackages: []string{systemdBootPackage, "efitreeloader"},
			errorPackage:      "edk2-hvloader",
			expectedError:     packageError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := &mockBootloaderDistroHandler{
				isPackageInstalled: func(image safechroot.ChrootInterface, tools *safechroot.Chroot,
					packageName string,
				) (bool, error) {
					if packageName == tt.errorPackage {
						return false, packageError
					}
					return slices.Contains(tt.installedPackages, packageName), nil
				},
			}

			bootloaderType, err := aclDetectBootloaderType(handler, nil, nil)
			assert.Equal(t, tt.wantType, bootloaderType)
			switch {
			case tt.expectedError != nil:
				assert.ErrorIs(t, err, tt.expectedError)
			default:
				assert.NoError(t, err)
			}
		})
	}
}
