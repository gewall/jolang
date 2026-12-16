package object

import (
	"context"
	"fmt"
	"io"

	"github.com/gewall/jolang/internal/block"
	"github.com/gewall/jolang/internal/meta"
)

// reader streams bytes [pos, end) of an object, loading one block at a time.
type reader struct {
	ctx    context.Context
	blocks blockStore
	obj    meta.Object
	pos    int64 // next offset to return
	end    int64 // exclusive

	idx        int   // index of the next block to consider
	blockStart int64 // object offset of blocks[idx]
	cur        []byte
}

func newReader(ctx context.Context, blocks blockStore, obj meta.Object, start, end int64) *reader {
	return &reader{ctx: ctx, blocks: blocks, obj: obj, pos: start, end: end}
}

func (r *reader) Read(p []byte) (int, error) {
	if r.pos >= r.end {
		return 0, io.EOF
	}
	if len(r.cur) == 0 {
		if err := r.load(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	r.pos += int64(n)
	return n, nil
}

// load points cur at the bytes of the block holding pos, up to end.
func (r *reader) load() error {
	if r.obj.Blocks == nil { // inline object
		r.cur = r.obj.Inline[r.pos:r.end]
		return nil
	}
	for r.idx < len(r.obj.Blocks) && r.blockStart+r.obj.Blocks[r.idx].Size <= r.pos {
		r.blockStart += r.obj.Blocks[r.idx].Size
		r.idx++
	}
	if r.idx >= len(r.obj.Blocks) {
		return fmt.Errorf("object %s/%s: blocks end before byte %d", r.obj.Bucket, r.obj.Key, r.pos)
	}
	ref := r.obj.Blocks[r.idx]
	data, err := r.blocks.Get(r.ctx, ref.Hash)
	if err != nil {
		return fmt.Errorf("object %s/%s: %w", r.obj.Bucket, r.obj.Key, err)
	}
	if int64(len(data)) != ref.Size {
		return fmt.Errorf("object %s/%s: block %s has %d bytes, want %d: %w",
			r.obj.Bucket, r.obj.Key, ref.Hash, len(data), ref.Size, block.ErrCorrupt)
	}
	from := r.pos - r.blockStart
	to := min(ref.Size, r.end-r.blockStart)
	r.cur = data[from:to]
	r.blockStart += ref.Size
	r.idx++
	return nil
}

// Close releases nothing: blocks are loaded on demand. It exists so the
// reader satisfies io.ReadCloser for HTTP handlers.
func (r *reader) Close() error { return nil }
