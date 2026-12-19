//go:build !windows

package tests

import "testing"

const shellCredNotApplicable = "不适用：Windows 专属的真实内核 Job Object 与 FILETIME L2 读数；POSIX 不提供 L1/L2 保证"

func TestShellCredibilityE02HardKillTreeAndGit(t *testing.T) {
	t.Skip(shellCredNotApplicable)
}

func TestShellCredibilityE01E03E09BaselineReadingsAndBits(t *testing.T) {
	t.Skip(shellCredNotApplicable)
}
