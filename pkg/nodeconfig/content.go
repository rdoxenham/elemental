/*
Copyright © 2027 SUSE LLC
SPDX-License-Identifier: Apache-2.0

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

package nodeconfig

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"

	"github.com/coreos/ignition/v2/config/v3_5/types"
	"github.com/vincent-petithory/dataurl"

	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

// maxContentSize limits decompressed file contents, configurations are meant for small files.
const maxContentSize = 64 << 20

// decodeContents returns the contents of an Ignition resource: a data URL, optionally gzip
// compressed and verified against its hash. A nil source is an empty file.
func decodeContents(res types.Resource) ([]byte, error) {
	if res.Source == nil {
		return []byte{}, nil
	}

	url, err := dataurl.DecodeString(*res.Source)
	if err != nil {
		return nil, fmt.Errorf("decoding data URL: %w", err)
	}
	data := url.Data

	if res.Verification.Hash != nil {
		if err := verifyHash(data, *res.Verification.Hash); err != nil {
			return nil, err
		}
	}

	if res.Compression != nil && *res.Compression == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("decompressing contents: %w", err)
		}
		defer func() { _ = zr.Close() }()
		data, err = io.ReadAll(io.LimitReader(zr, maxContentSize+1))
		if err != nil {
			return nil, fmt.Errorf("decompressing contents: %w", err)
		}
		if len(data) > maxContentSize {
			return nil, fmt.Errorf("contents larger than %d bytes", maxContentSize)
		}
	}
	return data, nil
}

// verifyHash checks data against an Ignition hash ('sha512-<hex>' or 'sha256-<hex>').
func verifyHash(data []byte, spec string) error {
	algo, sum, ok := strings.Cut(spec, "-")
	if !ok {
		return fmt.Errorf("invalid verification hash '%s'", spec)
	}
	var h hash.Hash
	switch algo {
	case "sha512":
		h = sha512.New()
	case "sha256":
		h = sha256.New()
	default:
		return fmt.Errorf("unsupported verification hash '%s'", algo)
	}
	h.Write(data)
	if got := hex.EncodeToString(h.Sum(nil)); got != strings.ToLower(sum) {
		return fmt.Errorf("contents don't match the verification hash (%s)", spec)
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// idResolver resolves user and group names of the system.
type idResolver struct {
	fs vfs.FS
}

// uid returns the user ID of an Ignition node user, root by default.
func (r idResolver) uid(u types.NodeUser) (int, error) {
	if u.ID != nil {
		return *u.ID, nil
	}
	if u.Name == nil || *u.Name == "" {
		return 0, nil
	}
	return r.lookup("/etc/passwd", *u.Name)
}

// gid returns the group ID of an Ignition node group, root by default.
func (r idResolver) gid(g types.NodeGroup) (int, error) {
	if g.ID != nil {
		return *g.ID, nil
	}
	if g.Name == nil || *g.Name == "" {
		return 0, nil
	}
	return r.lookup("/etc/group", *g.Name)
}

// lookup finds the ID of the given name in a passwd or group formatted file.
func (r idResolver) lookup(file, name string) (int, error) {
	data, err := r.fs.ReadFile(file)
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", file, err)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) >= 3 && fields[0] == name {
			id, err := strconv.Atoi(fields[2])
			if err != nil {
				return 0, fmt.Errorf("invalid ID for '%s' in %s: %w", name, file, err)
			}
			return id, nil
		}
	}
	return 0, fmt.Errorf("'%s' not found in %s", name, file)
}
