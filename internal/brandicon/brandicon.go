// Package brandicon draws the TRACE playback mark for the app and tray.
package brandicon

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"sync"

	"golang.org/x/image/vector"
)

// Design is the size the coordinates below are given in.
const Design = 1024

// downsampleCutoff is the threshold below which icons are downsampled from a
// cached 1024x1024 master via alpha-weighted box averaging.
const downsampleCutoff = 256

var (
	mint      = color.RGBA{R: 0x10, G: 0xde, B: 0xbe, A: 0xff}
	border    = color.RGBA{R: 0xd5, G: 0xdf, B: 0xe8, A: 255}
	teal      = color.RGBA{R: 0x04, G: 0xc5, B: 0xb7, A: 255}
	blue      = color.RGBA{R: 0x42, G: 0x4e, B: 0xe4, A: 255}
	coolWhite = color.RGBA{R: 0xf0, G: 0xf5, B: 0xfa, A: 255}
	white     = color.RGBA{R: 255, G: 255, B: 255, A: 255}
	amber     = color.RGBA{R: 0xf3, G: 0xa1, B: 0x15, A: 0xff}
	darkText  = color.RGBA{R: 0x20, G: 0x21, B: 0x24, A: 0xff}

	masterOnce [4]sync.Once
	masters    [4]*image.RGBA
)

// Options chooses what the mark carries besides the playback mark.
type Options struct {
	// Badge adds the amber "TEST" badge in the lower right corner
	// (isolated installer rehearsal).
	Badge bool
	// Activity adds an optional amber dot in the upper right corner, ringed in
	// the background color (tray icons keep Activity false so status is checked
	// proactively inside the app).
	Activity bool
}

func optionsIndex(o Options) int {
	i := 0
	if o.Badge {
		i += 2
	}
	if o.Activity {
		i++
	}
	return i
}

func masterFor(o Options) *image.RGBA {
	idx := optionsIndex(o)
	masterOnce[idx].Do(func() {
		masters[idx] = drawRaster(Design, o)
	})
	return masters[idx]
}

// Draw draws the mark at size x size pixels. Small target sizes (< 256) are
// downsampled from a cached 1024x1024 master via alpha-weighted box averaging.
func Draw(size int, o Options) *image.RGBA {
	if size <= 0 {
		return image.NewRGBA(image.Rect(0, 0, 0, 0))
	}
	if size < downsampleCutoff {
		src := downsampleAlphaBox(masterFor(o), size)
		dst := image.NewRGBA(image.Rect(0, 0, size, size))
		draw.Draw(dst, dst.Bounds(), src, image.Point{}, draw.Src)
		return dst
	}
	if size == Design {
		src := masterFor(o)
		dst := image.NewRGBA(src.Bounds())
		copy(dst.Pix, src.Pix)
		return dst
	}
	return drawRaster(size, o)
}

// PNG draws the mark at size x size pixels as a PNG.
func PNG(size int, o Options) ([]byte, error) {
	var buf bytes.Buffer
	var img image.Image
	if size > 0 && size < downsampleCutoff {
		img = downsampleAlphaBox(masterFor(o), size)
	} else {
		img = Draw(size, o)
	}
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func drawRaster(size int, o Options) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	p := painter{dst: img, size: size, f: float32(size) / Design}
	p.fill(tile(0), border)
	p.fillImage(tile(5), diagonalGradient(size, white, coolWhite))

	// One continuous gradient across the rounded play outline and its trail.
	p.fillImage(func(r *vector.Rasterizer, f float32) {
		r.MoveTo(313*f, 346*f)
		r.CubeTo(313*f, 242*f, 402*f, 193*f, 505*f, 235*f)
		r.CubeTo(606*f, 276*f, 740*f, 353*f, 799*f, 409*f)
		r.CubeTo(867*f, 474*f, 867*f, 550*f, 799*f, 615*f)
		r.CubeTo(740*f, 671*f, 606*f, 748*f, 505*f, 789*f)
		r.CubeTo(402*f, 831*f, 313*f, 782*f, 313*f, 678*f)
		r.CubeTo(313*f, 612*f, 413*f, 612*f, 413*f, 678*f)
		r.CubeTo(413*f, 700*f, 428*f, 713*f, 468*f, 697*f)
		r.CubeTo(552*f, 663*f, 675*f, 591*f, 729*f, 544*f)
		r.CubeTo(754*f, 522*f, 754*f, 502*f, 729*f, 480*f)
		r.CubeTo(675*f, 433*f, 552*f, 361*f, 468*f, 327*f)
		r.CubeTo(428*f, 311*f, 413*f, 324*f, 413*f, 346*f)
		r.CubeTo(413*f, 412*f, 313*f, 412*f, 313*f, 346*f)
		r.ClosePath()
		roundedRect(215, 462, 519, 562, 50)(r, f)
	}, diagonalGradient(size, teal, blue))
	if o.Badge {
		p.fill(roundedRect(560, 800, 960, 960, 52), amber)
		p.drawTestBadge()
	}
	if o.Activity {
		p.fill(circle(808, 216, 168), mint)
		p.fill(circle(808, 216, 124), amber)
	}
	return img
}

