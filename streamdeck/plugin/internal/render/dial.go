package render

import (
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"os"
)

// Colour modes, matching lw.Mode*. Repeated here so render stays free of the
// wire package.
const (
	ModeWarmness = "warmness"
	ModePalette  = "palette"
	ModeSolid    = "solid"
)

// Warmness range Lightwave accepts, in Kelvin.
const (
	MinKelvin = 2000
	MaxKelvin = 6500
)

// StripW and StripH size the touch-strip pixmap: the whole 200x100 panel of
// layouts/dial.json at 2x. Stream Deck fits a pixmap into its slot as if it
// were square-ish, so a wide thin image loses its ends; drawing the full panel
// and leaving the text area transparent keeps every swatch on screen.
const StripW, StripH = 400, 200

// band is where the colours sit on the panel: full width under the text.
var band = image.Rect(24, 124, StripW-24, 180)

// KelvinRGB approximates a white at this colour temperature, using the same
// curve Lightwave sends to lamps that take RGB rather than Kelvin.
func KelvinRGB(k int) Swatch {
	if k < MinKelvin {
		k = MinKelvin
	}
	if k > MaxKelvin {
		k = MaxKelvin
	}
	t := float64(k) / 100
	var r, g, b float64
	if t <= 66 {
		r = 255
		g = 99.4708025861*math.Log(t) - 161.1195681661
		if t <= 19 {
			b = 0
		} else {
			b = 138.5177312231*math.Log(t-10) - 305.0447927307
		}
	} else {
		r = 329.698727446 * math.Pow(t-60, -0.1332047592)
		g = 288.1221695283 * math.Pow(t-60, -0.0755148492)
		b = 255
	}
	ch := func(v float64) int { return max(0, min(255, int(math.Round(v)))) }
	return Swatch{ch(r), ch(g), ch(b)}
}

// warmthAt maps a position across a strip to a temperature. Cool sits on the
// left and warm on the right, because turning a dial right makes it warmer.
func warmthAt(u float64) Swatch {
	return KelvinRGB(MaxKelvin - int(u*float64(MaxKelvin-MinKelvin)))
}

// kelvinPos is the inverse of warmthAt: where a temperature sits, 0..1.
func kelvinPos(k int) float64 {
	u := float64(MaxKelvin-k) / float64(MaxKelvin-MinKelvin)
	return math.Max(0, math.Min(1, u))
}

func rgba(s Swatch) color.RGBA { return color.RGBA{uint8(s.R), uint8(s.G), uint8(s.B), 255} }

// SwatchStrip renders a palette's colours as a touch-strip pixmap.
func swatchStrip(sw []Swatch) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	swatchBar(img, band, sw, 1)
	return encode(img)
}

// PaletteStrip renders a palette's colours with swatch lead outlined: the one
// colour a lamp that cannot show a whole palette takes from it. lead < 0
// outlines nothing, for a strip that shows them all.
func PaletteStrip(sw []Swatch, lead int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	swatchBar(img, band, sw, 1)
	if lead >= 0 && lead < len(sw) {
		w := float64(band.Dx()) / float64(len(sw))
		cell := image.Rect(band.Min.X+int(float64(lead)*w), band.Min.Y, band.Min.X+int(float64(lead+1)*w), band.Max.Y)
		outline(img, cell.Inset(-4), color.RGBA{0, 0, 0, 255})
		outline(img, cell.Inset(-2), ice)
	}
	return encode(img)
}

// SolidStrip renders the one colour every light shares.
func solidStrip(c Swatch) (string, error) {
	return SwatchStrip([]Swatch{c})
}

// WarmStrip renders the warmness range with a marker at the current setting.
func warmStrip(kelvin int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	warmBar(img, band, 1)
	marker(img, band.Min.X, band.Max.X, kelvinPos(kelvin), band.Min.Y-6, band.Max.Y+6)
	return encode(img)
}

// Front-light range, in Kelvin: narrower than the room whites.
const (
	MinFrontKelvin = 2700
	MaxFrontKelvin = 6500
)

