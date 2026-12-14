//go:build !windows && !darwin

package usbeject

func platformBackend() backend { return nil }
