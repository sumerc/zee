package tray

import (
	"bytes"
	_ "embed"
	"image"
	"image/draw"
	"image/png"
)

// The tray shows one glyph and never changes it. What the app is doing is the
// overlay's job now — it says so in words, in front of the user, instead of
// asking them to notice a coloured dot in the menu bar. This is a template
// image, so AppKit tints it to match the bar without being asked.
//
//go:embed icon.png
var icon []byte

// Wails stretches the entire template to the menu bar height. Center the
// original 32 px glyph on a transparent 2× canvas so it stays 16 pt tall.
func menuIcon(barHeight int) []byte {
	glyph, err := png.Decode(bytes.NewReader(icon))
	if err != nil || barHeight <= 16 {
		return icon
	}
	side := 2 * barHeight
	canvas := image.NewNRGBA(image.Rect(0, 0, side, side))
	inset := barHeight - 16
	draw.Draw(canvas, canvas.Bounds().Inset(inset), glyph, glyph.Bounds().Min, draw.Src)
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return icon
	}
	return buf.Bytes()
}