// FrontStrip renders the front-light range with a marker at the current
// setting. Cool sits on the left, as on WarmStrip.
func frontStrip(kelvin int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	span := float64(MaxFrontKelvin - MinFrontKelvin)
	for x := band.Min.X; x < band.Max.X; x++ {
		u := float64(x-band.Min.X) / float64(band.Dx()-1)
		fillRect(img, x, band.Min.Y, 1, band.Dy(), rgba(KelvinRGB(MaxFrontKelvin-int(u*span))), 1)
	}
	u := math.Max(0, math.Min(1, float64(MaxFrontKelvin-kelvin)/span))
	marker(img, band.Min.X, band.Max.X, u, band.Min.Y-6, band.Max.Y+6)
	return encode(img)
}

// LevelStrip renders a 0-100 level as a bar filled from the left. A light that
// is off keeps its level, so live false draws the bar faint and without its
// cap: that is where the light will come back, not light in the room now.
func levelStrip(pct int, live bool) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	levelBar(img, band, pct, neon, magenta, live, true)
	return encode(img)
}

// levelBar fills r from the left up to pct, shading from lo to hi across the
// whole of r, over a dim track. cap marks the level with a bright bar.
func levelBar(img *image.RGBA, r image.Rectangle, pct int, lo, hi color.RGBA, live, cap bool) {
	pct = max(0, min(100, pct))
	a := 1.0
	if !live {
		a = 0.3
	}
	fillRect(img, r.Min.X, r.Min.Y, r.Dx(), r.Dy(), dim, 0.35)
	lit := r.Dx() * pct / 100
	for x := 0; x < lit; x++ {
		c := lerp(lo, hi, float64(x)/float64(max(1, r.Dx()-1)))
		fillRect(img, r.Min.X+x, r.Min.Y, 1, r.Dy(), c, a)
	}
	if live && cap {
		marker(img, r.Min.X, r.Max.X, float64(pct)/100, r.Min.Y-6, r.Max.Y+6)
	}
}

// LevelsStrip draws one row per light, each filled to that light's level, so
// the strip for the whole room is a stack and cannot be taken for one light's
// single bar. One light draws as LevelStrip does.
func levelsStrip(levels []int) (string, error) {
	n := len(levels)
	if n == 0 {
		return levelStrip(0, false)
	}
	if n == 1 {
		return levelStrip(levels[0], true)
	}
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	gap := 4
	if n > 5 {
		gap = 2
	}
	h := max(2, (band.Dy()-gap*(n-1))/n)
	y := band.Min.Y + (band.Dy()-(h*n+gap*(n-1)))/2
	for _, pct := range levels {
		levelBar(img, image.Rect(band.Min.X, y, band.Max.X, y+h), pct, neon, magenta, true, false)
		y += h + gap
	}
	return encode(img)
}

// FrontLevelStrip is a level bar in the front light's own white, so the front
// light's level cannot be taken for the whole bar's brightness.
func frontLevelStrip(pct, kelvin int, live bool) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	white := rgba(KelvinRGB(max(MinFrontKelvin, min(MaxFrontKelvin, kelvin))))
	levelBar(img, band, pct, lerp(bg, white, 0.45), white, live, true)
	return encode(img)
}

// PositionStrip marks place i of n along a dim track, for a list too long to
// draw item by item. i counts from 1; anything outside 1..n draws the bare
// track.
func positionStrip(i, n int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	positionBar(img, band, i, n)
	return encode(img)
}

func positionBar(img *image.RGBA, r image.Rectangle, i, n int) {
	fillRect(img, r.Min.X, r.Min.Y, r.Dx(), r.Dy(), dim, 0.35)
	if n > 0 && i >= 1 && i <= n {
		u := 0.5
		if n > 1 {
			u = float64(i-1) / float64(n-1)
		}
		lit := int(u * float64(r.Dx()-1))
		for x := 0; x <= lit; x++ {
			c := lerp(neon, magenta, float64(x)/float64(r.Dx()-1))
			fillRect(img, r.Min.X+x, r.Min.Y, 1, r.Dy(), c, 0.5)
		}
		marker(img, r.Min.X, r.Max.X, u, r.Min.Y-6, r.Max.Y+6)
	}
}

