// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"slices"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/cosiapi"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
)

var (
	// COSI-related errors
	ErrCosiUnknownBootloader = NewImageCustomizerError("COSI:UnknownBootloader", "unknown bootloader: none of the packages are installed")
)

// detectBootloaderType reports which bootloader is installed in imageChroot by probing for the presence of any
// candidate package. The name of the detected package is also returned. toolsChroot has the same semantics as in
// DistroHandler.IsPackageInstalled.
func detectBootloaderType(distroHandler DistroHandler, imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot, grubEfiPackages, systemdBootPackages []string,
) (cosiapi.BootloaderType, error) {
	grubInstalled, err := areAnyOfThesePackagesInstalled(distroHandler, imageChroot, toolsChroot, grubEfiPackages)
	if err != nil {
		return "", err
	}

	if grubInstalled {
		return cosiapi.BootloaderTypeGrub, nil
	}

	systemdBootInstalled, err := areAnyOfThesePackagesInstalled(distroHandler, imageChroot, toolsChroot,
		systemdBootPackages)
	if err != nil {
		return "", err
	}

	if systemdBootInstalled {
		return cosiapi.BootloaderTypeSystemdBoot, nil
	}

	allPackages := slices.Concat(grubEfiPackages, systemdBootPackages)
	return "", fmt.Errorf("%w (%v)", ErrCosiUnknownBootloader, allPackages)
}

func aclDetectBootloaderType(distroHandler DistroHandler, imageChroot safechroot.ChrootInterface,
	toolsChroot *safechroot.Chroot,
) (cosiapi.BootloaderType, error) {

	grubInstalled, err := areAnyOfThesePackagesInstalled(distroHandler, imageChroot, toolsChroot, grubEfiPackagesAzl3)
	if err != nil {
		return "", err
	}

	systemdBootInstalled, err := areAnyOfThesePackagesInstalled(distroHandler, imageChroot, toolsChroot,
		systemdBootPackagesAzl3)
	if err != nil {
		return "", err
	}

	efitreeloaderInstalled, err := areAnyOfThesePackagesInstalled(distroHandler, imageChroot, toolsChroot,
		[]string{"efitreeloader"})
	if err != nil {
		return "", err
	}

	mshvInstalled, err := areAnyOfThesePackagesInstalled(distroHandler, imageChroot, toolsChroot,
		[]string{"edk2-hvloader"})
	if err != nil {
		return "", err
	}

	switch {
	case systemdBootInstalled && efitreeloaderInstalled && mshvInstalled:
		return cosiapi.BootloaderTypeEfitreeloaderMshvSystemdBoot, nil

	case systemdBootInstalled:
		return cosiapi.BootloaderTypeSystemdBoot, nil

	case grubInstalled:
		return cosiapi.BootloaderTypeGrub, nil

	default:
		allPackages := slices.Concat(grubEfiPackagesAzl3, systemdBootPackagesAzl3, []string{"efitreeloader", "edk2-hvloader"})
		return "", fmt.Errorf("%w (%v)", ErrCosiUnknownBootloader, allPackages)
	}
}
