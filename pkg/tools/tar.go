/*
Copyright 2025 The OpenSaola Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tools

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
)

type TarInfo struct {
	Name  string            `json:"file_name"`
	Files map[string][]byte `json:"file_data"`
}

func (t *TarInfo) ReadFile(name string) ([]byte, error) {
	for k, v := range t.Files {
		if strings.Contains(k, name) {
			return v, nil
		}
	}
	return nil, errors.New("file not found")
}

const (
	maxTarTotalBytes = 64 << 20
	maxTarFileCount  = 4096
)

func ReadTarInfo(data []byte) (*TarInfo, error) {
	info := new(TarInfo)
	info.Files = make(map[string][]byte)
	tr := tar.NewReader(bytes.NewBuffer(data))
	var totalBytes int64
	var fileCount int
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break // end of archive
		} else if err != nil {
			return nil, err
		}

		if hdr.Typeflag == tar.TypeReg {
			fileCount++
			if fileCount > maxTarFileCount {
				return nil, fmt.Errorf("tar archive exceeds max file count %d", maxTarFileCount)
			}
			remaining := maxTarTotalBytes - totalBytes
			if hdr.Size > remaining {
				return nil, fmt.Errorf("tar archive exceeds max total uncompressed size %d bytes", maxTarTotalBytes)
			}
			content, err := io.ReadAll(io.LimitReader(tr, remaining+1))
			if err != nil {
				return nil, err
			}
			if int64(len(content)) > remaining {
				return nil, fmt.Errorf("tar archive exceeds max total uncompressed size %d bytes", maxTarTotalBytes)
			}
			totalBytes += int64(len(content))
			dirs := strings.Split(hdr.Name, "/")
			name := strings.Join(dirs[1:], "/")

			info.Files[name] = content
		}
	}
	return info, nil
}