// sceneIcon is where SceneStrip puts a scene's picture: the right of the
// panel, beside the narrowed name of layouts/scene.json.
var sceneIcon = image.Rect(StripW-12-132, 56, StripW-12, 188)

// SceneStrip draws a scene's place in the list beside its icon. A nil icon
// leaves the track the full width.
func sceneStrip(icon image.Image, i, n int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	if icon == nil {
		positionBar(img, band, i, n)
		return encode(img)
	}
	positionBar(img, image.Rect(band.Min.X, band.Min.Y, sceneIcon.Min.X-20, band.Max.Y), i, n)
	draw.Draw(img, sceneIcon, shrink(icon, sceneIcon.Dx()), image.Point{}, draw.Over)
	return encode(img)
}

// LoadIcon reads a PNG from disk.
func LoadIcon(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return png.Decode(f)
}

// shrink scales src into a size-by-size square by averaging the source pixels
// under each output pixel, which keeps thin lines from breaking up the way
// nearest-neighbour sampling would.
func shrink(src image.Image, size int) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		y0 := b.Min.Y + y*b.Dy()/size
		y1 := max(b.Min.Y+(y+1)*b.Dy()/size, y0+1)
		for x := 0; x < size; x++ {
			x0 := b.Min.X + x*b.Dx()/size
			x1 := max(b.Min.X+(x+1)*b.Dx()/size, x0+1)
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r, g, bl, a = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca)
					n++
				}
			}
			// RGBA() is premultiplied, as image.RGBA stores it.
			out.SetRGBA(x, y, color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8), uint8(a / n >> 8)})
		}
	}
	return out
}

// ModeStrip shows the three modes side by side as small previews of what each
// looks like, with the current one lit and the others dimmed.
func modeStrip(mode string, sw []Swatch, kelvin int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, StripW, StripH))
	modePills(img, band, mode, sw, kelvin)
	return encode(img)
}

// WarmKey renders a palette key while Lightwave is in Warmness mode. Like the
// palette keys it shows where a press lands: the temperature it will set.
func warmKey(kelvin int, warmer bool) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, Size, Size))
	grid(img)
	drawArrow(img, warmer)
	kicker := "COOLER"
	if warmer {
		kicker = "WARMER"
	}
	drawText(img, kicker, (Size-textWidth(kicker, 1))/2, 8, 1, dim, 1.0)
	num := itoa(kelvin) + "K"
	nx := (Size - textWidth(num, 3)) / 2
	drawText(img, num, nx+1, 63, 3, color.RGBA{0, 0, 0, 255}, 0.7)
	drawText(img, num, nx, 62, 3, ice, 1.0)
	drawText(img, "WARMNESS", (Size-textWidth("WARMNESS", 1))/2, 94, 1, dim, 1.0)
	warmBar(img, image.Rect(8, 116, Size-8, 132), 1)
	marker(img, 8, Size-8, kelvinPos(kelvin), 112, 136)
	border(img)
	return encode(img)
}

// ModeKey renders the mode switch: the current mode's name and a preview of
// its colours, the three modes in order beneath with the current one lit, and
// the mode a press moves to.
func modeKey(mode, next string, sw []Swatch, kelvin int) (string, error) {
	img := image.NewRGBA(image.Rect(0, 0, Size, Size))
	grid(img)
	drawText(img, "MODE", (Size-textWidth("MODE", 1))/2, 8, 1, dim, 1.0)

	name := modeWord(mode)
	scale := 3
	if textWidth(name, scale) > Size-10 {
		scale = 2
	}
	nx := (Size - textWidth(name, scale)) / 2
	drawText(img, name, nx+1, 27, scale, color.RGBA{0, 0, 0, 255}, 0.7)
	drawText(img, name, nx, 26, scale, ice, 1.0)

	preview := image.Rect(8, 60, Size-8, 80)
	switch mode {
	case ModeWarmness:
		fillRect(img, preview.Min.X, preview.Min.Y, preview.Dx(), preview.Dy(), rgba(KelvinRGB(kelvin)), 1)
		label := itoa(kelvin) + "K"
		drawText(img, label, (Size-textWidth(label, 1))/2, 67, 1, color.RGBA{0, 0, 0, 255}, 0.8)
	case ModeSolid:
		if c, ok := centre(sw); ok {
			fillRect(img, preview.Min.X, preview.Min.Y, preview.Dx(), preview.Dy(), rgba(c), 1)
		}
	default:
		swatchBar(img, preview, sw, 1)
	}

	modePills(img, image.Rect(8, 92, Size-8, 106), mode, sw, kelvin)

	hint := "NEXT " + modeWord(next)
	drawText(img, hint, (Size-textWidth(hint, 1))/2, 122, 1, lerp(neon, magenta, 0.5), 1.0)
	border(img)
	return encode(img)
}

