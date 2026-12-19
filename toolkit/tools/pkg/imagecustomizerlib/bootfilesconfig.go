// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"fmt"
	"runtime"
)

const (
	osEspDir            = "/boot/efi"
	espBootloaderDir    = "EFI/BOOT"
	isoBootloaderDir    = "/efi/boot"
	ukiEfiStubDir       = "/usr/lib/systemd/boot/efi"
	blsLoaderEntriesDir = "loader/entries"

	bootx64Binary  = "bootx64.efi"
	bootAA64Binary = "bootaa64.efi"

	bootx64BinaryUppercase  = "BOOTX64.EFI"
	bootAA64BinaryUppercase = "BOOTAA64.EFI"

	fallbackX64Binary  = "fbx64.efi"
	fallbackAA64Binary = "fbaa64.efi"

	mockX64Binary  = "mmx64.efi"
	mockAA64Binary = "mmaa64.efi"

	shimX64Binary  = "shimx64.efi"
	shimAA64Binary = "shimaa64.efi"

	grubx64Binary  = "grubx64.efi"
	grubAA64Binary = "grubaa64.efi"

	ukiEfiStubx64Binary  = "linuxx64.efi.stub"
	ukiEfiStubAA64Binary = "linuxaa64.efi.stub"

	ukiAddonStubx64Binary  = "addonx64.efi.stub"
	ukiAddonStubAA64Binary = "addonaa64.efi.stub"

	// In vhd(x)/qcow/iso images, the kernel is named 'vmlinuz-<version>'.
	vmLinuzPrefix   = "vmlinuz-"
	initramfsPrefix = "initramfs-"  // AZL3, Fedora, etc.
	initrdPrefix    = "initrd.img-" // AZL2, Ubuntu, etc.
)

type BootFilesArchConfig struct {
	osEspPath                  string
	espBootBinaryPath          string
	espGrubBinaryPath          string
	espGrubNoPrefixBinaryPath  string
	isoBootBinaryPath          string
	isoGrubBinaryPath          string
	ukiEfiStubBinaryPath       string
	ukiAddonStubBinaryPath     string
	espExtraShimEfiPaths       []string
	espExtraBootloaderEfiPaths []string
	espExtraAddonsDirs         []string
}

// bootArchConfigFromMap looks up the current runtime architecture in the provided per-arch boot files config map.
func bootArchConfigFromMap(configByArch map[string]BootFilesArchConfig) (BootFilesArchConfig, error) {
	arch := runtime.GOARCH
	switch arch {
	case "amd64", "arm64":
		return configByArch[arch], nil
	default:
		return BootFilesArchConfig{}, fmt.Errorf("unsupported architecture: %s", arch)
	}
}
