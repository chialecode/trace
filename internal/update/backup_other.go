//go:build !windows

package update

import "os"

func isReparseOrSymlink(_ string, st os.FileInfo) bool {
	return st != nil && st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
}
