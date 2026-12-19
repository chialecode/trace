// Command icons draws the application icons of TRACE: assets/icon.png for
// the release channel (teal-to-blue playback mark on white) and assets/icon-test.png for
// test builds (the same mark with an amber "TEST" badge), both
// with internal/brandicon, which the tray icon is drawn with too. Both are
// 1024x1024 PNGs that MyGo turns into the icons of the executable, the
// installer and the uninstall entry.
//
//	go run ./tools/icons
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"trace.invalid/trace/internal/brandicon"
)

func main() {
	out := flag.String("out", "assets", "directory of icon.png and icon-test.png")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "icons:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	for name, badge := range map[string]bool{"icon.png": false, "icon-test.png": true} {
		data, err := brandicon.PNG(brandicon.Design, brandicon.Options{Badge: badge})
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(out, name), data, 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s (%d bytes)\n", filepath.Join(out, name), len(data))
	}
	return nil
}
