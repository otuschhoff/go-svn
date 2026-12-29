//go:build unix && !linux

package servers

func supportsChildSubreaper() bool { return false }

func enableChildSubreaper() error { return nil }
