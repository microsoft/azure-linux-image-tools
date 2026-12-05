// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package testutils

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/file"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/imageconnection"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/safechroot"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/veritydevice"
	"github.com/microsoft/azure-linux-image-tools/toolkit/tools/internal/verityutils"
	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"
)

const (
	testImageRootDirName = "testimageroot"
)

type MountPoint struct {
	PartitionNum   int
	Path           string
	FileSystemType string
	Flags          uintptr
	Data           string
	Verity         *VerityMount
}

type VerityMount struct {
	HashPartitionNum int
	HashOffset       uint64
}

func GetImageFileType(filePath string) (string, error) {
	file, err := os.OpenFile(filePath, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return "", err
	}

	firstBytes := make([]byte, 512)
	firstBytesCount, err := file.Read(firstBytes)
	if err != nil {
		return "", err
	}

	lastBytes := make([]byte, 512)
	lastBytesCount, err := file.ReadAt(lastBytes, max(0, stat.Size()-512))
	if err != nil {
		return "", err
	}

	switch {
	case firstBytesCount >= 8 && bytes.Equal(firstBytes[:8], []byte("conectix")):
		return "vhd", nil

	case firstBytesCount >= 8 && bytes.Equal(firstBytes[:8], []byte("vhdxfile")):
		return "vhdx", nil

	case firstBytesCount >= 4 && bytes.Equal(firstBytes[:4], []byte{'Q', 'F', 'I', 0xfb}):
		return "qcow2", nil

	case isZstFile(firstBytes):
		return "zst", nil

	// Check for the MBR signature (which exists even on GPT formatted drives).
	case firstBytesCount >= 512 && bytes.Equal(firstBytes[510:512], []byte{0x55, 0xAA}):
		switch {
		case lastBytesCount >= 512 && bytes.Equal(lastBytes[:8], []byte("conectix")):
			return "vhd-fixed", nil

		default:
			return "raw", nil
		}

	default:
		return "", fmt.Errorf("unknown file type: %s", filePath)
	}
}

func isZstFile(firstBytes []byte) bool {
	if len(firstBytes) < 4 {
		return false
	}

	magicNumber := binary.LittleEndian.Uint32(firstBytes[:4])

	// 0xFD2FB528 is a zst frame.
	// 0x184D2A50-0x184D2A5F are skippable ztd frames.
	return magicNumber == 0xFD2FB528 || (magicNumber >= 0x184D2A50 && magicNumber <= 0x184D2A5F)
}

func GetDownloadedRpmsDir(t *testing.T, testutilsDir string, distro string, distroVersion string,
) string {
	if distro == "ubuntu" {
		t.Skip("test requires downloaded RPMs dir:\nRPMs dir not supported for Ubuntu yet")
	}

	downloadedRpmsDir := filepath.Join(testutilsDir, "testrpms/downloadedrpms", distro, distroVersion)
	if _, err := os.Stat(downloadedRpmsDir); os.IsNotExist(err) {
		t.Skipf("test requires downloaded RPMs dir: %s;\n"+
			"please run toolkit/tools/internal/testutils/testrpms/download-test-utils.sh -d %s -t %s",
			downloadedRpmsDir, distro, distroVersion)
	}

	return downloadedRpmsDir
}

func GetDownloadedToolsDir(t *testing.T, testutilsDir string, distro string, distroVersion string,
) string {
	if distro == "ubuntu" {
		t.Skip("test requires downloaded tools dir:\ntools dir not supported for Ubuntu yet")
	}

	toolsDirName := fmt.Sprintf("tools-%s-%s-dir", distro, distroVersion)
	toolsDirPath := filepath.Join(testutilsDir, "testrpms/build", toolsDirName)

	if _, err := os.Stat(toolsDirPath); os.IsNotExist(err) {
		t.Skipf("test requires downloaded tools dir: %s;\n"+
			"please run toolkit/tools/internal/testutils/testrpms/download-test-utils.sh -d %s -t %s",
			toolsDirPath, distro, distroVersion)
	}

	return toolsDirPath
}

