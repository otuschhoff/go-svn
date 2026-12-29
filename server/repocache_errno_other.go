//go:build !unix

package server

func isDescriptorExhaustion(_ error) bool {
	return false
}

func effectiveMaxPooledRepos() int {
	return maxTotalPooledRepos
}
