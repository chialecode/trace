package companion

import (
	"testing"

	"github.com/chialecode/trace/internal/library"
)

func TestMapMusicPreservesMusicID(t *testing.T) {
	t.Parallel()
	if got := mapMusic(nil); got != nil {
		t.Fatalf("mapMusic(nil) = %+v, want nil", got)
	}
	got := mapMusic(&library.MusicInfo{
		ID:       "7388009991",
		Title:    "合成配乐标题",
		Author:   "合成音乐人",
		Duration: 42,
		File:     "music.mp3",
		Cover:    "music.jpg",
		Original: true,
	})
	if got == nil {
		t.Fatal("mapMusic returned nil")
	}
	if got.ID != "7388009991" || got.Title != "合成配乐标题" || got.Author != "合成音乐人" || got.Duration != 42 || got.File != "music.mp3" || !got.Original {
		t.Fatalf("unexpected MusicDTO: %+v", got)
	}
}
