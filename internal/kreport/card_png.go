package kreport

import (
	"bytes"
	"cmp"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// The site's fonts (SIL OFL 1.1, licences next to them in assets/), so the
// PNG looks the same on every machine with nothing installed.
var (
	//go:embed assets/Inter-Regular.ttf
	cardFontBody []byte
	//go:embed assets/Inter-Medium.ttf
	cardFontMedium []byte
	//go:embed assets/InterDisplay-Medium.ttf
	cardFontDisplay []byte
	//go:embed assets/JetBrainsMono-Regular.ttf
	cardFontMono []byte
)

// renderDiffCardPNG rasterises the same layout renderDiffCard writes as SVG.
func renderDiffCardPNG(d *DiffJSON) ([]byte, error) {
	_, shapes := cardLayout(d)
	fonts, err := loadCardFonts()
	if err != nil {
		return nil, err
	}
	img := image.NewRGBA(image.Rect(0, 0, cardW, cardH))
	for _, sh := range shapes {
		switch sh.kind {
		case shapeRect:
			fillPolys(img, [][][2]float64{roundRect(sh.x, sh.y, sh.w, sh.h, sh.r)}, hexColor(sh.fill), false)
		case shapeLogo:
			drawLogo(img, sh)
		case shapeText:
			drawCardText(img, fonts, sh)
		}
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func hexColor(s string) color.RGBA {
	s = strings.TrimPrefix(s, "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	v, _ := strconv.ParseUint(s, 16, 32)
	return color.RGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255}
}

// fillPolys fills closed polygons with antialiasing: 16 sub-scanlines per
// pixel row and exact horizontal coverage, using the even-odd or nonzero
// winding rule. The card's background is opaque, so blending is plain
// source-over on opaque pixels.
func fillPolys(img *image.RGBA, polys [][][2]float64, c color.RGBA, evenOdd bool) {
	type edge struct {
		x0, y0, x1, y1 float64
		dir            int
	}
	var edges []edge
	minX, minY, maxX, maxY := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, p := range polys {
		for i := range p {
			a, b := p[i], p[(i+1)%len(p)]
			minX, maxX = math.Min(minX, a[0]), math.Max(maxX, a[0])
			minY, maxY = math.Min(minY, a[1]), math.Max(maxY, a[1])
			if a[1] == b[1] {
				continue
			}
			dir := 1
			if a[1] > b[1] {
				a, b, dir = b, a, -1
			}
			edges = append(edges, edge{a[0], a[1], b[0], b[1], dir})
		}
	}
	bounds := img.Bounds()
	x0, x1 := max(int(math.Floor(minX)), bounds.Min.X), min(int(math.Ceil(maxX))+1, bounds.Max.X)
	y0, y1 := max(int(math.Floor(minY)), bounds.Min.Y), min(int(math.Ceil(maxY))+1, bounds.Max.Y)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	rows := make([][]int, y1-y0)
	for i, e := range edges {
		for y := max(int(e.y0), y0); y < min(int(math.Ceil(e.y1)), y1); y++ {
			rows[y-y0] = append(rows[y-y0], i)
		}
	}
	const sub = 16
	cov := make([]float64, x1-x0+1)
	type cross struct {
		x   float64
		dir int
	}
	var xs []cross
	for py := y0; py < y1; py++ {
		if len(rows[py-y0]) == 0 {
			continue
		}
		clear(cov)
		for s := 0; s < sub; s++ {
			sy := float64(py) + (float64(s)+0.5)/sub
			xs = xs[:0]
			for _, i := range rows[py-y0] {
				e := edges[i]
				if sy >= e.y0 && sy < e.y1 {
					xs = append(xs, cross{e.x0 + (sy-e.y0)*(e.x1-e.x0)/(e.y1-e.y0), e.dir})
				}
			}
			slices.SortFunc(xs, func(a, b cross) int { return cmp.Compare(a.x, b.x) })
			wind, start := 0, 0.0
			for _, x := range xs {
				was := inside(wind, evenOdd)
				wind += x.dir
				if now := inside(wind, evenOdd); now && !was {
					start = x.x
				} else if !now && was {
					addSpan(cov, start-float64(x0), x.x-float64(x0), 1.0/sub)
				}
			}
		}
		for px := x0; px < x1; px++ {
			a := math.Min(cov[px-x0], 1)
			if a <= 0 {
				continue
			}
			o := img.PixOffset(px, py)
			p := img.Pix[o : o+4 : o+4]
			p[0] = uint8(float64(c.R)*a + float64(p[0])*(1-a) + 0.5)
			p[1] = uint8(float64(c.G)*a + float64(p[1])*(1-a) + 0.5)
			p[2] = uint8(float64(c.B)*a + float64(p[2])*(1-a) + 0.5)
			p[3] = uint8(255*a + float64(p[3])*(1-a) + 0.5)
		}
	}
}

func inside(wind int, evenOdd bool) bool {
	if evenOdd {
		return wind%2 != 0
	}
	return wind != 0
}

// addSpan adds weight w of coverage over [a, b) in pixel units.
func addSpan(cov []float64, a, b, w float64) {
	n := float64(len(cov) - 1)
	a, b = math.Max(0, math.Min(a, n)), math.Max(0, math.Min(b, n))
	if b <= a {
		return
	}
	ia, ib := int(a), int(b)
	if ia == ib {
		cov[ia] += (b - a) * w
		return
	}
	cov[ia] += (float64(ia+1) - a) * w
	for i := ia + 1; i < ib; i++ {
		cov[i] += w
	}
	cov[ib] += (b - float64(ib)) * w
}

// roundRect traces a rounded rectangle clockwise.
func roundRect(x, y, w, h, r float64) [][2]float64 {
	r = math.Min(r, math.Min(w, h)/2)
	if r <= 0 {
		return [][2]float64{{x, y}, {x + w, y}, {x + w, y + h}, {x, y + h}}
	}
	var pts [][2]float64
	corners := [4][3]float64{{x + w - r, y + r, -90}, {x + w - r, y + h - r, 0}, {x + r, y + h - r, 90}, {x + r, y + r, 180}}
	for _, c := range corners {
		for i := 0; i <= 8; i++ {
			a := (c[2] + float64(i)*90/8) * math.Pi / 180
			pts = append(pts, [2]float64{c[0] + r*math.Cos(a), c[1] + r*math.Sin(a)})
		}
	}
	return pts
}

// logoPath is one <path> of the embedded wordmark, flattened to polygons in
// the logo's 481x120 viewBox.
type logoPath struct {
	polys   [][][2]float64
	evenOdd bool
}

var (
	cardLogoOnce  sync.Once
	cardLogoPaths []logoPath
	cardLogoErr   error

	svgPathRe  = regexp.MustCompile(`<path([^>]*?)\sd="([^"]*)"`)
	svgScaleRe = regexp.MustCompile(`transform="scale\(([0-9.]+)\)"`)
	svgTokenRe = regexp.MustCompile(`[MLCQZmlcqz]|-?[0-9]*\.?[0-9]+(?:e-?[0-9]+)?`)
	cardSpaces = regexp.MustCompile(`\s+`)
)

// parseLogo reads the wordmark's paths. They use absolute M, L, C, Q and Z
// only; anything else is an error so a new logo can't render wrong silently.
func parseLogo() ([]logoPath, error) {
	var out []logoPath
	for _, m := range svgPathRe.FindAllStringSubmatch(cardLogoSVG, -1) {
		attrs, d := m[1], m[2]
		scale := 1.0
		if sm := svgScaleRe.FindStringSubmatch(attrs); sm != nil {
			scale, _ = strconv.ParseFloat(sm[1], 64)
		}
		lp := logoPath{evenOdd: strings.Contains(attrs, `fill-rule="evenodd"`)}
		var cur [][2]float64
		var at [2]float64
		toks := svgTokenRe.FindAllString(d, -1)
		cmd := ""
		num := func(i int) float64 { v, _ := strconv.ParseFloat(toks[i], 64); return v * scale }
		for i := 0; i < len(toks); {
			if t := toks[i]; strings.ContainsAny(t[:1], "MLCQZmlcqz") {
				cmd = t
				i++
				if cmd == "Z" || cmd == "z" {
					if len(cur) > 2 {
						lp.polys = append(lp.polys, cur)
					}
					cur = nil
					continue
				}
			}
			need := map[string]int{"M": 2, "L": 2, "Q": 4, "C": 6}[cmd]
			if need == 0 || i+need > len(toks) {
				return nil, fmt.Errorf("kreport: logo path uses unsupported command %q", cmd)
			}
			switch cmd {
			case "M":
				if len(cur) > 2 {
					lp.polys = append(lp.polys, cur)
				}
				at = [2]float64{num(i), num(i + 1)}
				cur = [][2]float64{at}
				cmd = "L" // extra pairs after M are lines
			case "L":
				at = [2]float64{num(i), num(i + 1)}
				cur = append(cur, at)
			case "Q":
				c, e := [2]float64{num(i), num(i + 1)}, [2]float64{num(i + 2), num(i + 3)}
				for k := 1; k <= 8; k++ {
					t := float64(k) / 8
					u := 1 - t
					cur = append(cur, [2]float64{u*u*at[0] + 2*u*t*c[0] + t*t*e[0], u*u*at[1] + 2*u*t*c[1] + t*t*e[1]})
				}
				at = e
			case "C":
				c1, c2, e := [2]float64{num(i), num(i + 1)}, [2]float64{num(i + 2), num(i + 3)}, [2]float64{num(i + 4), num(i + 5)}
				for k := 1; k <= 12; k++ {
					t := float64(k) / 12
					u := 1 - t
					cur = append(cur, [2]float64{
						u*u*u*at[0] + 3*u*u*t*c1[0] + 3*u*t*t*c2[0] + t*t*t*e[0],
						u*u*u*at[1] + 3*u*u*t*c1[1] + 3*u*t*t*c2[1] + t*t*t*e[1]})
				}
				at = e
			}
			i += need
		}
		if len(cur) > 2 {
			lp.polys = append(lp.polys, cur)
		}
		out = append(out, lp)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("kreport: logo has no paths")
	}
	return out, nil
}

// drawLogo fits the 481x120 wordmark into the shape's box, centred, as the
// SVG's default preserveAspectRatio does.
func drawLogo(img *image.RGBA, sh cardShape) {
	cardLogoOnce.Do(func() { cardLogoPaths, cardLogoErr = parseLogo() })
	if cardLogoErr != nil {
		return
	}
	k := math.Min(sh.w/481, sh.h/120)
	ox, oy := sh.x+(sh.w-481*k)/2, sh.y+(sh.h-120*k)/2
	for _, lp := range cardLogoPaths {
		polys := make([][][2]float64, len(lp.polys))
		for i, p := range lp.polys {
			polys[i] = make([][2]float64, len(p))
			for j, v := range p {
				polys[i][j] = [2]float64{ox + v[0]*k, oy + v[1]*k}
			}
		}
		fillPolys(img, polys, hexColor(sh.fill), lp.evenOdd)
	}
}

type cardFonts struct {
	fonts map[cardFace]*sfnt.Font
	mu    sync.Mutex
	faces map[string]font.Face
}

var (
	cardFontsOnce sync.Once
	cardFontsVal  *cardFonts
	cardFontsErr  error
)

func loadCardFonts() (*cardFonts, error) {
	cardFontsOnce.Do(func() {
		f := &cardFonts{fonts: map[cardFace]*sfnt.Font{}, faces: map[string]font.Face{}}
		for face, src := range map[cardFace][]byte{
			faceBody: cardFontBody, faceMedium: cardFontMedium, faceDisplay: cardFontDisplay, faceMono: cardFontMono,
		} {
			parsed, err := opentype.Parse(src)
			if err != nil {
				cardFontsErr = fmt.Errorf("kreport: card font: %w", err)
				return
			}
			f.fonts[face] = parsed
		}
		cardFontsVal = f
	})
	return cardFontsVal, cardFontsErr
}

func (f *cardFonts) face(sh cardShape) font.Face {
	key := fmt.Sprintf("%d/%g", sh.face, sh.size)
	f.mu.Lock()
	defer f.mu.Unlock()
	if fc, ok := f.faces[key]; ok {
		return fc
	}
	fc, err := opentype.NewFace(f.fonts[sh.face], &opentype.FaceOptions{Size: sh.size, DPI: 72, Hinting: font.HintingNone})
	if err != nil {
		return nil
	}
	f.faces[key] = fc
	return fc
}

// drawCardText draws text runs left to right from the shape's baseline
// point, with SVG letter-spacing and text-anchor="end".
func drawCardText(img *image.RGBA, fonts *cardFonts, sh cardShape) {
	face := fonts.face(sh)
	if face == nil {
		return
	}
	// SVG collapses runs of whitespace inside <text>; do the same.
	spans := make([]cardSpan, len(sh.spans))
	for i, sp := range sh.spans {
		spans[i] = cardSpan{cardSpaces.ReplaceAllString(sp.text, " "), sp.color}
	}
	sh.spans = spans
	spacing := fixed.Int26_6(sh.spacing * 64)
	width := fixed.Int26_6(0)
	prev := rune(-1)
	for _, sp := range sh.spans {
		for _, r := range sp.text {
			if prev >= 0 {
				width += face.Kern(prev, r)
			}
			adv, _ := face.GlyphAdvance(r)
			width += adv + spacing
			prev = r
		}
	}
	x := fixed.Int26_6(sh.x * 64)
	if sh.right {
		x -= width
	}
	d := &font.Drawer{Dst: img, Face: face, Dot: fixed.Point26_6{X: x, Y: fixed.Int26_6(sh.y * 64)}}
	prev = -1
	for _, sp := range sh.spans {
		d.Src = image.NewUniform(hexColor(sp.color))
		for _, r := range sp.text {
			if prev >= 0 {
				d.Dot.X += face.Kern(prev, r)
			}
			d.DrawString(string(r))
			d.Dot.X += spacing
			prev = r
		}
	}
}