// downsampleAlphaBox downsamples a square RGBA master to size x size using
// alpha-weighted box averaging: rgb = round(sum(c*a)/sum(a)),
// alpha = round(sum(a)/count), preventing transparent outer pixels from
// darkening anti-aliased borders.
func downsampleAlphaBox(master *image.RGBA, size int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	if size <= 0 {
		return dst
	}
	b := master.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return dst
	}
	sx := float64(w) / float64(size)
	sy := float64(h) / float64(size)
	for y := range size {
		y0 := int(float64(y) * sy)
		y1 := max(int(float64(y+1)*sy), y0+1)
		y1 = min(y1, h)
		for x := range size {
			x0 := int(float64(x) * sx)
			x1 := max(int(float64(x+1)*sx), x0+1)
			x1 = min(x1, w)
			var sumR, sumG, sumB, sumA float64
			for yy := y0; yy < y1; yy++ {
				rowOff := (b.Min.Y+yy-master.Rect.Min.Y)*master.Stride + (b.Min.X+x0-master.Rect.Min.X)*4
				for xx := x0; xx < x1; xx++ {
					pa := master.Pix[rowOff+3]
					if pa == 0xff {
						sumR += float64(master.Pix[rowOff]) * 255
						sumG += float64(master.Pix[rowOff+1]) * 255
						sumB += float64(master.Pix[rowOff+2]) * 255
						sumA += 255
					} else if pa != 0 {
						c := color.NRGBAModel.Convert(color.RGBA{
							R: master.Pix[rowOff],
							G: master.Pix[rowOff+1],
							B: master.Pix[rowOff+2],
							A: pa,
						}).(color.NRGBA)
						fa := float64(c.A)
						sumR += float64(c.R) * fa
						sumG += float64(c.G) * fa
						sumB += float64(c.B) * fa
						sumA += fa
					}
					rowOff += 4
				}
			}
			if sumA == 0 {
				continue
			}
			count := float64((y1 - y0) * (x1 - x0))
			dst.SetNRGBA(x, y, color.NRGBA{
				R: uint8(math.Round(sumR / sumA)),
				G: uint8(math.Round(sumG / sumA)),
				B: uint8(math.Round(sumB / sumA)),
				A: uint8(math.Round(sumA / count)),
			})
		}
	}
	return dst
}

type painter struct {
	dst  *image.RGBA
	size int
	f    float32 // pixels per design unit
}

// shape adds a path to r, scaling design coordinates by f.
type shape func(r *vector.Rasterizer, f float32)

func (p painter) fill(s shape, c color.RGBA) {
	p.fillImage(s, image.NewUniform(c))
}

func (p painter) fillImage(s shape, src image.Image) {
	r := vector.NewRasterizer(p.size, p.size)
	s(r, p.f)
	r.Draw(p.dst, p.dst.Bounds(), src, image.Point{})
}

// Light falls from the upper left. Keep the ends of the ramp flat at the edges.
func diagonalGradient(size int, start, end color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			position := (0.3*float64(x) + 0.7*float64(y)) / float64(size)
			t := min(1.0, max(0.0, (position-0.17)/0.76))
			mix := func(a, b uint8) uint8 {
				return uint8(math.Round(float64(a)*(1-t) + float64(b)*t))
			}
			img.SetRGBA(x, y, color.RGBA{R: mix(start.R, end.R), G: mix(start.G, end.G), B: mix(start.B, end.B), A: 255})
		}
	}
	return img
}