// modeWord is the short name a key has room for.
func modeWord(mode string) string {
	switch mode {
	case ModeWarmness:
		return "WARM"
	case ModePalette:
		return "PALETTE"
	case ModeSolid:
		return "SOLID"
	}
	return mode
}

func centre(sw []Swatch) (Swatch, bool) {
	if len(sw) == 0 {
		return Swatch{}, false
	}
	return sw[len(sw)/2], true
}

// modePills draws Warmness, Palette and Solid previews across r.
func modePills(img *image.RGBA, r image.Rectangle, mode string, sw []Swatch, kelvin int) {
	const gap = 6
	w := (r.Dx() - 2*gap) / 3
	for i, m := range []string{ModeWarmness, ModePalette, ModeSolid} {
		x0 := r.Min.X + i*(w+gap)
		cell := image.Rect(x0, r.Min.Y, x0+w, r.Max.Y)
		a := 0.28
		if m == mode {
			a = 1
		}
		switch m {
		case ModeWarmness:
			warmBar(img, cell, a)
		case ModePalette:
			swatchBar(img, cell, sw, a)
		case ModeSolid:
			if c, ok := centre(sw); ok {
				fillRect(img, cell.Min.X, cell.Min.Y, cell.Dx(), cell.Dy(), rgba(c), a)
			}
		}
		if m == mode {
			outline(img, cell.Inset(-2), ice)
		}
	}
}

// swatchBar paints colours side by side across r.
func swatchBar(img *image.RGBA, r image.Rectangle, sw []Swatch, a float64) {
	if len(sw) == 0 {
		fillRect(img, r.Min.X, r.Min.Y, r.Dx(), r.Dy(), dim, a)
		return
	}
	w := float64(r.Dx()) / float64(len(sw))
	for i, s := range sw {
		x0 := r.Min.X + int(float64(i)*w)
		x1 := r.Min.X + int(float64(i+1)*w)
		fillRect(img, x0, r.Min.Y, x1-x0, r.Dy(), rgba(s), a)
	}
}

// warmBar paints the cool-to-warm range across r.
func warmBar(img *image.RGBA, r image.Rectangle, a float64) {
	for x := r.Min.X; x < r.Max.X; x++ {
		c := rgba(warmthAt(float64(x-r.Min.X) / float64(max(1, r.Dx()-1))))
		fillRect(img, x, r.Min.Y, 1, r.Dy(), c, a)
	}
}

// marker draws a bright cap at fraction u between x0 and x1.
func marker(img *image.RGBA, x0, x1 int, u float64, y0, y1 int) {
	x := x0 + int(u*float64(x1-x0-1))
	fillRect(img, x-3, y0, 7, y1-y0, color.RGBA{0, 0, 0, 255}, 0.75)
	fillRect(img, x-1, y0+1, 3, y1-y0-2, ice, 1)
}

// outline draws a 2px frame just inside r.
func outline(img *image.RGBA, r image.Rectangle, col color.RGBA) {
	fillRect(img, r.Min.X, r.Min.Y, r.Dx(), 2, col, 1)
	fillRect(img, r.Min.X, r.Max.Y-2, r.Dx(), 2, col, 1)
	fillRect(img, r.Min.X, r.Min.Y, 2, r.Dy(), col, 1)
	fillRect(img, r.Max.X-2, r.Min.Y, 2, r.Dy(), col, 1)
}
