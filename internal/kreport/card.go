package kreport

import (
	_ "embed"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/kavachlabs/kavach/replay"
)

// FormatCard renders a `kavach diff` report as a 1200x630 SVG verdict card:
// one image that says whether the fix was accepted, and if not, why.
// FormatCardPNG renders the same card as a PNG, for places that refuse SVG
// (X, LinkedIn, Slack previews, GitHub comments).
const (
	FormatCard    = "card"
	FormatCardPNG = "png"
)

// CardFormatFor picks the card format from an output file name: PNG for
// .png, SVG otherwise.
func CardFormatFor(name string) string {
	if strings.EqualFold(path.Ext(strings.ReplaceAll(name, `\`, "/")), ".png") {
		return FormatCardPNG
	}
	return FormatCard
}

// The card follows the site's share images (web: lib/og.tsx): white, one ruled
// frame, a header and a footer row. The headline takes the verdict's colour.
const (
	cardW, cardH = 1200, 630
	cardEdge     = 56 // the frame's side rules
	cardPad      = 96 // text starts here
	cardInner    = cardW - 2*cardPad
	cardHeadH    = 100
	cardFootY    = 542
	cardBandH    = 112 // the band the meter sits in
	cardRowH     = 88
	cardMaxCells = 60
	cardRowCells = 35

	cardBG    = "#ffffff"
	cardRaise = "#fafafa"
	cardLine  = "#e4e4e7"
	cardText  = "#18181b"
	cardMuted = "#52525b"
	cardDim   = "#71717a"
	cardGreen = "#15803d"
	cardRed   = "#c81e3a"
	cardAmber = "#a35200"

	cardSans    = `Inter, ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, Helvetica, Arial, sans-serif`
	cardDisplay = `'Inter Display', ` + cardSans
	cardMono    = `'JetBrains Mono', ui-monospace, SFMono-Regular, Menlo, Consolas, monospace`
)

//go:embed assets/kavachlabs-banner.svg
var cardLogoSVG string

// cardStory is what the card says: a headline, one line of why, and the
// numbers behind it.
type cardStory struct {
	tone      string
	headline  string
	sub       string
	pass, all int
	statLabel string
}

func diffStory(d *DiffJSON) cardStory {
	v, r := d.Variants, d.Regressions
	failing := v.Reproducing - v.Passing
	s := cardStory{tone: cardRed, headline: "Fix rejected", sub: d.Verdict,
		pass: v.Passing, all: v.Reproducing, statLabel: "variants of the incident pass on the new build"}

	switch replay.Status(d.Status) {
	case replay.StatusFixed, replay.StatusOK:
		s.tone, s.headline = cardGreen, "Fix verified"
		s.sub = "Passes the recorded incident and every variant of it."
		if v.Reproducing == 0 {
			s.sub = "Passes the recorded incident. No variants were checked."
		}
	case replay.StatusVariantFailed:
		s.headline = "Narrow fix rejected"
		s.sub = fmt.Sprintf("Passes the recorded crash, but %d of %d %s still fail.", failing, v.Reproducing, plural(v.Reproducing, "variant", "variants"))
	case replay.StatusStillFailing:
		s.sub = "The recorded incident still fails on the new build."
	case replay.StatusRegressed:
		s.headline = "Fix breaks earlier traffic"
		s.sub = fmt.Sprintf("%d of %d earlier, similar inputs now behave differently.", r.Counted-r.Passing, r.Counted)
		s.pass, s.all, s.statLabel = r.Passing, r.Counted, "earlier inputs unchanged by the fix"
	case replay.StatusUnverified:
		s.tone, s.headline = cardAmber, "Not proven yet"
		s.sub = fmt.Sprintf("Passes, but only %d %s reproduce the crash (%d needed).", v.Reproducing, plural(v.Reproducing, "variant", "variants"), v.Required)
		// The new build replays "ok", not "fixed", when no failure was recorded.
		if v.Candidates == 0 && d.New == string(replay.StatusOK) {
			s.sub = "The capsule recorded no failure, so no variants could be built."
		}
	case replay.StatusInvariantViolated:
		s.headline = "Fix breaks an invariant"
		if d.Detail != "" {
			s.sub = d.Detail
		}
	case replay.StatusReorderedEffects:
		s.tone, s.headline = cardAmber, "Fix reorders side effects"
		s.sub = "The new build changes the order of mutating effects."
	case replay.StatusDiverged:
		s.sub = "Outputs before the incident no longer match production."
	case replay.StatusNondeterministic:
		s.tone, s.headline = cardAmber, "Replay is not deterministic"
		s.sub = "The same journal gave different results on repeat runs."
	}
	return s
}

// cardInvariantRE matches a verdict that names the invariant it broke, e.g.
// "invariant_violated(balance_non_negative)@7".
var cardInvariantRE = regexp.MustCompile(`^` + string(replay.StatusInvariantViolated) + `\((.+)\)(@\d+)?$`)

// cardInvariant returns which build broke the invariant behind the verdict and
// its name, or "" when none was broken (a plain panic, say). A rejected fix
// names what the new build broke; a passing one names what the old build
// broke. It uses rule names only: details can hold recorded data.
func cardInvariant(d *DiffJSON) (build, broken string) {
	var lead string
	var verdicts []string
	switch replay.Status(d.Status) {
	case replay.StatusVariantFailed, replay.StatusStillFailing, replay.StatusInvariantViolated:
		build, lead = "new build", d.Verdict
		verdicts = append(verdicts, d.New)
		for _, c := range d.Variants.Checks {
			if c.Reproduces && !c.Passed {
				verdicts = append(verdicts, c.New)
			}
		}
	case replay.StatusFixed, replay.StatusOK, replay.StatusUnverified:
		build = "old build"
		verdicts = append(verdicts, d.Old)
		for _, c := range d.Variants.Checks {
			if c.Reproduces {
				verdicts = append(verdicts, c.Old)
			}
		}
	}

	// The invariant in the verdict itself leads, else the most frequent one.
	var top string
	counts := map[string]int{}
	if m := cardInvariantRE.FindStringSubmatch(lead); m != nil {
		top = m[1]
		counts[top] = len(verdicts) + 1
	}
	for _, v := range verdicts {
		if m := cardInvariantRE.FindStringSubmatch(v); m != nil {
			counts[m[1]]++
		}
	}
	for _, v := range verdicts {
		if m := cardInvariantRE.FindStringSubmatch(v); m != nil && counts[m[1]] > counts[top] {
			top = m[1]
		}
	}
	if top == "" {
		return "", ""
	}
	broken = fmt.Sprintf("%s(%s)", replay.StatusInvariantViolated, clip(top, 40))
	if more := len(counts) - 1; more > 0 {
		broken += fmt.Sprintf(" +%d more", more)
	}
	return build, broken
}

// shortVerdict drops the invariant's name, which has its own line on the
// card: "invariant_violated(x)@7" becomes "invariant_violated@7".
func shortVerdict(v string) string {
	return cardInvariantRE.ReplaceAllString(v, string(replay.StatusInvariantViolated)+"$2")
}

// The card is laid out once as a list of shapes; renderDiffCard writes them
// as SVG and renderDiffCardPNG rasterises the same list, so the two formats
// cannot drift apart.
type cardShapeKind int

const (
	shapeRect cardShapeKind = iota // filled rect, optionally rounded
	shapeText
	shapeLogo
)

type cardFace int

const (
	faceBody cardFace = iota
	faceMedium
	faceDisplay
	faceMono
)

type cardSpan struct{ text, color string }

type cardShape struct {
	kind       cardShapeKind
	x, y, w, h float64 // rect and logo box; text anchor point
	r          float64 // rect corner radius
	fill       string
	spans      []cardSpan // text runs, drawn one after another
	size       float64
	face       cardFace
	right      bool    // x is the text's right end
	spacing    float64 // letter-spacing in px
}

// cardLayout places everything the card shows. It uses the fixture's base
// name only, never host commands or full paths, so the card is safe to post.
func cardLayout(d *DiffJSON) (cardStory, []cardShape) {
	s := diffStory(d)
	var out []cardShape
	rect := func(x, y, w, h, r float64, fill string) {
		out = append(out, cardShape{kind: shapeRect, x: x, y: y, w: w, h: h, r: r, fill: fill})
	}
	text := func(face cardFace, x, y, size float64, color, t string) *cardShape {
		out = append(out, cardShape{kind: shapeText, face: face, x: x, y: y, size: size, spans: []cardSpan{{t, color}}})
		return &out[len(out)-1]
	}
	const frameW = cardW - 2*cardEdge
	rule := func(y float64) { rect(cardEdge, y, frameW, 1, 0, cardLine) }

	rect(0, 0, cardW, cardH, 0, cardBG)

	// Header: the wordmark on the left, the raw verdict on the right. The
	// wordmark's own box has 7px of space on its left.
	out = append(out, cardShape{kind: shapeLogo, x: cardPad - 7, y: 26, w: 192, h: 48, fill: cardText})
	const verdictSize = 22
	verdict := clip(shortVerdict(d.Verdict), 32)
	verdictW := float64(len([]rune(verdict))) * verdictSize * 0.6 // monospace: 0.6em a letter
	rect(cardW-cardPad-verdictW-26, 44, 12, 12, 6, s.tone)
	text(faceMono, cardW-cardPad, 58, verdictSize, cardMuted, verdict).right = true
	rule(cardHeadH)

	text(faceDisplay, cardPad, 190, 76, s.tone, s.headline).spacing = -2.3
	text(faceBody, cardPad, 238, 27, cardMuted, clip(s.sub, 70))
	// The broken invariant, if any, in red whatever the verdict.
	if build, broken := cardInvariant(d); broken != "" {
		line := text(faceMono, cardPad, 280, 21, cardDim, build+": ")
		line.spans = append(line.spans, cardSpan{broken, cardRed})
	}

	if s.all > 0 {
		stat := text(faceDisplay, cardPad, 376, 72, cardText, fmt.Sprint(s.pass))
		stat.spans = append(stat.spans, cardSpan{fmt.Sprintf(" / %d", s.all), cardDim})
		stat.spacing = -2.2
		text(faceBody, cardPad, 410, 24, cardMuted, s.statLabel)
		const bandY = cardFootY - cardBandH
		rect(cardEdge, bandY, frameW, cardBandH, 0, cardRaise)
		rule(bandY)
		out = append(out, cardMeter(s.pass, s.all, bandY, cardBandH)...)
	} else {
		// No variants to count: show what each build did on the recorded journal.
		var rows [][2]string
		for _, row := range [][2]string{{"Old build", d.Old}, {"New build", d.New}} {
			if row[1] != "" {
				rows = append(rows, row)
			}
		}
		for i, row := range rows {
			y := float64(cardFootY - cardRowH*(len(rows)-i))
			rect(cardEdge, y, frameW, cardRowH, 0, cardRaise)
			rule(y)
			text(faceBody, cardPad, y+53, 26, cardMuted, row[0])
			text(faceMono, cardPad+200, y+53, 26, cardText, clip(shortVerdict(row[1]), 40))
		}
	}

	// Footer: what was checked, then the site.
	var foot []string
	if d.Fixture != "" {
		foot = append(foot, clip(path.Base(strings.ReplaceAll(d.Fixture, `\`, "/")), 28))
	}
	if d.Regressions.Counted > 0 && replay.Status(d.Status) != replay.StatusRegressed {
		foot = append(foot, fmt.Sprintf("%d/%d earlier inputs unchanged", d.Regressions.Passing, d.Regressions.Counted))
	}
	if d.WallMS > 0 {
		foot = append(foot, fmt.Sprintf("%.1f ms", d.WallMS))
	}
	rule(cardFootY)
	text(faceBody, cardPad, 594, 21, cardMuted, strings.Join(foot, ", "))
	text(faceMedium, cardW-cardPad, 594, 24, cardText, "thekavachlabs.com").right = true

	// The side rules go last, over the bands.
	rect(cardEdge, 0, 1, cardH, 0, cardLine)
	rect(cardW-cardEdge-1, 0, 1, cardH, 0, cardLine)
	return s, out
}

// renderDiffCard writes the card as SVG.
func renderDiffCard(d *DiffJSON) string {
	s, shapes := cardLayout(d)
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d" role="img" aria-label="%s">`+"\n",
		cardW, cardH, cardW, cardH, xmlEsc("Kavach fix verification: "+s.headline+". "+s.sub))
	for _, sh := range shapes {
		writeSVGShape(&b, sh)
	}
	b.WriteString("</svg>\n")
	return b.String()
}

func writeSVGShape(b *strings.Builder, sh cardShape) {
	switch sh.kind {
	case shapeRect:
		b.WriteString("<rect")
		if sh.x != 0 || sh.y != 0 {
			fmt.Fprintf(b, ` x="%g" y="%g"`, sh.x, sh.y)
		}
		fmt.Fprintf(b, ` width="%g" height="%g"`, sh.w, sh.h)
		if sh.r > 0 {
			fmt.Fprintf(b, ` rx="%g"`, sh.r)
		}
		fmt.Fprintf(b, ` fill="%s"/>`+"\n", sh.fill)
	case shapeLogo:
		logo := strings.Replace(cardLogoSVG, `width="481" height="120"`,
			fmt.Sprintf(`x="%g" y="%g" width="%g" height="%g"`, sh.x, sh.y, sh.w, sh.h), 1)
		logo = strings.ReplaceAll(logo, "#000000", sh.fill)
		b.WriteString(strings.TrimSpace(logo) + "\n")
	case shapeText:
		family := cardSans
		switch sh.face {
		case faceDisplay:
			family = cardDisplay
		case faceMono:
			family = cardMono
		}
		fmt.Fprintf(b, `<text x="%g" y="%g"`, sh.x, sh.y)
		if sh.right {
			b.WriteString(` text-anchor="end"`)
		}
		fmt.Fprintf(b, ` font-family="%s" font-size="%g"`, family, sh.size)
		if sh.face == faceDisplay || sh.face == faceMedium {
			b.WriteString(` font-weight="500"`)
		}
		if sh.spacing != 0 {
			fmt.Fprintf(b, ` letter-spacing="%g"`, sh.spacing)
		}
		fmt.Fprintf(b, ` fill="%s">%s`, sh.spans[0].color, xmlEsc(sh.spans[0].text))
		for _, sp := range sh.spans[1:] {
			fmt.Fprintf(b, `<tspan fill="%s">%s</tspan>`, sp.color, xmlEsc(sp.text))
		}
		b.WriteString("</text>\n")
	}
}

// cardMeter draws one cell per check (passes first, then failures) in rows
// of up to cardRowCells, or a split bar when there are too many checks for
// cells to stay readable. It sits in the middle of a band at bandY, bandH high.
func cardMeter(pass, all, bandY, bandH int) []cardShape {
	var out []cardShape
	rect := func(x, y, w, h, r int, fill string) {
		out = append(out, cardShape{kind: shapeRect, x: float64(x), y: float64(y), w: float64(w), h: float64(h), r: float64(r), fill: fill})
	}
	if all <= cardMaxCells {
		const gap, maxCell = 7, 34
		perRow, rows := min(all, cardRowCells), (all+cardRowCells-1)/cardRowCells
		cell := min((cardInner-gap*(perRow-1))/perRow, maxCell)
		top := bandY + (bandH-rows*(cell+gap)+gap)/2
		for i := 0; i < all; i++ {
			fill := cardGreen
			if i >= pass {
				fill = cardRed
			}
			row, col := i/cardRowCells, i%cardRowCells
			rect(cardPad+col*(cell+gap), top+row*(cell+gap), cell, cell, 3, fill)
		}
		return out
	}
	const barH = 22
	top, pw := bandY+(bandH-barH)/2, cardInner*pass/all
	if pass > 0 {
		rect(cardPad, top, pw, barH, 0, cardGreen)
	}
	if pass < all {
		rect(cardPad+pw, top, cardInner-pw, barH, 0, cardRed)
	}
	return out
}

// mergeDiffs folds a multi-fixture report into one card: counts are summed
// and the first failing fixture decides the verdict.
func mergeDiffs(m *DiffMultiJSON) *DiffJSON {
	out := &DiffJSON{Verdict: string(replay.StatusFixed), Status: string(replay.StatusFixed),
		Fixture: fmt.Sprintf("%d fixtures", len(m.Fixtures))}
	failed := false
	for _, d := range m.Fixtures {
		out.Variants.Required += d.Variants.Required
		out.Variants.Reproducing += d.Variants.Reproducing
		out.Variants.Passing += d.Variants.Passing
		out.Regressions.Counted += d.Regressions.Counted
		out.Regressions.Passing += d.Regressions.Passing
		out.WallMS += d.WallMS
		ok := d.Verdict == string(replay.StatusFixed) || d.Verdict == string(replay.StatusOK)
		if d.Passed != nil {
			ok = *d.Passed
		}
		if !ok && !failed {
			failed = true
			out.Verdict, out.Status, out.Detail = d.Verdict, d.Status, d.Detail
			out.Old, out.New = d.Old, d.New
			out.Variants.Checks = d.Variants.Checks
			// Not summed: it explains this fixture's verdict (see diffStory).
			out.Variants.Candidates = d.Variants.Candidates
		} else if !failed {
			out.Variants.Checks = append(out.Variants.Checks, d.Variants.Checks...)
		}
	}
	if !m.Passed && !failed {
		out.Verdict, out.Status = "failed", "failed"
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func clip(s string, n int) string {
	r := []rune(strings.TrimSpace(strings.ReplaceAll(s, "\n", " ")))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n-1]) + "…"
}

func xmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;").Replace(s)
}
