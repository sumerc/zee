//go:build !darwin

package update

import (
	"context"
	"fmt"
)

func Install(Release) (string, error) {
	return "", fmt.Errorf("in-app updates are currently supported only on macOS")
}

type Prepared struct{}

func releaseCachedMount(string) bool { return true }

func (*Prepared) Close()                   {}
func (*Prepared) Install() (string, error) { return Install(Release{}) }
func Prepare(context.Context, Release, func(int64, int64)) (*Prepared, error) {
	_, err := Install(Release{})
	return nil, err
}

func Restage(ctx context.Context, rel Release) (*Prepared, error) { return Prepare(ctx, rel, nil) }
