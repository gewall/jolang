// Package block defines content-addressed blocks: the pieces object data is
// split into, each named by the BLAKE3 hash of its content.
package block

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"lukechampine.com/blake3"
)

// DefaultSize is the largest block object data is split into.
const DefaultSize = 1 << 20

// Errors returned by block stores.
var (
	ErrNotFound = errors.New("block not found")
	// ErrCorrupt means a block's content no longer matches its hash.
	ErrCorrupt = errors.New("block corrupt")
)

// Hash is the BLAKE3-256 hash of a block's content, and its name.
type Hash [32]byte

// Sum returns the hash of data.
func Sum(data []byte) Hash { return blake3.Sum256(data) }

// String returns the hash in lower-case hex.
func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// MarshalText encodes the hash as hex, so it reads well in JSON metadata.
func (h Hash) MarshalText() ([]byte, error) { return []byte(h.String()), nil }

// UnmarshalText decodes a hex hash.
func (h *Hash) UnmarshalText(b []byte) error {
	if len(b) != hex.EncodedLen(len(h)) {
		return fmt.Errorf("block hash must be %d hex characters, got %d", hex.EncodedLen(len(h)), len(b))
	}
	if _, err := hex.Decode(h[:], b); err != nil {
		return fmt.Errorf("block hash: %w", err)
	}
	return nil
}

// Info describes one stored block.
type Info struct {
	Hash     Hash
	Size     int64
	Modified time.Time
}

// Ref points at one block of an object.
type Ref struct {
	Hash Hash  `json:"h"`
	Size int64 `json:"s"`
}

// Store keeps blocks. Implementations must be safe for concurrent use.
type Store interface {
	// Put stores data under h. Storing a block that already exists is a
	// no-op. Put must not retain data after it returns.
	Put(ctx context.Context, h Hash, data []byte) error
	// Get returns the content of h, verified against h. It returns
	// ErrNotFound or an error wrapping ErrCorrupt.
	Get(ctx context.Context, h Hash) ([]byte, error)
}
