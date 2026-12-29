//go:build unix

package server

import (
	"errors"
	"syscall"
)

const fdPerPooledRepoBudget = 64 // 16 FSFS rev/pack FDs at <= 25% of RLIMIT_NOFILE

func isDescriptorExhaustion(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

func effectiveMaxPooledRepos() int {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil || lim.Cur == 0 {
		return maxTotalPooledRepos
	}
	if lim.Cur >= uint64(maxTotalPooledRepos*fdPerPooledRepoBudget) {
		return maxTotalPooledRepos
	}
	return int(lim.Cur / fdPerPooledRepoBudget)
}