// Scale the smooth corners about the center for the inset white face. The
// outer tile reaches each canvas edge at its midpoint, while the corners stay
// transparent. This keeps the installed icon optically full-size in the
// Windows shell while preserving a calm, rounded silhouette at small sizes.
func tile(inset float32) shape {
	return func(r *vector.Rasterizer, f float32) {
		left, top := inset*f, inset*f
		right, bottom := (Design-inset)*f, (Design-inset)*f
		radius := (Design - 2*inset) * 0.28 * f
		corner := radius * 0.756
		r.MoveTo(left+radius, top)
		r.LineTo(right-radius, top)
		r.CubeTo(right-radius+corner, top, right, top+radius-corner, right, top+radius)
		r.LineTo(right, bottom-radius)
		r.CubeTo(right, bottom-radius+corner, right-radius+corner, bottom, right-radius, bottom)
		r.LineTo(left+radius, bottom)
		r.CubeTo(left+radius-corner, bottom, left, bottom-radius+corner, left, bottom-radius)
		r.LineTo(left, top+radius)
		r.CubeTo(left, top+radius-corner, left+radius-corner, top, left+radius, top)
		r.ClosePath()
	}
}

// drawTestBadge labels the isolated installer rehearsal.
func (p painter) drawTestBadge() {
	for _, x := range []float32{610, 838} {
		p.fill(polygon(x, 839, x+68, 839, x+68, 857, x+44, 857, x+44, 925, x+24, 925, x+24, 857, x, 857), darkText)
	}
	p.fill(polygon(690, 839, 746, 839, 746, 857, 708, 857, 708, 873, 740, 873, 740, 891, 708, 891, 708, 907, 746, 907, 746, 925, 690, 925), darkText)
	p.fill(func(r *vector.Rasterizer, f float32) {
		r.MoveTo(824*f, 839*f)
		r.LineTo(784*f, 839*f)
		r.CubeTo(748*f, 839*f, 748*f, 891*f, 784*f, 891*f)
		r.LineTo(800*f, 891*f)
		r.CubeTo(811*f, 891*f, 811*f, 907*f, 800*f, 907*f)
		r.LineTo(760*f, 907*f)
		r.LineTo(760*f, 925*f)
		r.LineTo(800*f, 925*f)
		r.CubeTo(836*f, 925*f, 836*f, 873*f, 800*f, 873*f)
		r.LineTo(784*f, 873*f)
		r.CubeTo(773*f, 873*f, 773*f, 857*f, 784*f, 857*f)
		r.LineTo(824*f, 857*f)
		r.ClosePath()
	}, darkText)
}

const k = 0.5523 // cubic approximation of a quarter circle

func roundedRect(x0, y0, x1, y1, rad float32) shape {
	return func(r *vector.Rasterizer, f float32) {
		x0, y0, x1, y1, rad := x0*f, y0*f, x1*f, y1*f, rad*f
		r.MoveTo(x0+rad, y0)
		r.LineTo(x1-rad, y0)
		r.CubeTo(x1-rad+rad*k, y0, x1, y0+rad-rad*k, x1, y0+rad)
		r.LineTo(x1, y1-rad)
		r.CubeTo(x1, y1-rad+rad*k, x1-rad+rad*k, y1, x1-rad, y1)
		r.LineTo(x0+rad, y1)
		r.CubeTo(x0+rad-rad*k, y1, x0, y1-rad+rad*k, x0, y1-rad)
		r.LineTo(x0, y0+rad)
		r.CubeTo(x0, y0+rad-rad*k, x0+rad-rad*k, y0, x0+rad, y0)
		r.ClosePath()
	}
}

// circle is a circle around (cx, cy).
func circle(cx, cy, rad float32) shape {
	return roundedRect(cx-rad, cy-rad, cx+rad, cy+rad, rad)
}

// polygon joins x, y pairs with straight lines.
func polygon(xy ...float32) shape {
	return func(r *vector.Rasterizer, f float32) {
		r.MoveTo(xy[0]*f, xy[1]*f)
		for i := 2; i+1 < len(xy); i += 2 {
			r.LineTo(xy[i]*f, xy[i+1]*f)
		}
		r.ClosePath()
	}
}
