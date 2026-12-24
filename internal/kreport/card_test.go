package kreport_test

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"image/color"
	"image/png"
	"io"
	"strings"
	"testing"

	"github.com/kavachlabs/kavach/internal/kreport"
)

func renderCard(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	svg, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatCard})
	if err != nil {
		t.Fatal(err)
	}
	dec := xml.NewDecoder(strings.NewReader(svg))
	for {
		if _, err := dec.Token(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("card is not well-formed XML: %v\n%s", err, svg)
		}
	}
	return svg
}

func diffReport(status, verdict string, reproducing, passing int) map[string]any {
	return map[string]any{
		"fixture": "/home/dev/private/incidents/null-amount.kavach",
		"verdict": verdict, "status": status,
		"old": "still_failing@32", "new": "ok",
		"old_bin": "/home/dev/bin/ledger --token=s3cret", "new_bin": "/home/dev/bin/ledger-fix",
		"variants":    map[string]any{"required": 10, "candidates": reproducing + 3, "reproducing": reproducing, "passing": passing, "checks": []any{}},
		"regressions": map[string]any{"neighbours": 2, "candidates": 12, "counted": 12, "passing": 12, "checks": []any{}},
		"wall_ms":     5.9,
	}
}

func TestCardNarrowFixRejected(t *testing.T) {
	svg := renderCard(t, diffReport("variant_failed", "variant_failed(4)@32", 47, 39))
	for _, want := range []string{
		"Narrow fix rejected",
		"Passes the recorded crash, but 8 of 47 variants still fail.",
		">39<", " / 47<",
		"variant_failed(4)@32",
		"null-amount.kavach",
		"12/12 earlier inputs unchanged",
		"5.9 ms",
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("card missing %q:\n%s", want, svg)
		}
	}
	// The card gets posted publicly: no host commands, paths or flags.
	for _, leak := range []string{"/home/dev", "s3cret", "ledger-fix"} {
		if strings.Contains(svg, leak) {
			t.Errorf("card leaks %q", leak)
		}
	}
	if got := strings.Count(svg, `rx="3" fill="#15803d"`); got != 39 {
		t.Errorf("passing cells = %d, want 39", got)
	}
	if got := strings.Count(svg, `rx="3" fill="#c81e3a"`); got != 8 {
		t.Errorf("failing cells = %d, want 8", got)
	}
	// The headline takes the verdict's colour.
	if !strings.Contains(svg, `fill="#c81e3a">Narrow fix rejected<`) {
		t.Error("rejected headline should be red")
	}
	if fixed := renderCard(t, diffReport("fixed", "fixed", 5, 5)); !strings.Contains(fixed, `fill="#15803d">Fix verified<`) {
		t.Error("fixed headline should be green")
	}
}

func TestCardHeadlines(t *testing.T) {
	cases := []struct {
		status, verdict string
		reproducing     int
		passing         int
		want            []string
	}{
		{"fixed", "fixed", 47, 47, []string{"Fix verified", "every variant", ">47<"}},
		{"fixed", "fixed", 0, 0, []string{"Fix verified", "No variants were checked."}},
		{"still_failing", "still_failing@32", 0, 0, []string{"Fix rejected", "still fails on the new build"}},
		{"unverified", "unverified", 3, 3, []string{"Not proven yet", "only 3 variants reproduce the crash (10 needed)."}},
		{"regressed", "regressed(2)@9", 47, 47, []string{"Fix breaks earlier traffic", "earlier inputs unchanged by the fix"}},
	}
	for _, c := range cases {
		t.Run(c.verdict, func(t *testing.T) {
			svg := renderCard(t, diffReport(c.status, c.verdict, c.reproducing, c.passing))
			for _, want := range c.want {
				if !strings.Contains(svg, want) {
					t.Errorf("missing %q:\n%s", want, svg)
				}
			}
			if c.reproducing == 0 && strings.Contains(svg, "variants of the incident pass") {
				t.Error("drew a variant stat with no variants")
			}
		})
	}
}