func GetDownloadedRpmsRepoFile(t *testing.T, testutilsDir string, distro string, distroVersion string, withGpgKey bool,
) string {
	dir := GetDownloadedRpmsDir(t, testutilsDir, distro, distroVersion)

	suffix := "nokey"
	if withGpgKey {
		suffix = "withkey"
	}

	repoFile := filepath.Join(dir, "../../", fmt.Sprintf("rpms-%s-%s-%s.repo", distro, distroVersion, suffix))
	return repoFile
}

func CheckSkipForCustomizeImageRequirements(t *testing.T) {
	if testing.Short() {
		t.Skip("Short mode enabled")
	}

	if os.Geteuid() != 0 {
		t.Skip("Test must be run as root because it uses a chroot")
	}

	qemuimgExists, err := file.CommandExists("qemu-img")
	assert.NoError(t, err)
	if !qemuimgExists {
		t.Skip("The 'qemu-img' command is not available")
	}
}

func ConnectToImage(buildDir string, imageFilePath string, includeDefaultMounts bool, mounts []MountPoint,
) (*imageconnection.ImageConnection, error) {
	ok := false
	imageConnection := imageconnection.NewImageConnection()
	defer func() {
		if !ok {
			imageConnection.Close()
		}
	}()

	err := imageConnection.ConnectLoopback(imageFilePath)
	if err != nil {
		return nil, err
	}

	rootDir := filepath.Join(buildDir, testImageRootDirName)

	mountPoints := []*safechroot.MountPoint(nil)
	for _, mount := range mounts {
		devPath := PartitionDevPath(imageConnection, mount.PartitionNum)

		hashDevPath := ""
		if mount.Verity != nil {
			hashDevPath = PartitionDevPath(imageConnection, mount.Verity.HashPartitionNum)
		}

		mountPoint, verityDevice, err := createChrootMountPoint(mount, devPath, hashDevPath)
		if err != nil {
			return nil, err
		}

		if verityDevice != nil {
			imageConnection.AddOwnedResource(verityDevice)
		}
		mountPoints = append(mountPoints, mountPoint)
	}

	err = imageConnection.ConnectChroot(rootDir, false, []string{}, mountPoints, includeDefaultMounts)
	if err != nil {
		return nil, err
	}

	ok = true
	return imageConnection, nil
}

func createChrootMountPoint(mount MountPoint, devPath string, hashDevPath string,
) (*safechroot.MountPoint, *veritydevice.VerityDevice, error) {
	ok := false

	flags := mount.Flags

	verityDevice := (*veritydevice.VerityDevice)(nil)
	if mount.Verity != nil {
		// In a production environment, the root hash should come from an external source (e.g. the kernel cmdline).
		// But for tests, reading the root hash from the hash tree allows all the partitions to be mounted up front
		// in a single go.
		_, hash, err := verityutils.ReadVeritySuperblock(hashDevPath, mount.Verity.HashOffset)
		if err != nil {
			return nil, nil, err
		}

		devName, err := genDevMapperName("ic-test-")
		if err != nil {
			return nil, nil, err
		}

		verityDevice, err = veritydevice.OpenVerityDevice(devName, devPath, hashDevPath, mount.Verity.HashOffset,
			hash)
		if err != nil {
			return nil, nil, err
		}
		defer func() {
			if !ok {
				verityDevice.Close()
			}
		}()

		devPath = verityDevice.Path()

		flags |= unix.MS_RDONLY
	}

	var mountPoint *safechroot.MountPoint
	if mount.Path == "/" {
		mountPoint = safechroot.NewPreDefaultsMountPoint(devPath, mount.Path, mount.FileSystemType, flags,
			mount.Data)
	} else {
		mountPoint = safechroot.NewMountPoint(devPath, mount.Path, mount.FileSystemType, flags, mount.Data)
	}

	ok = true
	return mountPoint, verityDevice, nil
}

func PartitionDevPath(imageConnection *imageconnection.ImageConnection, partitionNum int) string {
	devPath := fmt.Sprintf("%sp%d", imageConnection.Loopback().DevicePath(), partitionNum)
	return devPath
}

func genDevMapperName(namePrefix string) (string, error) {
	for i := 0; i < 10; i++ {
		name := namePrefix + rand.Text()[:4]
		path := "/dev/mapper/" + name
		exists, err := file.PathExists(path)
		if err != nil {
			return "", err
		}

		if !exists {
			return name, nil
		}
	}

	return "", fmt.Errorf("failed to find unused /dev/mapper path")
}
