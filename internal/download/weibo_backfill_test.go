package download

import (
	"context"
	"fmt"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func TestBackfillWeiboOSLargeCapsProbesAndAbortsAfterConsecutive404s(t *testing.T) {
	t.Parallel()
	origJPG := makeWatermarkTestJPEG(t, 40, 30, color.RGBA{R: 180, G: 90, B: 60, A: 255})

	var totalProbes atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		totalProbes.Add(1)
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Status:     "404 Not Found",
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})

	mgr, lib, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
	mgr.SetMediaTransportWrap(func(http.RoundTripper) http.RoundTripper { return rt })

	itemDir := filepath.Join(lib.CacheDir(), "weibo", "1000000001", "posts", "Qstorm001")
	imgDir := filepath.Join(itemDir, "images")
	if err := os.MkdirAll(imgDir, 0700); err != nil {
		t.Fatal(err)
	}

	var media []library.MediaFile
	var pages []library.NotePageRecord
	var overrides []WeiboBackfillSlotOverride
	for i := 1; i <= 6; i++ {
		rel := fmt.Sprintf("images/%02d.jpg", i)
		if err := os.WriteFile(filepath.Join(itemDir, rel), origJPG, 0600); err != nil {
			t.Fatal(err)
		}
		picID := fmt.Sprintf("pic000000000000000000%d", i)
		media = append(media, library.MediaFile{
			Role:   "image",
			Path:   rel,
			Bytes:  int64(len(origJPG)),
			Width:  40,
			Height: 30,
		})
		pages = append(pages, library.NotePageRecord{
			Index:   i,
			Kind:    "image",
			Image:   rel,
			MediaID: picID,
			Width:   40,
			Height:  30,
		})
		overrides = append(overrides, WeiboBackfillSlotOverride{
			DisplayIndex:     i,
			PicID:            picID,
			WatermarkFreeURL: fmt.Sprintf("https://wx3.sinaimg.cn/oslarge/%s.jpg", picID),
		})
	}
	if _, err := lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		Site:                 string(site.Weibo),
		Kind:                 "dynamic",
		ID:                   "weibo:dynamic:Qstorm001",
		RawID:                "Qstorm001",
		Status:               "complete",
		CacheStandardVersion: 1,
		Author:               library.ItemAuthor{Site: string(site.Weibo), UID: "1000000001", Name: "合成用户"},
		Media:                media,
		NotePages:            pages,
	}); err != nil {
		t.Fatalf("SaveItem: %v", err)
	}

	res, err := mgr.BackfillWeiboNoWMCompanions(
		context.Background(),
		"weibo:dynamic:Qstorm001",
		site.MediaTransportSpec{
			Site:           site.Weibo,
			AllowedDomains: []string{"sinaimg.cn"},
			UserAgent:      "Mozilla/5.0",
			Referer:        "https://weibo.com/",
		},
		overrides,
		nil,
	)
	if err != nil {
		t.Fatalf("BackfillWeiboNoWMCompanions: %v", err)
	}
	if res.AddedCompanions != 0 {
		t.Fatalf("AddedCompanions = %d, want 0", res.AddedCompanions)
	}
	if !res.StampedStandard {
		t.Fatal("expected item stamped as standard after capped 404 probe")
	}
	// Previously: 6 slots * 8 candidates = 48 sequential 404s.
	// Now: <=2 probes per slot AND abort after 3 consecutive 404 slots with 0 added -> <=6 probes total!
	if probes := totalProbes.Load(); probes > 6 {
		t.Fatalf("total /oslarge/ 404 probes = %d, want <= 6 (capped per-slot + batch abort)", probes)
	}
}
