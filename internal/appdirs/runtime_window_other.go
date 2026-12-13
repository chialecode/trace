//go:build !windows

package appdirs

func isTransientRuntimeWindowRenameErr(error) bool {
	return false
}
