// Package checksum implements the S3 additional checksums
// (x-amz-checksum-crc32, -crc32c, -crc64nvme, -sha1, -sha256).
package checksum

import (
	"crypto/sha1" // #nosec G505 -- an integrity checksum chosen by the client, not a security control.
	"crypto/sha256"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"strings"
)

// HeaderPrefix starts every checksum header and trailer name.
const HeaderPrefix = "x-amz-checksum-"

// crc64NVMETable is CRC-64/NVME (reflected polynomial 0x9a6c9329ac4bc9b5).
// Go's crc64 inverts the register before and after, which is exactly the
// NVME initial value and final XOR.
var crc64NVMETable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

var algorithms = map[string]func() hash.Hash{
	"crc32":     func() hash.Hash { return crc32.NewIEEE() },
	"crc32c":    func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"crc64nvme": func() hash.Hash { return crc64.New(crc64NVMETable) },
	"sha1":      sha1.New,
	"sha256":    sha256.New,
}

// New returns a hash for a checksum header or trailer name such as
// "x-amz-checksum-crc32" (any case). ok is false for unknown names.
func New(name string) (h hash.Hash, ok bool) {
	algo, found := strings.CutPrefix(strings.ToLower(name), HeaderPrefix)
	if !found {
		return nil, false
	}
	newHash, ok := algorithms[algo]
	if !ok {
		return nil, false
	}
	return newHash(), true
}

// IsValueHeader reports whether name carries a checksum value, as opposed to
// x-amz-checksum-type or x-amz-checksum-algorithm, which describe one.
func IsValueHeader(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, HeaderPrefix) &&
		lower != HeaderPrefix+"type" && lower != HeaderPrefix+"algorithm"
}
