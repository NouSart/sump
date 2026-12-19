//go:build !windows

package server

import "testing"

const procWindowsNotApplicable = "不适用：Windows 专属的真实内核 Job Object / FILETIME 基线用例；POSIX 路径不提供该保证"

func TestWindowsSpawnBaselineCommittedWhileSuspended(t *testing.T) {
	t.Skip(procWindowsNotApplicable)
}

func TestWindowsSpawnNotResumedWhenBaselineCommitFails(t *testing.T) {
	t.Skip(procWindowsNotApplicable)
}
