//go:build !windows

package library

func watchRoot(string) rootChanges { return nil }
