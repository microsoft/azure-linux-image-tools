// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package imagecustomizerlib

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestParseImageFileInfoDependencies(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		wantErr bool
	}{
		{"standalone qcow2", `{"format":"qcow2","virtual-size":1024}`, false},
		{"standalone raw", `{"format":"raw","virtual-size":1024}`, false},
		{"backing file", `{"format":"qcow2","virtual-size":1024,"backing-filename":"parent"}`, true},
		{"empty backing field", `{"format":"qcow2","virtual-size":1024,"backing-filename":""}`, true},
		{"full backing field", `{"format":"vhdx","virtual-size":1024,"full-backing-filename":"parent"}`, true},
		{"external data", `{"format":"qcow2","virtual-size":1024,"format-specific":{"type":"qcow2","data":{"data-file":"external"}}}`, true},
		{"missing format", `{"virtual-size":1024}`, true},
		{"missing size", `{"format":"raw"}`, true},
		{"unknown specific data", `{"format":"qcow2","virtual-size":1024,"format-specific":{"data":null}}`, true},
		{"invalid JSON", `{"format":`, true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			info, err := parseImageFileInfo(test.output)
			if (err != nil) != test.wantErr {
				t.Fatalf("parseImageFileInfo() error = %v, want error %t", err, test.wantErr)
			}
			if !test.wantErr && (info.Format == "" || info.VirtualSize != 1024) {
				t.Fatalf("parseImageFileInfo() = %+v, want a standalone image of size 1024", info)
			}
		})
	}
}

func TestCheckQcow2Dependencies(t *testing.T) {
	tests := []struct {
		name        string
		version     uint32
		backing     uint64
		features    uint64
		length      int
		otherFormat bool
		wantErr     bool
	}{
		{"standalone v2", 2, 0, 0, 72, false, false},
		{"standalone v3", 3, 0, 0, 104, false, false},
		{"v2 backing", 2, 1, 0, 72, false, true},
		{"v3 backing", 3, 1, 0, 104, false, true},
		{"v3 external data", 3, 0, 1 << 2, 104, false, true},
		{"short header", 2, 0, 0, 10, false, true},
		{"short v3 features", 3, 0, 0, 72, false, true},
		{"unknown version", 4, 0, 0, 104, false, true},
		{"other format", 0, 0, 0, 4, true, false},
		{"tiny file", 0, 0, 0, 2, true, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			header := make([]byte, test.length)
			if test.otherFormat {
				copy(header, []byte("raw!"))
			} else {
				copy(header, []byte{'Q', 'F', 'I', 0xfb})
			}
			if len(header) >= 8 {
				binary.BigEndian.PutUint32(header[4:8], test.version)
			}
			if len(header) >= 16 {
				binary.BigEndian.PutUint64(header[8:16], test.backing)
			}
			if len(header) >= 80 {
				binary.BigEndian.PutUint64(header[72:80], test.features)
			}

			path := filepath.Join(t.TempDir(), "image")
			if err := os.WriteFile(path, header, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := checkQcow2Dependencies(path); (err != nil) != test.wantErr {
				t.Fatalf("checkQcow2Dependencies() error = %v, want error %t", err, test.wantErr)
			}
		})
	}
}
