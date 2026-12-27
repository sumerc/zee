//go:build !darwin

package update

import "fmt"

func Install(Release) (string, error) {
	return "", fmt.Errorf("in-app updates are currently supported only on macOS")
}

type Prepared struct{}

func (*Prepared) Close()                   {}
func (*Prepared) Install() (string, error) { return Install(Release{}) }
func Prepare(Release, func(int64, int64)) (*Prepared, error) {
	_, err := Install(Release{})
	return nil, err
}
