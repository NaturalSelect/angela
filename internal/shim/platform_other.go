//go:build !windows || !amd64

package shim

type platformLaunch struct{}

func capturePlatformLaunch() platformLaunch { return platformLaunch{} }
