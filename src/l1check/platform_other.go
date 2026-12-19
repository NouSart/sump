//go:build !windows

package l1check

import "time"

func Supported() bool {
	return false
}

func Query(*Baseline) Result {
	return Result{
		Conclusion: ConclusionUnsupportedNoGuarantee,
		QueriedAt:  time.Now().UTC(),
	}
}
