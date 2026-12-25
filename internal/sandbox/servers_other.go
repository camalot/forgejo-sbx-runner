//go:build !windows

package sandbox

import "context"

type noReaper struct{}

func newOSReaper() ServerReaper { return noReaper{} }

func (noReaper) Servers(context.Context) ([]int, error) { return nil, nil }
func (noReaper) Kill(context.Context, int) error        { return nil }
