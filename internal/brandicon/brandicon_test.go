package brandicon

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func TestDrawTestBadgeCurveSinglePass(t *testing.T) {
	img := Draw(Design, Options{Badge: true})
	if got := img.RGBAAt(794, 864); got != amber {
		t.Fatalf("S interior (794,864) = %+v, want amber %+v", got, amber)
	}
	if got := img.RGBAAt(644, 882); got != darkText {
		t.Fatalf("T stem (644,882) = %+v, want darkText %+v", got, darkText)
	}
	if got := img.RGBAAt(800, 882); got != darkText {
		t.Fatalf("S center (800,882) = %+v, want darkText %+v", got, darkText)
	}

	// Every pixel around the S curve must be a single-pass linear blend
	// between amber (#f3a115) and darkText (#202124), with no double-AA seam.
	dr := float64(int(amber.R) - int(darkText.R))
	dg := float64(int(amber.G) - int(darkText.G))
	db := float64(int(amber.B) - int(darkText.B))
	sawEdge := false
	for y := 855; y <= 909; y++ {
		for x := 754; x <= 832; x++ {
			px := img.RGBAAt(x, y)
			if px.A != 0xff {
				t.Fatalf("pixel (%d,%d) alpha = %d, want 255", x, y, px.A)
			}
			if px != amber && px != darkText {
				sawEdge = true
			}
			frac := float64(int(px.R)-int(darkText.R)) / dr
			if frac < -0.02 || frac > 1.02 {
				t.Fatalf("pixel (%d,%d) = %+v outside single-pass [darkText, amber] range (frac=%.3f)", x, y, px, frac)
			}
			wantG := int(math.Round(float64(darkText.G) + frac*dg))
			wantB := int(math.Round(float64(darkText.B) + frac*db))
			if absInt(int(px.G)-wantG) > 2 || absInt(int(px.B)-wantB) > 2 {
				t.Fatalf("pixel (%d,%d) = %+v deviates from single-pass blend (want G=%d B=%d)", x, y, px, wantG, wantB)
			}
		}
	}
	if !sawEdge {
		t.Fatal("expected anti-aliased transition pixels along S curve boundary")
	}
}

func TestDownsampleAlphaBoxPreservesBorderColorAndTraySizes(t *testing.T) {
	// Synthetic 4x4 block: 8 pixels opaque mint, 8 pixels fully transparent.
	// Alpha-weighted box average must preserve straight RGB = mint and A = 128.
	master := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			master.SetRGBA(x, y, mint)
		}
	}
	down := downsampleAlphaBox(master, 1)
	got := down.NRGBAAt(0, 0)
	want := color.NRGBA{R: mint.R, G: mint.G, B: mint.B, A: 128}
	if got != want {
		t.Fatalf("synthetic half-transparent box average = %+v, want %+v", got, want)
	}

	for _, size := range []int{16, 20, 24, 32, 48, 64, 128} {
		raw, err := PNG(size, Options{Badge: true})
		if err != nil {
			t.Fatalf("PNG(%d): %v", size, err)
		}
		decoded, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode PNG(%d): %v", size, err)
		}
		if decoded.Bounds().Dx() != size || decoded.Bounds().Dy() != size {
			t.Fatalf("PNG(%d) bounds = %v", size, decoded.Bounds())
		}
		if _, _, _, a := decoded.At(0, 0).RGBA(); a != 0 {
			t.Fatalf("PNG(%d) outer corner (0,0) alpha = %d, want 0", size, a)
		}

		// A border pixel can span the white face and its rim. Compare the straight
		// RGB result with the premultiplied sums of its original sample area.
		src := masterFor(Options{Badge: true})
		checkedSemi := 0
		for y := range size {
			for x := range size {
				c := color.NRGBAModel.Convert(decoded.At(x, y)).(color.NRGBA)
				if c.A == 0 || c.A == 255 {
					continue
				}
				checkedSemi++
				var red, green, blue, alpha int
				for yy := y * Design / size; yy < (y+1)*Design/size; yy++ {
					for xx := x * Design / size; xx < (x+1)*Design/size; xx++ {
						px := src.RGBAAt(xx, yy)
						red += int(px.R)
						green += int(px.G)
						blue += int(px.B)
						alpha += int(px.A)
					}
				}
				if alpha == 0 {
					t.Fatalf("unexpected opacity at %d,%d", x, y)
				}
				straight := func(sum int) int { return (sum*255 + alpha/2) / alpha }
				if absInt(int(c.R)-straight(red)) > 1 || absInt(int(c.G)-straight(green)) > 1 || absInt(int(c.B)-straight(blue)) > 1 {
					t.Fatalf("PNG(%d) border pixel (%d,%d) has wrong straight RGB: %+v", size, x, y, c)
				}
			}
		}
		if checkedSemi == 0 {
			t.Fatalf("PNG(%d): expected semi-transparent anti-aliased border pixels", size)
		}
	}

	// Mutating a returned RGBA image must not corrupt cached masters or future draws.
	first := Draw(32, Options{})
	orig := first.RGBAAt(16, 16)
	first.SetRGBA(16, 16, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	second := Draw(32, Options{})
	if second.RGBAAt(16, 16) != orig {
		t.Fatalf("mutating Draw(32) leaked into subsequent call: got %+v, want %+v", second.RGBAAt(16, 16), orig)
	}
}

func TestTileMatchesWindowsFootprintAtSmallSizes(t *testing.T) {
	for _, tc := range []struct {
		size int
		want float64
	}{
		{size: 256, want: 0.95},
		{size: 16, want: 0.95},
	} {
		img := Draw(tc.size, Options{})
		visible := 0
		for y := 0; y < tc.size; y++ {
			for x := 0; x < tc.size; x++ {
				_, _, _, alpha := img.At(x, y).RGBA()
				if alpha >= 128*257 {
					visible++
				}
			}
		}
		coverage := float64(visible) / float64(tc.size*tc.size)
		if coverage < tc.want {
			t.Fatalf("Draw(%d) alpha>=128 coverage = %.3f, want at least %.3f", tc.size, coverage, tc.want)
		}
		for _, point := range [][2]int{{tc.size / 2, 0}, {tc.size - 1, tc.size / 2}, {tc.size / 2, tc.size - 1}, {0, tc.size / 2}} {
			_, _, _, alpha := img.At(point[0], point[1]).RGBA()
			if alpha < 128*257 {
				t.Fatalf("Draw(%d) edge midpoint (%d,%d) alpha = %d, want visible", tc.size, point[0], point[1], alpha/257)
			}
		}
	}
}

func TestCommittedAssetIconsMatchMaster(t *testing.T) {
	cases := []struct {
		file  string
		badge bool
	}{
		{file: filepath.Join("..", "..", "assets", "icon.png"), badge: false},
		{file: filepath.Join("..", "..", "assets", "icon-test.png"), badge: true},
	}
	for _, tc := range cases {
		onDisk, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		want, err := PNG(Design, Options{Badge: tc.badge})
		if err != nil {
			t.Fatalf("PNG(Design, badge=%v): %v", tc.badge, err)
		}
		if !bytes.Equal(onDisk, want) {
			t.Fatalf("%s is out of sync with brandicon.PNG(Design, Badge=%v); run go run ./tools/icons", tc.file, tc.badge)
		}
	}
}