// A capsule that recorded no failure has no variants to build. The card must
// say so, not that none of the variants reproduced the crash.
func TestCardNoRecordedFailure(t *testing.T) {
	const (
		noFailure = "The capsule recorded no failure, so no variants could be built."
		tooFew    = "reproduce the crash ("
	)
	unverified := func(newBuild string, candidates, reproducing int) map[string]any {
		r := diffReport("unverified", "unverified", reproducing, reproducing)
		r["new"], r["passed"] = newBuild, false
		r["variants"].(map[string]any)["candidates"] = candidates
		return r
	}
	withFixed := func(r map[string]any) map[string]any {
		fixed := diffReport("fixed", "fixed", 20, 20)
		fixed["passed"] = true
		return map[string]any{"passed": false, "fixtures": []any{fixed, r}}
	}

	cases := map[string]struct {
		report    map[string]any
		want, not string
	}{
		"no recorded failure": {unverified("ok", 0, 0), noFailure, tooFew},
		// A failure was recorded, but every kind of variant was excluded.
		"recorded failure, no candidates": {unverified("fixed", 0, 0), tooFew, noFailure},
		// Injected faults on a healthy capsule: variants exist, too few fail.
		"healthy capsule with candidates": {unverified("ok", 30, 3), tooFew, noFailure},
		"multi, no recorded failure":      {withFixed(unverified("ok", 0, 0)), noFailure, tooFew},
		"multi, healthy with candidates":  {withFixed(unverified("ok", 30, 3)), tooFew, noFailure},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			svg := renderCard(t, c.report)
			if !strings.Contains(svg, "Not proven yet") || !strings.Contains(svg, c.want) {
				t.Errorf("missing %q:\n%s", c.want, svg)
			}
			if strings.Contains(svg, c.not) {
				t.Errorf("card should not say %q:\n%s", c.not, svg)
			}
		})
	}
}

func TestCardEscapesDetail(t *testing.T) {
	r := diffReport("invariant_violated", "invariant_violated@4", 10, 10)
	r["detail"] = `balance <0> & "rising"`
	svg := renderCard(t, r)
	if !strings.Contains(svg, "balance &lt;0&gt; &amp; &quot;rising&quot;") {
		t.Fatalf("detail not escaped:\n%s", svg)
	}
}

func withChecks(r map[string]any, checks ...map[string]any) map[string]any {
	r["variants"].(map[string]any)["checks"] = checks
	return r
}

func variantCheck(old, new string, passed bool) map[string]any {
	return map[string]any{"id": 1, "mutation": "amount=secret-42", "reproduces": true,
		"old": old, "new": new, "passed": passed, "detail": "account secret-42 went negative"}
}

func TestCardNamesInvariant(t *testing.T) {
	const (
		newBuild = `new build: <tspan fill="#c81e3a">`
		oldBuild = `old build: <tspan fill="#c81e3a">`
	)
	long := strings.Repeat("x", 60)
	narrow := func(names ...string) map[string]any {
		r := diffReport("variant_failed", "variant_failed(4)@32", 47, 47-len(names))
		var checks []map[string]any
		for _, n := range names {
			checks = append(checks, variantCheck("still_failing@32", "invariant_violated("+n+")@32", false))
		}
		return withChecks(r, checks...)
	}
	broken := diffReport("invariant_violated", "invariant_violated(commit_not_past_unacked)@12", 0, 0)
	broken["new"] = "invariant_violated(commit_not_past_unacked)@12"
	fixed := withChecks(diffReport("fixed", "fixed", 1, 1), variantCheck("invariant_violated(has_holder)@13", "fixed", true))
	fixed["old"] = "invariant_violated(has_holder)@13"
	unverified := withChecks(diffReport("unverified", "unverified", 1, 1), variantCheck("invariant_violated(monotonic)@3", "fixed", true))
	unverified["old"] = "fixed"
	// The verdict's own invariant leads even when variants broke another more often.
	led := withChecks(diffReport("invariant_violated", "invariant_violated(lead)@4", 9, 7),
		variantCheck("ok", "invariant_violated(other)@4", false), variantCheck("ok", "invariant_violated(other)@5", false))

	okFixture := diffReport("fixed", "fixed", 20, 20)
	okFixture["passed"], okFixture["old"] = true, "invariant_violated(unrelated)@1"
	badFixture := narrow("no_double_credit")
	badFixture["passed"] = false

	cases := map[string]struct {
		report map[string]any
		want   string // "" means no invariant line
	}{
		"narrow":        {narrow("no_double_credit"), newBuild + "invariant_violated(no_double_credit)<"},
		"most frequent": {narrow("a", "b", "b", "c"), newBuild + "invariant_violated(b) +2 more<"},
		"long name":     {narrow(long), newBuild + "invariant_violated(" + long[:39] + "…)<"},
		"broken":        {broken, newBuild + "invariant_violated(commit_not_past_unacked)<"},
		"verdict leads": {led, newBuild + "invariant_violated(lead) +1 more<"},
		"fixed":         {fixed, oldBuild + "invariant_violated(has_holder)<"},
		"unverified":    {unverified, oldBuild + "invariant_violated(monotonic)<"},
		"panic":         {withChecks(diffReport("variant_failed", "variant_failed(4)@32", 47, 46), variantCheck("still_failing@32", "still_failing@32", false)), ""},
		"multi fixture": {map[string]any{"passed": false, "fixtures": []any{okFixture, badFixture}}, newBuild + "invariant_violated(no_double_credit)<"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			svg := renderCard(t, c.report)
			if c.want == "" {
				if strings.Contains(svg, "invariant_violated") || strings.Contains(svg, `y="280"`) {
					t.Fatalf("a panic card should have no invariant line:\n%s", svg)
				}
			} else if !strings.Contains(svg, c.want) {
				t.Errorf("missing %q:\n%s", c.want, svg)
			}
			if strings.Contains(svg, "secret-42") {
				t.Error("card leaks a variant's mutation or detail")
			}
		})
	}

	// The header and the build rows leave the name to its own line.
	if svg := renderCard(t, broken); strings.Count(svg, ">invariant_violated@12<") != 2 {
		t.Errorf("want the short verdict in the header and the new build row:\n%s", svg)
	}

	// The PNG draws the line too: red text pixels where it sits.
	raw, err := json.Marshal(broken)
	if err != nil {
		t.Fatal(err)
	}
	out, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatCardPNG})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	red := 0
	for y := 262; y < 286; y++ {
		for x := 96; x < 600; x++ {
			if r, g, _, _ := img.At(x, y).RGBA(); r>>8 > 180 && g>>8 < 110 {
				red++
			}
		}
	}
	if red < 300 {
		t.Errorf("PNG has %d red pixels on the invariant line, want text", red)
	}
}

