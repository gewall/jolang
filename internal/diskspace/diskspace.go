// Package diskspace refuses writes before the data disk is completely full.
//
// A full disk is worse than a refused upload: deletes, garbage collection
// and metadata commits all need some room to work in, so without a reserve
// the server could not even free space.
package diskspace

import (
	"errors"
	"fmt"
)

// ErrLow means the free space is below the reserve.
var ErrLow = errors.New("not enough free disk space")

// Usage is the space of a file system, in bytes.
type Usage struct {
	Free  uint64 // available to this process
	Total uint64
}

// Guard checks the free space of the file system holding one directory.
type Guard struct {
	dir        string
	minPercent int
	usage      func(dir string) (Usage, error)
}

// NewGuard returns a Guard keeping minPercent of dir's file system free.
// Zero turns the check off.
func NewGuard(dir string, minPercent int) *Guard {
	return &Guard{dir: dir, minPercent: minPercent, usage: usage}
}

// Usage returns the current space.
func (g *Guard) Usage() (Usage, error) {
	u, err := g.usage(g.dir)
	if err != nil {
		return Usage{}, fmt.Errorf("free space of %s: %w", g.dir, err)
	}
	return u, nil
}

// Check returns ErrLow when less than the reserve is free.
func (g *Guard) Check() error {
	if g.minPercent <= 0 {
		return nil
	}
	u, err := g.Usage()
	if err != nil {
		return err
	}
	if float64(u.Free) < float64(u.Total)*float64(g.minPercent)/100 {
		return fmt.Errorf("%w: %d of %d bytes free, keeping %d%%", ErrLow, u.Free, u.Total, g.minPercent)
	}
	return nil
}
