// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package diskutils

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMountFlagsUnmarshalJSONSymfollow(t *testing.T) {
	for _, test := range []struct {
		options  string
		expected MountFlags
	}{
		{"nosymfollow", MountFlags(unix.MS_NOSYMFOLLOW)},
		{"rw,noexec,nodev,nosuid,nosymfollow", MountFlags(unix.MS_NOEXEC | unix.MS_NODEV | unix.MS_NOSUID | unix.MS_NOSYMFOLLOW)},
		{"nosymfollow,symfollow", 0},
		{"symfollow,nosymfollow", MountFlags(unix.MS_NOSYMFOLLOW)},
	} {
		t.Run(test.options, func(t *testing.T) {
			data, err := json.Marshal(test.options)
			require.NoError(t, err)
			var flags MountFlags
			err = json.Unmarshal(data, &flags)
			require.NoError(t, err)
			assert.Equal(t, test.expected, flags)
		})
	}
}

func TestReadFstabFileNosymfollow(t *testing.T) {
	const options = "defaults,umask=0077,noexec,nodev,nosuid,nosymfollow"
	const input = "UUID=C2C0-EECB /boot/efi vfat " + options + " 0 0\n"
	path := filepath.Join(t.TempDir(), "fstab")
	err := os.WriteFile(path, []byte(input), 0o600)
	require.NoError(t, err)

	entries, err := ReadFstabFile(path)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, options, entries[0].Options)
	assert.Equal(t, MountFlags(unix.MS_NOEXEC|unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOSYMFOLLOW), entries[0].VfsOptions)
	assert.Equal(t, "umask=0077", entries[0].FsOptions)

	outputPath := filepath.Join(t.TempDir(), "fstab")
	require.NoError(t, WriteFstabFile(entries, outputPath))
	output, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	assert.Equal(t, input, string(output))
}
