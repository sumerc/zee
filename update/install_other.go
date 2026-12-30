//go:build !darwin

package update

import (
	"context"
	"errors"
)

var errUnsupported = errors.New("in-app updates are currently supported only on macOS")

type Prepared struct{}

func releaseCachedMount(string) bool { return true }

func (*Prepared) Close()                   {}
func (*Prepared) Install() (string, error) { return "", errUnsupported }
func Prepare(context.Context, Release, func(int64, int64)) (*Prepared, error) {
	return nil, errUnsupported
}

func Restage(ctx context.Context, rel Release) (*Prepared, error) { return Prepare(ctx, rel, nil) }
