//go:build !linux

package servers

func supportsChildSubreaper() bool { return false }

func enableChildSubreaper() error { return nil }

func reapAdoptedProcess(int) {}
