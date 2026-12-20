//go:build !windows

package spv2

func connGonePlatform(err error) bool { return false }
