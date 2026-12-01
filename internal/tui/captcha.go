package tui

import (
	"bytes"
	"fmt"
	"image/color"
	"image/png"
	"strings"
)

// captchaANSI renders a captcha PNG with half-block characters: one terminal
// cell carries two vertically stacked pixels, so a 61x22 image becomes 61x11
// cells and stays readable in any truecolor terminal.
func captchaANSI(pngBytes []byte) (string, error) {
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return "", err
	}
	bounds := img.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	var out strings.Builder
	for y := 0; y+1 < height; y += 2 {
		for x := 0; x < width; x++ {
			top := rgb8(img.At(bounds.Min.X+x, bounds.Min.Y+y))
			bottom := rgb8(img.At(bounds.Min.X+x, bounds.Min.Y+y+1))
			fmt.Fprintf(&out, "\x1b[38;2;%d;%d;%dm\x1b[48;2;%d;%d;%dm▀",
				top.R, top.G, top.B, bottom.R, bottom.G, bottom.B)
		}
		out.WriteString("\x1b[0m\n")
	}
	return out.String(), nil
}

// rgb8 converts one pixel to 8-bit RGB.
func rgb8(c color.Color) color.RGBA {
	r, g, b, _ := c.RGBA()
	return color.RGBA{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8), A: 255}
}