func TestCardManyVariantsUsesBar(t *testing.T) {
	svg := renderCard(t, diffReport("variant_failed", "variant_failed(1)@3", 200, 150))
	if strings.Count(svg, `rx="3"`) != 0 || !strings.Contains(svg, `height="22" fill="#c81e3a"`) {
		t.Fatalf("want a split bar for 200 variants:\n%s", svg)
	}
}

func TestCardMultiFixture(t *testing.T) {
	ok := diffReport("fixed", "fixed", 20, 20)
	ok["passed"] = true
	bad := diffReport("variant_failed", "variant_failed(2)@5", 30, 25)
	bad["passed"] = false
	svg := renderCard(t, map[string]any{"passed": false, "fixtures": []any{ok, bad}})
	for _, want := range []string{"Narrow fix rejected", "5 of 50 variants still fail", "2 fixtures"} {
		if !strings.Contains(svg, want) {
			t.Errorf("missing %q:\n%s", want, svg)
		}
	}
}

func TestCardPNG(t *testing.T) {
	raw, err := json.Marshal(diffReport("variant_failed", "variant_failed(4)@32", 47, 39))
	if err != nil {
		t.Fatal(err)
	}
	out, err := kreport.Render(raw, kreport.RenderOptions{Format: kreport.FormatCardPNG})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(strings.NewReader(out))
	if err != nil {
		t.Fatalf("not a PNG: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 1200 || b.Dy() != 630 {
		t.Fatalf("size = %v, want 1200x630", b)
	}
	// Same layout as the SVG: 22px cells from x=96, y=460, 7px apart, 35 a row.
	near := func(x, y int, want color.RGBA) {
		t.Helper()
		r, g, b, _ := img.At(x, y).RGBA()
		got := color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 255}
		d := func(a, b uint8) int { return max(int(a)-int(b), int(b)-int(a)) }
		if d(got.R, want.R)+d(got.G, want.G)+d(got.B, want.B) > 24 {
			t.Errorf("pixel (%d,%d) = %v, want about %v", x, y, got, want)
		}
	}
	green, red := color.RGBA{0x15, 0x80, 0x3d, 255}, color.RGBA{0xc8, 0x1e, 0x3a, 255}
	near(107, 471, green)                            // first cell passes
	near(1093, 471, green)                           // 35th cell, end of the first row
	near(194, 500, green)                            // 39th cell, second row
	near(223, 500, red)                              // 40th cell fails (39 pass)
	near(56, 300, color.RGBA{0xe4, 0xe4, 0xe7, 255}) // the frame's left rule
	near(10, 10, color.RGBA{255, 255, 255, 255})

	again, _ := kreport.Render(raw, kreport.RenderOptions{Format: "png"})
	if again != out {
		t.Error("PNG output is not deterministic")
	}
}

func TestCardFormatFor(t *testing.T) {
	for name, want := range map[string]string{
		"card.png": kreport.FormatCardPNG, `out\CARD.PNG`: kreport.FormatCardPNG,
		"card.svg": kreport.FormatCard, "card": kreport.FormatCard, "png/card.svg": kreport.FormatCard,
	} {
		if got := kreport.CardFormatFor(name); got != want {
			t.Errorf("CardFormatFor(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCardRejectsNonDiffReports(t *testing.T) {
	raw := []byte(`{"schedules_run": 3, "passed": true}`)
	for _, f := range []string{"card", "png"} {
		if _, err := kreport.Render(raw, kreport.RenderOptions{Format: f}); err == nil || !strings.Contains(err.Error(), "diff reports only") {
			t.Fatalf("%s: err = %v, want diff-only error", f, err)
		}
	}
}
